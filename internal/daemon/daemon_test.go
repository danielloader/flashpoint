//go:build unix

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/danielloader/flashpoint/internal/event"
	"github.com/danielloader/flashpoint/internal/proc"
)

// The test binary is its own shim, as flashpoint is.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == proc.ShimArg {
		os.Exit(proc.RunShim(os.Args[2:]))
	}
	os.Exit(m.Run())
}

const greeter = `package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"greeting": os.Getenv("GREETING"), "pid": os.Getpid()})
	})
	srv := &http.Server{Addr: ":" + os.Getenv("PORT")}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() { <-ctx.Done(); srv.Shutdown(context.Background()) }()
	srv.ListenAndServe()
}
`

// project writes a worktree whose server takes an "auto" port.
func project(t *testing.T, parent, name string) string {
	t.Helper()
	root := filepath.Join(parent, name)
	files := map[string]string{
		".git":    "gitdir: /elsewhere\n",
		"go.mod":  "module example.com/" + strings.ReplaceAll(name, "-", "") + "\n\ngo 1.26.0\n",
		"main.go": greeter,
		"flashpoint.toml": "env_files = [\".env.worktree\"]\n\n[api]\nbuild = \"go build -o $OUT .\"\nrun = \"$OUT\"\nwatch = [\"**/*.go\"]\nport = \"auto\"\n" +
			"env = { PORT = \"${FLASHPOINT_API_PORT}\" }\n\n[watch]\ndebounce = \"50ms\"\n",
	}
	for f, body := range files {
		p := filepath.Join(root, f)
		if _, err := os.Stat(p); f == ".git" && err == nil {
			continue // a real worktree's own .git stays
		}
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

type harness struct {
	t      *testing.T
	state  string
	c      *Client
	cancel context.CancelFunc
	done   chan struct{}
}

func startDaemon(t *testing.T, state string) *harness {
	t.Helper()
	ln, err := Listen(state)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{t: t, state: state, cancel: cancel, done: make(chan struct{})}
	go func() {
		New(Options{StateDir: state, Builds: 2, Ports: [2]int{43000, 43099}, CheckEvery: 100 * time.Millisecond}).Serve(ctx, ln)
		ln.Close()
		os.Remove(ln.Addr().String())
		close(h.done)
	}()
	if h.c, err = Connect(state); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.stop)
	return h
}

func (h *harness) stop() {
	h.cancel()
	select {
	case <-h.done:
	case <-time.After(30 * time.Second):
		h.t.Fatal("daemon did not stop")
	}
}

// waitReady waits for the named worktree's API to be ready.
func (h *harness) waitReady(name string) Info {
	h.t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		in, err := h.c.Get(name)
		if err == nil && in.Status.API.State == "ready" {
			return in
		}
		if err == nil && (in.Status.API.State == "build failed" || in.Status.API.State == "crashed") {
			h.t.Fatalf("%s: %+v", name, in.Status.API)
		}
		time.Sleep(100 * time.Millisecond)
	}
	h.t.Fatalf("%s never became ready", name)
	return Info{}
}

func greeting(t *testing.T, port int) string {
	t.Helper()
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/", port))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var v struct{ Greeting string }
	json.NewDecoder(resp.Body).Decode(&v)
	return v.Greeting
}

// env is a shell's environment; greeting goes to the worktree's own env
// file at root, where the stack reads it. The shell's GREETING, a planted
// secret, must not reach the stack.
func env(t *testing.T, root, greeting string) []string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, ".env.worktree"), []byte("GREETING="+greeting+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GREETING=") {
			out = append(out, kv)
		}
	}
	return append(out, "GREETING=from-the-shell")
}

func TestDaemonRunsWorktreesOnTheirOwnPorts(t *testing.T) {
	if testing.Short() {
		t.Skip("builds Go servers")
	}
	t.Setenv("FLASHPOINT_CACHE_DIR", t.TempDir())
	state, _ := filepath.EvalSymlinks(t.TempDir())
	src, _ := filepath.EvalSymlinks(t.TempDir())
	h := startDaemon(t, state)

	// Two worktrees with the same directory name get distinct names.
	a := project(t, filepath.Join(src, "one"), "feat-auth")
	b := project(t, filepath.Join(src, "two"), "feat-auth")
	ina, err := h.c.Up(UpRequest{Root: a, Env: env(t, a, "alpha")})
	if err != nil {
		t.Fatal(err)
	}
	inb, err := h.c.Up(UpRequest{Root: b, Env: env(t, b, "beta")})
	if err != nil {
		t.Fatal(err)
	}
	if ina.Name != "feat-auth" || inb.Name != "feat-auth-2" {
		t.Fatalf("names %q %q", ina.Name, inb.Name)
	}
	if ina.APIPort == inb.APIPort || ina.APIPort == 0 {
		t.Fatalf("ports %d %d", ina.APIPort, inb.APIPort)
	}
	h.waitReady(ina.Name)
	h.waitReady(inb.Name)
	if g := greeting(t, ina.APIPort); g != "alpha" {
		t.Fatalf("a says %q", g)
	}
	if g := greeting(t, inb.APIPort); g != "beta" {
		t.Fatalf("b says %q", g)
	}

	// The same request again changes nothing.
	again, err := h.c.Up(UpRequest{Root: a, Env: env(t, a, "alpha")})
	if err != nil || again.Name != ina.Name || again.APIPort != ina.APIPort {
		t.Fatalf("re-up: %+v, %v", again, err)
	}
	// A name another worktree holds is refused.
	if _, err := h.c.Up(UpRequest{Root: b, Name: "feat-auth", Env: env(t, b, "beta")}); err == nil {
		t.Fatal("took a name in use")
	}

	// The event stream carries both worktrees, labelled.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	events, err := h.c.Events(ctx, "", 50, false)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for e := range events {
		if e.Line != nil && strings.Contains(e.Line.Text, "ready in") {
			seen[e.Worktree] = true
		}
	}
	if !seen["feat-auth"] || !seen["feat-auth-2"] {
		t.Fatalf("ready lines seen for %v", seen)
	}

	// Down stops the stack, frees its port and drops it from the registry.
	if err := h.c.Down(ina.Name, false); err != nil {
		t.Fatal(err)
	}
	if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", ina.APIPort), 200*time.Millisecond); err == nil {
		c.Close()
		t.Fatal("a's port still answers")
	}
	list, _ := h.c.List()
	if len(list) != 1 || list[0].Name != "feat-auth-2" {
		t.Fatalf("list %+v", list)
	}

	// A restarted daemon brings back what was registered.
	h.stop()
	h2 := startDaemon(t, state)
	h2.waitReady("feat-auth-2")
	in, _ := h2.c.Get("feat-auth-2")
	if in.APIPort != inb.APIPort {
		t.Fatalf("restored on port %d, was %d", in.APIPort, inb.APIPort)
	}
	if g := greeting(t, in.APIPort); g != "beta" {
		t.Fatalf("restored b says %q", g)
	}
	if list, _ := h2.c.List(); len(list) != 1 {
		t.Fatalf("restored %+v", list)
	}
}

func TestUpRefusesARootWithoutItsOwnConfig(t *testing.T) {
	state, _ := filepath.EvalSymlinks(t.TempDir())
	h := startDaemon(t, state)
	root := project(t, t.TempDir(), "x")
	_, err := h.c.Up(UpRequest{Root: filepath.Join(root, "sub")})
	if ae, ok := err.(*APIError); !ok || ae.Code != "config" {
		t.Fatalf("err = %v", err)
	}
}

func TestGateQueuesPastTheLimit(t *testing.T) {
	d := New(Options{Builds: 1})
	release, ok := d.gate(context.Background(), func() { t.Fatal("the first build queued") })
	if !ok {
		t.Fatal("no slot")
	}
	queued := make(chan struct{})
	got := make(chan func())
	go func() {
		r, _ := d.gate(context.Background(), func() { close(queued) })
		got <- r
	}()
	<-queued
	select {
	case <-got:
		t.Fatal("a second build ran with the limit at one")
	case <-time.After(50 * time.Millisecond):
	}
	release()
	(<-got)()
	ctx, cancel := context.WithCancel(context.Background())
	d.slots <- struct{}{}
	cancel()
	if _, ok := d.gate(ctx, func() {}); ok {
		t.Fatal("a cancelled wait got a slot")
	}
}

func TestHubBacklogAndDrops(t *testing.T) {
	h := newHub()
	s := h.sinkFor("a")
	s.Status(event.Status{API: event.APIReady})
	for i := range 10 {
		s.Line(event.Line{Seq: uint64(i), Text: fmt.Sprint(i)})
	}
	h.sinkFor("b").Line(event.Line{Text: "b0"})
	backlog, live, done := h.subscribe("a", 3)
	defer done()
	var texts []string
	for _, e := range backlog {
		if e.Worktree != "a" {
			t.Fatalf("backlog for %s", e.Worktree)
		}
		if e.Line != nil {
			texts = append(texts, e.Line.Text)
		}
	}
	if !slices.Equal(texts, []string{"7", "8", "9"}) || backlog[0].Status == nil {
		t.Fatalf("backlog %q", texts)
	}
	// A viewer that falls behind loses events and is told how many.
	for i := range subBuffer + 5 {
		s.Line(event.Line{Text: fmt.Sprint("x", i)})
	}
	for range subBuffer {
		<-live
	}
	s.Line(event.Line{Text: "after"})
	if e := <-live; e.Dropped != 5 {
		t.Fatalf("dropped notice %+v", e)
	}
	if e := <-live; e.Line == nil || e.Line.Text != "after" {
		t.Fatalf("after %+v", e)
	}
	h.remove("a", "")
	if e := <-live; !e.Gone {
		t.Fatalf("gone %+v", e)
	}
}

// A key new to a worktree's config must not take a port another of its keys
// had last time, which that key is about to ask for back.
func TestAllocateKeepsNeighboursPorts(t *testing.T) {
	d := New(Options{Ports: [2]int{43200, 43299}})
	prefer := map[string]int{"api.port": 43200, "ports.dex": 43201}
	d.mu.Lock()
	defer d.mu.Unlock()
	if p, _ := d.allocate("w", "api.port", prefer); p != 43200 {
		t.Fatalf("api.port got %d", p)
	}
	if p, _ := d.allocate("w", "compose.db.5432", prefer); p == 43201 || p == 43200 {
		t.Fatalf("the new key took a neighbour's port: %d", p)
	}
	if p, _ := d.allocate("w", "ports.dex", prefer); p != 43201 {
		t.Fatalf("ports.dex lost its port: %d", p)
	}
}

// A worktree whose folder is gone (git worktree remove) loses its whole
// stack without anyone running down.
func TestRemovedWorktreeLosesItsStack(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Go server")
	}
	t.Setenv("FLASHPOINT_CACHE_DIR", t.TempDir())
	state, _ := filepath.EvalSymlinks(t.TempDir())
	src, _ := filepath.EvalSymlinks(t.TempDir())
	h := startDaemon(t, state)
	root := project(t, src, "doomed")
	in, err := h.c.Up(UpRequest{Root: root, Env: env(t, root, "bye")})
	if err != nil {
		t.Fatal(err)
	}
	h.waitReady(in.Name)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	events, err := h.c.Events(ctx, in.Name, 0, true)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	var gone Event
	for e := range events {
		if e.Gone {
			gone = e
			break
		}
	}
	if !strings.Contains(gone.Reason, "worktree was removed") {
		t.Fatalf("gone event %+v", gone)
	}
	if list, _ := h.c.List(); len(list) != 0 {
		t.Fatalf("still registered: %+v", list)
	}
	if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", in.APIPort), 200*time.Millisecond); err == nil {
		c.Close()
		t.Fatal("its API still answers")
	}
	// The registry is written once the stack has stopped, after it leaves
	// the list.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		b, _ := os.ReadFile(filepath.Join(state, "registry.json"))
		if !strings.Contains(string(b), root) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still in the registry: %s", b)
		}
	}
}

// While a stack is up, git refuses to remove its worktree and says to run
// flashpoint down first; after down, it removes it.
func TestUpLocksTheWorktree(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Go server")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	t.Setenv("FLASHPOINT_CACHE_DIR", t.TempDir())
	state, _ := filepath.EvalSymlinks(t.TempDir())
	src, _ := filepath.EvalSymlinks(t.TempDir())
	repo := filepath.Join(src, "repo")
	git := func(args ...string) (string, error) {
		out, err := exec.Command("git", append([]string{"-C", repo, "-c", "user.email=t@t", "-c", "user.name=t"}, args...)...).CombinedOutput()
		return string(out), err
	}
	os.MkdirAll(repo, 0o755)
	for _, args := range [][]string{{"init", "-q"}, {"commit", "-q", "--allow-empty", "-m", "init"}, {"worktree", "add", "-q", "../locked"}} {
		if out, err := git(args...); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	root := project(t, src, "locked")
	h := startDaemon(t, state)
	in, err := h.c.Up(UpRequest{Root: root, Env: env(t, root, "hi")})
	if err != nil {
		t.Fatal(err)
	}
	h.waitReady(in.Name)

	out, err := git("worktree", "remove", "--force", root)
	if err == nil || !strings.Contains(out, "locked's stack is up; run flashpoint down in "+root+" first") {
		t.Fatalf("git removed a worktree with a stack up: %v\n%s", err, out)
	}
	if err := h.c.Down(in.Name, false); err != nil {
		t.Fatal(err)
	}
	if out, err := git("worktree", "remove", "--force", root); err != nil {
		t.Fatalf("remove after down: %v\n%s", err, out)
	}
}

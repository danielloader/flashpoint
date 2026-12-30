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

// project writes a worktree with one component, api.
func project(t *testing.T, parent, name string) string {
	t.Helper()
	root := filepath.Join(parent, name)
	files := map[string]string{
		".git":            "gitdir: /elsewhere\n",
		"go.mod":          "module example.com/" + strings.ReplaceAll(name, "-", "") + "\n\ngo 1.26.0\n",
		"main.go":         greeter,
		"flashpoint.toml": "env_files = [\".env.worktree\"]\n\n[api]\nbuild = \"go build -o bin/api .\"\nrun = \"bin/api\"\nwatch = [\"**/*.go\"]\n",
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
		if err == nil && in.Status.State == "ready" {
			return in
		}
		if err == nil && (in.Status.State == "build failed" || in.Status.State == "crashed") {
			h.t.Fatalf("%s: %+v", name, in.Status)
		}
		time.Sleep(100 * time.Millisecond)
	}
	h.t.Fatalf("%s never became ready", name)
	return Info{}
}

// port is api's own address, as this daemon runs no gateway.
func port(in Info) string { return in.Status.Component("api").Local }

func greeting(t *testing.T, addr string) string {
	t.Helper()
	resp, err := http.Get("http://" + addr + "/")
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
	if port(ina) == port(inb) || port(ina) == "" {
		t.Fatalf("ports %s %s", port(ina), port(inb))
	}
	h.waitReady(ina.Name)
	h.waitReady(inb.Name)
	if g := greeting(t, port(ina)); g != "alpha" {
		t.Fatalf("a says %q", g)
	}
	if g := greeting(t, port(inb)); g != "beta" {
		t.Fatalf("b says %q", g)
	}

	// The same request again changes nothing.
	again, err := h.c.Up(UpRequest{Root: a, Env: env(t, a, "alpha")})
	if err != nil || again.Name != ina.Name || port(again) != port(ina) {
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
	if c, err := net.DialTimeout("tcp", port(ina), 200*time.Millisecond); err == nil {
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
	if port(in) != port(inb) {
		t.Fatalf("restored at %s, was %s", port(in), port(inb))
	}
	if g := greeting(t, port(in)); g != "beta" {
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
	s.Status(event.Status{Components: []event.Component{{Name: "api", State: event.Ready}}})
	for i := range 10 {
		s.Line(event.Line{Seq: uint64(i), Text: fmt.Sprint(i)})
	}
	h.sinkFor("b").Line(event.Line{Text: "b0"})
	backlog, live, done := h.subscribe("a", "", 3)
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
	prefer := map[string]int{"api.port": 43200, "web.port": 43201}
	d.mu.Lock()
	defer d.mu.Unlock()
	if p, _ := d.allocate("w", "api.port", prefer); p != 43200 {
		t.Fatalf("api.port got %d", p)
	}
	if p, _ := d.allocate("w", "compose.db.5432", prefer); p == 43201 || p == 43200 {
		t.Fatalf("the new key took a neighbour's port: %d", p)
	}
	if p, _ := d.allocate("w", "web.port", prefer); p != 43201 {
		t.Fatalf("web.port lost its port: %d", p)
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
	// It is listed as stopping until its containers have gone too.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		list, _ := h.c.List()
		if len(list) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still registered: %+v", list)
		}
	}
	if c, err := net.DialTimeout("tcp", port(in), 200*time.Millisecond); err == nil {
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
	if err == nil || !strings.Contains(out, "locked has a stack; run flashpoint down in "+root+" first") {
		t.Fatalf("git removed a worktree with a stack up: %v\n%s", err, out)
	}
	// Suspended, it still has data to lose.
	if err := h.c.Suspend(in.Name); err != nil {
		t.Fatal(err)
	}
	if out, err := git("worktree", "remove", "--force", root); err == nil {
		t.Fatalf("git removed a suspended worktree:\n%s", out)
	}
	if err := h.c.Down(in.Name, false); err != nil {
		t.Fatal(err)
	}
	if out, err := git("worktree", "remove", "--force", root); err != nil {
		t.Fatalf("remove after down: %v\n%s", err, out)
	}
}

// A worktree on a commit without flashpoint.toml is still in use: its stack
// and, above all, its data stay.
func TestMissingConfigIsNotARemovedWorktree(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Go server")
	}
	t.Setenv("FLASHPOINT_CACHE_DIR", t.TempDir())
	state, _ := filepath.EvalSymlinks(t.TempDir())
	src, _ := filepath.EvalSymlinks(t.TempDir())
	h := startDaemon(t, state)
	root := project(t, src, "old-commit")
	in, err := h.c.Up(UpRequest{Root: root, Env: env(t, root, "hi")})
	if err != nil {
		t.Fatal(err)
	}
	in = h.waitReady(in.Name)
	os.Remove(filepath.Join(root, "flashpoint.toml"))
	time.Sleep(time.Second) // ten checks
	if g := greeting(t, port(in)); g != "hi" {
		t.Fatalf("its stack says %q", g)
	}

	// Nor does a config that cannot run replace what does.
	os.WriteFile(filepath.Join(root, "flashpoint.toml"), []byte("[api]\nrnu = 1\n"), 0o644)
	if _, err := h.c.Up(UpRequest{Root: root, Env: append(env(t, root, "hi"), "GOFLAGS=-mod=mod")}); err == nil || !strings.Contains(err.Error(), "rnu") {
		t.Fatalf("up with a bad config: %v", err)
	}
	if g := greeting(t, port(in)); g != "hi" {
		t.Fatalf("its stack says %q after a failed up", g)
	}

	// Brought back while it has no config, it is registered but not
	// running, and says so.
	os.Remove(filepath.Join(root, "flashpoint.toml"))
	h.stop()
	h = startDaemon(t, state)
	var list []Info
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if list, _ = h.c.List(); len(list) == 1 && strings.Contains(list[0].Problem, "no flashpoint.toml") {
			break
		}
	}
	if len(list) != 1 || list[0].Name != "old-commit" || !strings.Contains(list[0].Problem, "no flashpoint.toml") {
		t.Fatalf("list %+v", list)
	}
	// Its name is its data's: nobody else gets it.
	if _, err := h.c.Up(UpRequest{Root: root, Name: "renamed", Env: env(t, root, "x")}); err == nil {
		t.Fatal("came up without a config")
	}
	other := project(t, filepath.Join(src, "elsewhere"), "old-commit")
	if in, err := h.c.Up(UpRequest{Root: other, Env: env(t, other, "x")}); err != nil || in.Name != "old-commit-2" {
		t.Fatalf("another of that name: %+v %v", in, err)
	}
	if err := h.c.Down("old-commit", false); err != nil {
		t.Fatalf("down: %v", err)
	}
	if list, _ := h.c.List(); len(list) != 1 {
		t.Fatalf("after down: %+v", list)
	}
}

// A worktree that could not be brought back comes up as it was, by name and
// port, not as a new one.
func TestKeptWorktreeComesBackAsItWas(t *testing.T) {
	d := New(Options{StateDir: t.TempDir(), Ports: [2]int{43300, 43399}})
	close(d.ready)
	root := project(t, t.TempDir(), "dir")
	root, _ = filepath.EvalSymlinks(root)
	d.kept = []keptWorktree{{UpRequest: UpRequest{Root: root, Name: "shop", Ports: map[string]int{"api.port": 43342}}, why: "no Docker"}}
	t.Setenv("FLASHPOINT_CACHE_DIR", t.TempDir())
	in, err := d.Up(UpRequest{Root: root, Env: env(t, root, "x")})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Down("shop", false)
	if in.Name != "shop" || port(in) != "localhost:43342" {
		t.Errorf("came back as %s at %s", in.Name, port(in))
	}
	if len(d.kept) != 0 {
		t.Errorf("still kept: %+v", d.kept)
	}
}

// A suspended worktree runs nothing, keeps its place across a daemon
// restart, and comes back as it was.
func TestSuspendAndResume(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Go server")
	}
	t.Setenv("FLASHPOINT_CACHE_DIR", t.TempDir())
	state, _ := filepath.EvalSymlinks(t.TempDir())
	src, _ := filepath.EvalSymlinks(t.TempDir())
	root := project(t, src, "idle")
	h := startDaemon(t, state)
	if _, err := h.c.Up(UpRequest{Root: root, Name: "shop", Env: env(t, root, "hi")}); err != nil {
		t.Fatal(err)
	}
	addr := port(h.waitReady("shop"))
	suspended := func() {
		t.Helper()
		list, err := h.c.List()
		if err != nil || len(list) != 1 || list[0].Name != "shop" || list[0].Status.State != "suspended" || list[0].Problem != "" {
			t.Fatalf("list %+v %v", list, err)
		}
		if conn, err := net.Dial("tcp", addr); err == nil {
			conn.Close()
			t.Fatalf("something still listens on %s", addr)
		}
	}

	if err := h.c.Suspend("shop"); err != nil {
		t.Fatal(err)
	}
	suspended()
	if err := h.c.Suspend("shop"); err != nil {
		t.Fatalf("a second time: %v", err)
	}
	// What happened before is still there to read.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	events, err := h.c.Lines(ctx, "", 1000, false)
	if err != nil {
		t.Fatal(err)
	}
	var log string
	for e := range events {
		if e.Line != nil {
			log += e.Line.Text + "\n"
		}
	}
	if !strings.Contains(log, "ready in") || !strings.HasSuffix(log, "suspended\n") {
		t.Fatalf("its log:\n%s", log)
	}
	if err := h.c.Reload("shop"); err == nil || !strings.Contains(err.Error(), "shop is suspended; flashpoint up resumes it") {
		t.Fatalf("reload: %v", err)
	}
	if err := h.c.Suspend("nobody"); err == nil || !strings.Contains(err.Error(), "no worktree named nobody") {
		t.Fatalf("suspend of nothing: %v", err)
	}
	// Its name and ports stay its own.
	other := project(t, filepath.Join(src, "elsewhere"), "other")
	if _, err := h.c.Up(UpRequest{Root: other, Name: "shop", Env: env(t, other, "x")}); err == nil {
		t.Fatal("its name was given away")
	}
	in, err := h.c.Up(UpRequest{Root: other, Env: env(t, other, "x")})
	if err != nil || port(in) == addr {
		t.Fatalf("its port was given away: %+v %v", in, err)
	}
	if err := h.c.Down("other", false); err != nil {
		t.Fatal(err)
	}

	h.stop()
	h = startDaemon(t, state)
	if err := h.c.Reload("shop"); err == nil { // once it has restored the rest
		t.Fatal("reloaded a suspended worktree")
	}
	if err := h.c.Suspend("shop"); err != nil {
		t.Fatal(err)
	}
	suspended()

	// The dashboard's way, then up's.
	if err := h.c.Resume("shop"); err != nil {
		t.Fatal(err)
	}
	if in := h.waitReady("shop"); port(in) != addr || greeting(t, addr) != "hi" {
		t.Fatalf("resumed at %s, was at %s", port(in), addr)
	}
	if err := h.c.Resume("shop"); err != nil {
		t.Fatalf("resume of one that runs: %v", err)
	}
	if err := h.c.Suspend("shop"); err != nil {
		t.Fatal(err)
	}
	if in, err := h.c.Up(UpRequest{Root: root, Env: env(t, root, "again")}); err != nil || in.Name != "shop" {
		t.Fatalf("up: %+v %v", in, err)
	}
	if in := h.waitReady("shop"); port(in) != addr {
		t.Fatalf("up at %s, was at %s", port(in), addr)
	}

	// An up at the same time waits for the stop, then has the same port.
	done := make(chan error, 1)
	go func() { done <- h.c.Suspend("shop") }()
	for {
		if list, _ := h.c.List(); len(list) == 1 && list[0].Status.State == "suspended" {
			break
		}
	}
	if in, err := h.c.Up(UpRequest{Root: root, Env: env(t, root, "again")}); err != nil || port(in) != addr {
		t.Fatalf("up during a suspend: %+v %v", in, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	h.waitReady("shop")
}

// Stopped before it has brought everything back, a daemon forgets nothing.
func TestInterruptedRestoreForgetsNothing(t *testing.T) {
	state := t.TempDir()
	d := New(Options{StateDir: state})
	src := t.TempDir()
	var recs []UpRequest
	for _, n := range []string{"one", "two"} {
		recs = append(recs, UpRequest{Root: project(t, src, n), Name: n})
	}
	b, _ := json.Marshal(recs)
	os.WriteFile(d.registryPath(), b, 0o600)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	d.restore(ctx)
	d.save()
	if b, _ = os.ReadFile(d.registryPath()); !strings.Contains(string(b), `"one"`) || !strings.Contains(string(b), `"two"`) {
		t.Fatalf("registry: %s", b)
	}
}

func TestSubscribeCountsOneSourcesLines(t *testing.T) {
	h := newHub()
	s := h.sinkFor("a")
	s.Line(event.Line{Source: "api", Text: "the one"})
	for range 10 {
		s.Line(event.Line{Source: "web", Text: "noise"})
	}
	backlog, _, done := h.subscribe("", "api", 3)
	defer done()
	if len(backlog) != 1 || backlog[0].Line.Text != "the one" {
		t.Fatalf("backlog %+v", backlog)
	}
}

// Its data is named after it, so a worktree keeps its name until it is down.
func TestRegisteredWorktreeIsNotRenamed(t *testing.T) {
	d := New(Options{StateDir: t.TempDir(), Ports: [2]int{43400, 43499}})
	close(d.ready)
	root, _ := filepath.EvalSymlinks(project(t, t.TempDir(), "dir"))
	d.kept = []keptWorktree{{UpRequest: UpRequest{Root: root, Name: "shop"}, why: "x"}}
	if _, err := d.Up(UpRequest{Root: root, Name: "other", Env: env(t, root, "x")}); err == nil || !strings.Contains(err.Error(), "registered as shop") {
		t.Errorf("rename: %v", err)
	}
}

func TestKeptWorktreesPortsAreTheirs(t *testing.T) {
	d := New(Options{Ports: [2]int{43500, 43599}})
	d.kept = []keptWorktree{{UpRequest: UpRequest{Name: "beta", Ports: map[string]int{"api.port": 43500}}, why: "x"}}
	d.mu.Lock()
	defer d.mu.Unlock()
	if p, _ := d.allocate("alpha", "api.port", nil); p == 43500 {
		t.Error("alpha took beta's port")
	}
	if p, _ := d.allocate("beta", "api.port", d.kept[0].Ports); p != 43500 {
		t.Errorf("beta got %d", p)
	}
}

// slowStop makes the project's server take a while to stop.
func slowStop(t *testing.T, root string) {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(root, "main.go"))
	s := strings.Replace(string(b), "<-ctx.Done(); srv", "<-ctx.Done(); time.Sleep(1500 * time.Millisecond); srv", 1)
	s = strings.Replace(s, "srv.ListenAndServe()\n", "srv.ListenAndServe()\n\ttime.Sleep(100 * time.Millisecond)\n", 1)
	s = strings.Replace(s, "\t\"syscall\"\n", "\t\"syscall\"\n\t\"time\"\n", 1)
	os.WriteFile(filepath.Join(root, "main.go"), []byte(s), 0o644)
}

// An up while the same worktree is being taken down comes after that: what
// stops the old stack must not reach the new one. Nobody else waits.
func TestUpDuringDown(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Go server")
	}
	t.Setenv("FLASHPOINT_CACHE_DIR", t.TempDir())
	state, _ := filepath.EvalSymlinks(t.TempDir())
	src, _ := filepath.EvalSymlinks(t.TempDir())
	root, other := project(t, src, "slow"), project(t, src, "other")
	slowStop(t, root)
	h := startDaemon(t, state)
	if _, err := h.c.Up(UpRequest{Root: root, Env: env(t, root, "old")}); err != nil {
		t.Fatal(err)
	}
	h.waitReady("slow")
	downed := make(chan error, 1)
	go func() { downed <- h.c.Down("slow", false) }()
	for {
		if list, _ := h.c.List(); len(list) == 1 && list[0].Status.State == "stopping" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	t0 := time.Now()
	if in, err := h.c.Up(UpRequest{Root: other, Env: env(t, other, "x")}); err != nil || in.Name != "other" {
		t.Fatalf("another worktree: %+v %v", in, err)
	}
	if took := time.Since(t0); took > time.Second {
		t.Errorf("another worktree waited %v", took)
	}
	in, err := h.c.Up(UpRequest{Root: root, Env: env(t, root, "new")})
	if err != nil || in.Name != "slow" {
		t.Fatalf("up during down: %+v %v", in, err)
	}
	if err := <-downed; err != nil {
		t.Fatal(err)
	}
	if g := greeting(t, port(h.waitReady("slow"))); g != "new" {
		t.Fatalf("says %q", g)
	}
	time.Sleep(300 * time.Millisecond)
	if list, _ := h.c.List(); len(list) != 2 || list[1].Status.State != "ready" {
		t.Fatalf("list %+v", list)
	}
}

// Taken down while the daemon brings worktrees back, one stays down.
func TestDownDuringRestore(t *testing.T) {
	if testing.Short() {
		t.Skip("builds Go servers")
	}
	t.Setenv("FLASHPOINT_CACHE_DIR", t.TempDir())
	state, _ := filepath.EvalSymlinks(t.TempDir())
	src, _ := filepath.EvalSymlinks(t.TempDir())
	h := startDaemon(t, state)
	for _, n := range []string{"alpha", "beta"} {
		root := project(t, src, n)
		if _, err := h.c.Up(UpRequest{Root: root, Env: env(t, root, "x")}); err != nil {
			t.Fatal(err)
		}
	}
	h.stop()
	h = startDaemon(t, state)
	if err := h.c.Down("beta", false); err != nil {
		t.Fatal(err)
	}
	h.waitReady("alpha")
	if list, _ := h.c.List(); len(list) != 1 || list[0].Name != "alpha" {
		t.Fatalf("list %+v", list)
	}
}

// Another shell's environment restarts a stack only when asked with up, and
// says for which variables.
func TestAttachLeavesAStackAlone(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Go server")
	}
	t.Setenv("FLASHPOINT_CACHE_DIR", t.TempDir())
	state, _ := filepath.EvalSymlinks(t.TempDir())
	src, _ := filepath.EvalSymlinks(t.TempDir())
	root := project(t, src, "seen")
	h := startDaemon(t, state)
	mine := env(t, root, "hi")
	if _, err := h.c.Up(UpRequest{Root: root, Env: mine}); err != nil {
		t.Fatal(err)
	}
	pid := h.waitReady("seen").Status.Component("api").Since
	theirs := append(slices.Clone(mine), "NODE_OPTIONS=--trace-warnings")
	if in, err := h.c.Up(UpRequest{Root: root, Env: theirs, Attach: true, Wait: true}); err != nil || len(in.Changed) != 0 || !in.Status.Component("api").Since.Equal(pid) {
		t.Fatalf("attach: %+v %v", in, err)
	}
	if in, err := h.c.Up(UpRequest{Root: root, Env: theirs}); err != nil || !slices.Equal(in.Changed, []string{"NODE_OPTIONS"}) {
		t.Fatalf("up: %+v %v", in, err)
	}
	h.waitReady("seen")
}

// While compose is slow to say what one worktree's files hold, everything
// else goes on.
func TestSlowComposeHoldsNobodyUp(t *testing.T) {
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\nsleep 1.5; exit 1\n"), 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("FLASHPOINT_CACHE_DIR", t.TempDir())
	state, _ := filepath.EvalSymlinks(t.TempDir())
	src, _ := filepath.EvalSymlinks(t.TempDir())
	root := project(t, src, "composed")
	os.WriteFile(filepath.Join(root, "c.yaml"), []byte("services: {}\n"), 0o644)
	os.WriteFile(filepath.Join(root, "flashpoint.toml"), []byte("compose = \"c.yaml\"\n[api]\nrun = \"sleep 9\"\naddress = false\n"), 0o644)
	h := startDaemon(t, state)
	failed := make(chan error, 1)
	go func() { _, err := h.c.Up(UpRequest{Root: root, Env: env(t, root, "x")}); failed <- err }()
	for t0 := time.Now(); time.Since(t0) < time.Second; time.Sleep(50 * time.Millisecond) {
		asked := time.Now()
		if _, err := h.c.List(); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(asked); took > 500*time.Millisecond {
			t.Fatalf("a listing took %v", took)
		}
	}
	if err := <-failed; err == nil {
		t.Fatal("came up without compose")
	}
}

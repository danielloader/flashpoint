//go:build unix

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/danielloader/flashpoint/internal/runner"
)

var flashpointBin, stubWebBin string

// buildFlags builds flashpoint itself under -race when the tests run so.
var buildFlags []string

// maxOutage bounds the restart gap: the time from the old server stopping to
// the new one answering. It includes macOS's first-run scan of the new
// binary (0.3–1s) on a machine without Developer Tools enabled.
var maxOutage = 3 * time.Second

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "flashpoint-e2e")
	if err != nil {
		panic(err)
	}
	flashpointBin = filepath.Join(dir, "flashpoint")
	// Build output goes here, not the user's cache directory.
	os.Setenv("FLASHPOINT_CACHE_DIR", filepath.Join(dir, "cache"))
	// Test daemons run no gateway unless a test asks, so they never
	// fight a real daemon for its port.
	os.Setenv("FLASHPOINT_PORT", "0")
	os.Unsetenv(slotsHeld) // these may run under flashpoint test themselves
	os.Unsetenv(inTest)
	// One that does has its own, never the one of a real daemon here.
	os.Setenv("FLASHPOINT_GATEWAY_PROJECT", "fp-e2e-"+strconv.Itoa(os.Getpid()))
	// Nor do they take the ports of its worktrees. Parts of these tests can
	// run at the same time, each with a range of its own.
	if os.Getenv("FLASHPOINT_PORTS") == "" {
		os.Setenv("FLASHPOINT_PORTS", "44000-44499")
	}
	stubWebBin = filepath.Join(dir, "stubweb")
	for bin, pkg := range map[string]string{flashpointBin: ".", stubWebBin: "./testdata/stubweb"} {
		args := append(append([]string{"build"}, buildFlags...), "-o", bin, pkg)
		if out, err := exec.Command("go", args...).CombinedOutput(); err != nil {
			panic(string(out))
		}
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// apiConfig builds and runs the example server as examples/basic does, and
// webConfig the stub in place of Vite.
const apiConfig = "[api]\nbuild = \"go build -buildvcs=false -ldflags=-w -o bin/api .\"\nrun = \"bin/api\"\nwatch = [\"**/*.go\", \"go.mod\"]\n"

func webConfig() string { return "\n[web]\nrun = \"exec " + stubWebBin + " $PORT\"\n" }

// project copies examples/basic's server into parent/name, with the stub in
// place of Vite.
func project(t *testing.T, parent, name string) string {
	t.Helper()
	repo, _ := filepath.Abs("../..")
	parent, _ = filepath.EvalSymlinks(parent)
	root := filepath.Join(parent, name)
	main, err := os.ReadFile(filepath.Join(repo, "examples", "basic", "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(root, 0o755)
	for f, body := range map[string]string{
		".git":            "gitdir: /elsewhere\n",
		"main.go":         string(main),
		"go.mod":          "module example.com/" + name + "\n\ngo 1.26.0\n",
		"flashpoint.toml": apiConfig + webConfig(),
	} {
		if err := os.WriteFile(filepath.Join(root, f), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// writeConfig replaces the project's flashpoint.toml.
func writeConfig(t *testing.T, root, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "flashpoint.toml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// session is one worktree under a daemon of its own.
type session struct {
	t           *testing.T
	root, state string
	daemon      *exec.Cmd
	done        chan struct{}
	seen        int // lines of the flashpoint log already waited for
}

// startDaemon runs a daemon as a child, so a test can signal it.
func startDaemon(t *testing.T, root string, args ...string) *session {
	t.Helper()
	state, _ := filepath.EvalSymlinks(t.TempDir())
	s := &session{t: t, root: root, state: state, done: make(chan struct{})}
	s.daemon = exec.Command(flashpointBin, append([]string{"daemon"}, args...)...)
	s.daemon.Env = append(os.Environ(), "FLASHPOINT_STATE_DIR="+state)
	if err := s.daemon.Start(); err != nil {
		t.Fatal(err)
	}
	// Reap it as soon as it exits: an unreaped child still looks alive to
	// daemon stop, which waits for it.
	go func() { s.daemon.Wait(); close(s.done) }()
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("flashpoint log:\n%s", strings.Join(s.log("all"), "\n"))
		}
		s.daemon.Process.Signal(syscall.SIGTERM)
		select {
		case <-s.done:
		case <-time.After(30 * time.Second):
			s.daemon.Process.Kill()
		}
	})
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if code, out := s.fp("ls"); code == 0 {
			return s
		} else if time.Now().After(deadline) {
			t.Fatalf("the daemon did not start: %s", out)
		}
	}
}

// start brings the worktree at root up and waits until it is ready.
func start(t *testing.T, root string) *session {
	t.Helper()
	s := startDaemon(t, root)
	if code, out := s.fp("up", "--wait"); code != 0 {
		t.Fatalf("up: exit %d: %s", code, out)
	}
	s.wait("api ▸ ready in")
	return s
}

func (s *session) fp(args ...string) (int, string) { return fp(s.t, s.state, s.root, args...) }

// fp runs a flashpoint subcommand in dir against the daemon at state.
func fp(t *testing.T, state, dir string, args ...string) (int, string) {
	t.Helper()
	cmd := exec.Command(flashpointBin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "FLASHPOINT_STATE_DIR="+state)
	out, _ := cmd.CombinedOutput()
	return cmd.ProcessState.ExitCode(), string(out)
}

// log is one of the worktree's logs, or nothing when it is down.
func (s *session) log(name string) []string {
	c, err := runner.Client(s.root)
	if err != nil {
		return nil
	}
	resp, err := c.Get("http://flashpoint/logs/" + name + "?n=0")
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func (s *session) output() string { return strings.Join(s.log("flashpoint"), "\n") }

// wait waits for the api's next outcome, which must start with prefix.
func (s *session) wait(prefix string) {
	s.t.Helper()
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		lines := s.log("flashpoint")
		for ; s.seen < len(lines); s.seen++ {
			l := lines[s.seen]
			if !strings.HasPrefix(l, "api ▸ ready in") && !strings.HasPrefix(l, "api ▸ build failed") && !strings.HasPrefix(l, "api ▸ no change") &&
				(!strings.HasPrefix(l, "api ▸") || !strings.HasSuffix(l, "no variable changed")) {
				continue
			}
			s.seen++
			if !strings.HasPrefix(l, prefix) {
				s.t.Fatalf("got %q, want %q", l, prefix)
			}
			return
		}
	}
	s.t.Fatalf("timed out waiting for %q", prefix)
}

func (s *session) status() runner.StatusDoc {
	s.t.Helper()
	c, err := runner.Client(s.root)
	if err != nil {
		s.t.Fatal(err)
	}
	resp, err := c.Get("http://flashpoint/status")
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	var d runner.StatusDoc
	if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
		s.t.Fatal(err)
	}
	return d
}

// api is where the api listens; these daemons run no gateway.
func (s *session) api() string { return "http://" + s.status().Component("api").Local }

// testDials counts every connection the tests open to the API.
var testDials atomic.Int64

// client is shared, with enough idle connections for the probes, so they
// reuse keep-alive connections instead of churning through ephemeral ports.
var client = &http.Client{
	Timeout: 5 * time.Second,
	Transport: &http.Transport{
		MaxIdleConnsPerHost: 8,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			testDials.Add(1)
			// As browsers do: *.localhost is this machine, DNS or no DNS.
			if h, p, _ := net.SplitHostPort(addr); strings.HasSuffix(h, ".localhost") {
				addr = net.JoinHostPort("127.0.0.1", p)
			}
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	},
}

func get(url string) (string, error) {
	res, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK {
		return string(b), &statusError{res.StatusCode}
	}
	return string(b), nil
}

type statusError struct{ code int }

func (e *statusError) Error() string { return "status " + strconv.Itoa(e.code) }

func edit(t *testing.T, root, old, new string) {
	t.Helper()
	p := filepath.Join(root, "main.go")
	b, _ := os.ReadFile(p)
	if !strings.Contains(string(b), old) {
		t.Fatalf("main.go has no %q", old)
	}
	if err := os.WriteFile(p, []byte(strings.Replace(string(b), old, new, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
}

// portOpen reports whether anything answers at addr ("localhost:41000").
func portOpen(addr string) bool {
	_, port, _ := net.SplitHostPort(addr)
	for _, host := range []string{"127.0.0.1", "::1"} {
		if c, err := net.DialTimeout("tcp", net.JoinHostPort(host, port), 100*time.Millisecond); err == nil {
			c.Close()
			return true
		}
	}
	return false
}

// spans groups failure times into outages: failures less than gap apart
// belong to the same one. It returns the longest outage.
func longestOutage(times []time.Time, gap time.Duration) time.Duration {
	var longest time.Duration
	for i := 0; i < len(times); {
		j := i
		for j+1 < len(times) && times[j+1].Sub(times[j]) < gap {
			j++
		}
		longest = max(longest, times[j].Sub(times[i]))
		i = j + 1
	}
	return longest
}

func TestRestartGapIsBounded(t *testing.T) {
	r := start(t, project(t, t.TempDir(), "gap"))
	root, url := r.root, r.api()+"/api/hello"
	probeBefore := r.status().ProbeDials
	dialsBefore := testDials.Load()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	var ok atomic.Int64
	var sawNew atomic.Bool
	var mu sync.Mutex
	var failures []time.Time
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for ctx.Err() == nil {
				body, err := get(url)
				if err != nil {
					mu.Lock()
					failures = append(failures, time.Now())
					mu.Unlock()
				} else {
					ok.Add(1)
					if strings.Contains(body, "Hello from flashpoint") {
						sawNew.Store(true)
					}
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
	// A failed wait below must not leave the probes running.
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})
	nfail := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(failures)
	}

	time.Sleep(200 * time.Millisecond)
	// A broken build must leave the running server answering throughout.
	edit(t, root, `const message =`, `const message`)
	r.wait("api ▸ build failed")
	time.Sleep(200 * time.Millisecond)
	if n := nfail(); n > 0 {
		t.Fatalf("%d requests failed while a broken build ran; the old server should have kept serving", n)
	}
	// Fixed, with a new message: one restart.
	edit(t, root, `const message "Hello from Go"`, `const message = "Hello from flashpoint"`)
	r.wait("api ▸ ready in")
	time.Sleep(200 * time.Millisecond)
	cancel()
	wg.Wait()

	mu.Lock()
	outage := longestOutage(failures, 200*time.Millisecond)
	n := len(failures)
	mu.Unlock()
	t.Logf("restart: %d failed requests, longest outage %v, %d ok", n, outage, ok.Load())
	if outage > maxOutage {
		t.Fatalf("the API was down for %v during the restart", outage)
	}
	if !sawNew.Load() {
		t.Fatal("never saw the new build's response")
	}
	// Each probe reconnects once after the restart, and each failed request
	// was one refused dial; anything beyond that is churn.
	const probes, restarts = 4, 1
	td := testDials.Load() - dialsBefore
	pd := r.status().ProbeDials - probeBefore
	bound := int64(probes*(restarts+1) + n + 2)
	t.Logf("dials: test probes %d (bound %d), flashpoint probes %d (bound %d)", td, bound, pd, 10*restarts)
	if td > bound {
		t.Errorf("test probes opened %d connections for %d restart(s)", td, restarts)
	}
	if pd > 10*restarts {
		t.Errorf("flashpoint opened %d probe connections for %d restart(s)", pd, restarts)
	}
}

func TestIdenticalBinaryIsNotRestarted(t *testing.T) {
	r := start(t, project(t, t.TempDir(), "same"))
	before, _ := get(r.api() + "/api/hello")
	// The same bytes again, as a formatter or a branch switch writes them.
	p := filepath.Join(r.root, "main.go")
	b, _ := os.ReadFile(p)
	os.WriteFile(p, b, 0o644)
	r.wait("api ▸ no change")
	after, _ := get(r.api() + "/api/hello")
	if before == "" || before != after {
		t.Fatalf("restarted: %q then %q", before, after)
	}
}

func TestStopLeavesNothingBehind(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		t.Run(sig.String(), func(t *testing.T) {
			r := start(t, project(t, t.TempDir(), "gone"))
			api, web := r.status().Component("api").Local, r.status().Component("web").Local
			if !portOpen(api) || !portOpen(web) {
				t.Fatal("ready, but not listening")
			}
			r.daemon.Process.Signal(sig)
			<-r.done
			if code := r.daemon.ProcessState.ExitCode(); sig == syscall.SIGTERM && code != 0 {
				t.Fatalf("exit code %d after SIGTERM", code)
			}
			// After SIGKILL only the shims' pipe watch can clean up.
			for deadline := time.Now().Add(5 * time.Second); (portOpen(api) || portOpen(web)) && time.Now().Before(deadline); {
				time.Sleep(50 * time.Millisecond)
			}
			if portOpen(api) || portOpen(web) {
				t.Fatalf("a port is still held after %v", sig)
			}
		})
	}
}

// Addresses are written down in configs, so the gateway's port is not
// moved: up says who has it, and leaves them alone.
func TestPortInUseFailsWithoutKilling(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	if exec.Command("docker", "info").Run() != nil {
		t.Skip("no Docker engine")
	}
	s := startDaemon(t, project(t, t.TempDir(), "clash"), "--port", port)
	code, out := s.fp("up")
	if code != exitPort || !strings.Contains(out, "needs port "+port) || !strings.Contains(out, "(pid "+strconv.Itoa(os.Getpid())+")") {
		t.Fatalf("exit %d, want %d naming this process: %s", code, exitPort, out)
	}
	if c, err := net.Dial("tcp", ln.Addr().String()); err != nil {
		t.Fatal("the holder was disturbed")
	} else {
		c.Close()
	}
}

func TestOfflinePageExplainsAFailedBuild(t *testing.T) {
	root := project(t, t.TempDir(), "broken")
	edit(t, root, `const message =`, `const message`)
	r := startDaemon(t, root)
	code, out := r.fp("up", "--wait")
	if code != exitError || !strings.Contains(out, "api: build failed") || !strings.Contains(out, "main.go:") {
		t.Fatalf("up --wait on a broken build: exit %d: %s", code, out)
	}
	r.wait("api ▸ build failed")
	// The page is up a moment after the log says the build failed.
	var body string
	var err error
	var se *statusError
	for range 100 {
		if body, err = get(r.api() + "/api/hello"); errors.As(err, &se) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if se == nil || se.code != http.StatusServiceUnavailable {
		t.Fatalf("err %v, want a 503", err)
	}
	if !strings.Contains(body, "failed") || !strings.Contains(body, "main.go:") {
		t.Fatalf("body %q", body)
	}
	edit(t, root, `const message`, `const message =`)
	r.wait("api ▸ ready in")
	if _, err := get(r.api() + "/api/hello"); err != nil {
		t.Fatal(err)
	}
}

func TestReloadWait(t *testing.T) {
	root := project(t, t.TempDir(), "manual")
	// Nothing watched: only a reload rebuilds.
	writeConfig(t, root, strings.Replace(apiConfig, "watch = [\"**/*.go\", \"go.mod\"]\n", "", 1)+webConfig())
	r := startDaemon(t, root)
	if code, out := r.fp("reload", "--wait"); code != exitNotRunning {
		t.Fatalf("exit %d with nothing running, want %d: %s", code, exitNotRunning, out)
	}
	if code, out := r.fp("up", "--wait"); code != 0 {
		t.Fatalf("up: %d %s", code, out)
	}
	edit(t, root, `"Hello from Go"`, `"Hello by cli"`)
	time.Sleep(400 * time.Millisecond)
	if strings.Contains(r.output(), "main.go changed") {
		t.Fatal("rebuilt on a change to a file nobody watches")
	}
	web := func() string { return strings.Join(r.log("web"), "\n") }
	before := web()
	// Every component flashpoint rebuilds, which the web server is not.
	code, out := r.fp("reload", "--wait")
	if code != 0 || !strings.HasPrefix(out, "ready in") {
		t.Fatalf("exit %d: %s", code, out)
	}
	if body, _ := get(r.api() + "/api/hello"); !strings.Contains(body, "Hello by cli") {
		t.Fatalf("reload --wait returned before the new build served: %q", body)
	}
	if !strings.Contains(r.output(), "reload requested (cli)") {
		t.Fatal("no reload reason in the log")
	}
	if web() != before {
		t.Fatal("reload restarted the web server too")
	}
	if code, out := r.fp("reload", "web", "--wait"); code != 0 || web() == before {
		t.Fatalf("reload web: %d %s", code, out)
	}
	if code, out := r.fp("reload", "nope"); code != exitUsage || !strings.Contains(out, "the components are api, web") {
		t.Fatalf("reload nope: %d %s", code, out)
	}

	edit(t, root, `const message =`, `const message`)
	if code, out = r.fp("reload", "--wait"); code != exitError || !strings.Contains(out, "main.go:") || !strings.Contains(out, "syntax error") {
		t.Fatalf("exit %d: %s", code, out)
	}
	if d := r.status(); d.State != "build failed" || !d.Component("api").Serving {
		t.Fatalf("status %+v", d)
	}
	code, out = r.fp("logs", "api", "--since-build")
	if code != 0 || !strings.HasPrefix(out, "--- build #3 started") || !strings.Contains(out, "syntax error") || strings.Contains(out, "listening on") {
		t.Fatalf("logs --since-build: %d %q", code, out)
	}
}

func TestIdleOpensNoConnections(t *testing.T) {
	r := start(t, project(t, t.TempDir(), "idle"))
	time.Sleep(time.Second)
	before := r.status().ProbeDials
	time.Sleep(10 * time.Second)
	if after := r.status().ProbeDials; after != before {
		t.Fatalf("flashpoint opened %d connections while idle", after-before)
	}
}

// The latest build is what counts, whatever else happens.
func TestEnvChangeKeepsAFailedBuildInSight(t *testing.T) {
	root := project(t, t.TempDir(), "sight")
	writeConfig(t, root, "env_files = [\".env\"]\n"+apiConfig)
	r := start(t, root)
	edit(t, root, `const message =`, `const message`)
	r.wait("api ▸ build failed")
	os.WriteFile(filepath.Join(root, ".env"), []byte("A=1\n"), 0o644)
	r.wait("api ▸ build failed")
	if d := r.status(); d.State != "build failed" || !strings.Contains(d.Component("api").Detail, "main.go:") {
		t.Errorf("status %+v", d)
	}
}

func TestDeafComponentIsNotReadyAfterTheSameBuild(t *testing.T) {
	root := project(t, t.TempDir(), "still-deaf")
	os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n\nimport \"time\"\n\nfunc main() { time.Sleep(time.Hour) }\n"), 0o644)
	writeConfig(t, root, apiConfig+"ready_timeout = \"1s\"\n")
	r := startDaemon(t, root)
	r.fp("up", "--wait")
	if code, out := r.fp("reload", "--wait"); code != exitError || !strings.Contains(out, "not listening on $PORT") {
		t.Errorf("reload of a server that never listened: %d %s", code, out)
	}
}

func TestNotListeningHint(t *testing.T) {
	root := project(t, t.TempDir(), "deaf")
	writeConfig(t, root, "[api]\nrun = \"sleep 60\"\nready_timeout = \"1s\"\n")
	r := startDaemon(t, root)
	code, out := r.fp("up", "--wait")
	if code != exitError || !strings.Contains(out, "not listening on $PORT") || !strings.Contains(out, "address = false") {
		t.Fatalf("exit %d: %s", code, out)
	}
}

func TestUnknownCommandStartsNothing(t *testing.T) {
	root := project(t, t.TempDir(), "typo")
	state, _ := filepath.EvalSymlinks(t.TempDir())
	code, out := fp(t, state, root, "relaod")
	if code != exitUsage || !strings.Contains(out, `unknown command "relaod" (did you mean reload?)`) {
		t.Fatalf("exit %d: %s", code, out)
	}
	if code, _ := fp(t, state, root, "ls"); code != exitNotRunning {
		t.Fatal("a daemon started")
	}
}

func TestStatusCommand(t *testing.T) {
	r := startDaemon(t, project(t, t.TempDir(), "asked"))
	if code, out := r.fp("status"); code != exitNotRunning {
		t.Fatalf("exit %d with nothing running, want %d: %s", code, exitNotRunning, out)
	}
	if code, out := r.fp("up", "--wait"); code != 0 {
		t.Fatalf("up: %d %s", code, out)
	}
	code, out := r.fp("status")
	if code != 0 || !strings.Contains(out, "api  ready") || !strings.Contains(out, "web  ready") || !strings.Contains(out, r.api()) {
		t.Fatalf("exit %d: %s", code, out)
	}
	if code, out = r.fp("status", "--json"); code != 0 || !strings.Contains(out, `"state": "ready"`) {
		t.Fatalf("exit %d: %s", code, out)
	}
}

func TestEnvFileChangeRestartsWithoutBuilding(t *testing.T) {
	root := project(t, t.TempDir(), "envy")
	edit(t, root, `"message": message,`, `"message": os.Getenv("GREETING"),`)
	edit(t, root, `const message = "Hello from Go"`, ``)
	writeConfig(t, root, "env_files = [\".env\"]\n\n[env]\nGREETING = \"default\"\n\n"+apiConfig+webConfig())
	envPath := filepath.Join(root, ".env")
	os.WriteFile(envPath, []byte("GREETING=first\n"), 0o644)
	r := start(t, root)
	if body, _ := get(r.api() + "/api/hello"); !strings.Contains(body, "first") {
		t.Fatalf("body %q", body)
	}
	os.WriteFile(envPath, []byte("# a comment\nGREETING=first\n"), 0o644)
	r.wait("api ▸ .env changed; no variable changed")
	os.WriteFile(envPath, []byte("GREETING=second\n"), 0o644)
	r.wait("api ▸ ready in")
	if body, _ := get(r.api() + "/api/hello"); !strings.Contains(body, "second") {
		t.Fatalf("body %q", body)
	}
	out := r.output()
	if !strings.Contains(out, "api ▸ .env changed (GREETING); restarting") || !strings.Contains(out, "(restart only)") {
		t.Fatal("no env restart in the log")
	}
	// Every component gets the env files: the web server too.
	for i := 0; i < 100 && !strings.Contains(out, "web ▸ .env changed (GREETING)"); i++ {
		time.Sleep(20 * time.Millisecond)
		out = r.output()
	}
	if !strings.Contains(out, "web ▸ .env changed (GREETING); restarting") {
		t.Fatal("the web server did not get the new environment")
	}
	if strings.Contains(out, "; building") {
		t.Fatal("an env change rebuilt the server")
	}
}

func TestNoConfigFails(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/x\n\ngo 1.26.0\n"), 0o644)
	if code, out := fp(t, t.TempDir(), root, "up"); code != exitError || !strings.Contains(out, "no flashpoint.toml in") {
		t.Fatalf("exit %d: %s", code, out)
	}
}

// A component can be anything: here a script flashpoint restarts, a worker
// that listens on nothing, and a build with nothing to run.
func TestComponentsOfEveryKind(t *testing.T) {
	root := project(t, t.TempDir(), "kinds")
	writeConfig(t, root, `
[api]
run = "exec `+stubWebBin+` $PORT"
watch = ["app/*.txt"]

[worker]
run = "echo working on $WORKTREE; exec sleep 600"
address = false

[gen]
build = "cat app/in.txt > app/out.gen"
watch = ["app/in.txt"]
`)
	os.MkdirAll(filepath.Join(root, "app"), 0o755)
	in := filepath.Join(root, "app", "in.txt")
	os.WriteFile(in, []byte("v1"), 0o644)
	r := start(t, root)
	d := r.status()
	if d.State != "ready" || d.Component("worker").URL != "" || d.Component("gen").URL != "" || d.Component("api").URL == "" {
		t.Fatalf("status %+v", d)
	}
	if got := r.log("worker"); !strings.Contains(strings.Join(got, "\n"), "working on kinds") {
		t.Fatalf("worker's log %q", got)
	}
	os.WriteFile(in, []byte("v2"), 0o644)
	r.wait("api ▸ ready in")
	out := r.output()
	if !strings.Contains(out, "api ▸ app/in.txt changed; restarting") || !strings.Contains(out, "(restart only)") {
		t.Fatalf("no restart-only cycle:\n%s", out)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if b, _ := os.ReadFile(filepath.Join(root, "app", "out.gen")); string(b) == "v2" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("gen did not run again")
		}
	}
	if strings.Contains(out, "worker ▸ app/in.txt") {
		t.Fatal("a change the worker does not watch restarted it")
	}
}

// What a component needs may not answer the moment its container runs, so
// one that exits while the stack starts is started again.
func TestEarlyExitIsRetried(t *testing.T) {
	root := project(t, t.TempDir(), "impatient")
	// api exits before it listens, worker after it has been ready; each does
	// so twice.
	count := func(name string) string {
		return "echo x >> " + name + ".starts; if [ $(wc -l < " + name + ".starts) -lt 3 ]; then "
	}
	writeConfig(t, root, `
[api]
run = "`+count("api")+`echo no database; exit 7; fi; exec `+stubWebBin+` $PORT"

[worker]
run = "`+count("worker")+`sleep 1; exit 8; fi; exec sleep 600"
address = false
`)
	starts := func(name string) int {
		b, _ := os.ReadFile(filepath.Join(root, name+".starts"))
		return strings.Count(string(b), "x")
	}
	r := startDaemon(t, root)
	if code, out := r.fp("up", "--wait"); code != 0 {
		t.Fatalf("up: %d %s", code, out)
	}
	if log := r.output(); !strings.Contains(log, "api ▸ exited with code 7 while the stack was starting; trying again in 1s (1 of 3)") || !strings.Contains(log, "in 2s (2 of 3)") || starts("api") != 3 {
		t.Fatalf("%d starts of api:\n%s", starts("api"), log)
	}
	for deadline := time.Now().Add(20 * time.Second); starts("worker") < 3 && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(1500 * time.Millisecond) // it now stays up
	if d := r.status(); d.State != "ready" || starts("worker") != 3 {
		t.Fatalf("%d starts of worker: %+v", starts("worker"), d)
	}
}

// One that never starts is given up on, and says so; a reload during the
// retries does not wait for them.
func TestEarlyExitIsGivenUpOn(t *testing.T) {
	root := project(t, t.TempDir(), "hopeless")
	writeConfig(t, root, "[api]\nrun = \"echo x >> starts; test -f ok || exit 7; exec "+stubWebBin+" $PORT\"\n")
	r := startDaemon(t, root)
	if code, out := r.fp("up", "--wait"); code != exitError || !strings.Contains(out, "api: crashed: exited with code 7, after 3 retries") {
		t.Fatalf("up: %d %s", code, out)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "starts")); strings.Count(string(b), "x") != 4 {
		t.Fatalf("starts: %q", b)
	}
	if code, out := r.fp("reload", "api"); code != 0 {
		t.Fatalf("reload: %d %s", code, out)
	}
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(r.status().Component("api").Detail, "retry 3 of 3") && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	os.WriteFile(filepath.Join(root, "ok"), nil, 0o644)
	t0 := time.Now()
	if code, out := r.fp("reload", "api", "--wait"); code != 0 {
		t.Fatalf("reload once it can start: %d %s", code, out)
	}
	if took := time.Since(t0); took > 3*time.Second {
		t.Errorf("the reload took %v", took)
	}
}

// A launcher no build writes says nothing of whether the build changed
// anything.
func TestBuildBehindALauncherRestarts(t *testing.T) {
	root := project(t, t.TempDir(), "launched")
	os.WriteFile(filepath.Join(root, "start.sh"), []byte("#!/bin/sh\nexec bin/api\n"), 0o755)
	writeConfig(t, root, strings.Replace(apiConfig, `run = "bin/api"`, `run = "./start.sh"`, 1))
	r := start(t, root)
	edit(t, root, `"Hello from Go"`, `"Hello again"`)
	r.wait("api ▸ ready in")
	if body, _ := get(r.api() + "/api/hello"); !strings.Contains(body, "Hello again") {
		t.Fatalf("the old build still answers: %q", body)
	}
}

// down does not wait for a build to finish, and takes all of it along.
func TestDownStopsARunningBuild(t *testing.T) {
	root := project(t, t.TempDir(), "slow")
	writeConfig(t, root, "[api]\nbuild = \"echo building; sleep 300; true\"\nrun = \"true\"\n")
	r := startDaemon(t, root)
	if code, out := r.fp("up"); code != 0 {
		t.Fatalf("up: %d %s", code, out)
	}
	for deadline := time.Now().Add(10 * time.Second); r.status().State != "building" && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	t0 := time.Now()
	// Flags may follow the name.
	if code, out := r.fp("down", "slow", "--purge"); code != 0 || !strings.Contains(out, "containers and volumes removed") {
		t.Fatalf("down: %d %s", code, out)
	}
	if took := time.Since(t0); took > 10*time.Second {
		t.Fatalf("down took %v", took)
	}
}

func TestLogsFollowAComponent(t *testing.T) {
	r := start(t, project(t, t.TempDir(), "followed"))
	cmd := exec.Command(flashpointBin, "logs", "api", "-f")
	cmd.Dir, cmd.Env = r.root, append(os.Environ(), "FLASHPOINT_STATE_DIR="+r.state)
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	defer cmd.Process.Kill()
	lines := make(chan string, 100)
	go func() {
		for sc := bufio.NewScanner(out); sc.Scan(); {
			lines <- sc.Text()
		}
	}()
	expect := func(want string) {
		t.Helper()
		for timeout := time.After(20 * time.Second); ; {
			select {
			case l := <-lines:
				if strings.Contains(l, want) {
					return
				}
			case <-timeout:
				t.Fatalf("no %q", want)
			}
		}
	}
	expect("--- build #1 ok")
	// Asked for by name, it restarts though nothing changed.
	if code, out := r.fp("reload", "api", "--wait"); code != 0 || !strings.HasPrefix(out, "ready in") {
		t.Fatalf("reload api: %d %s", code, out)
	}
	expect("--- build #2 started")
	expect("listening on")
}

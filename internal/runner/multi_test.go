//go:build unix

package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/danielloader/flashpoint/internal/config"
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

// greeter answers GET / with its GREETING and pid; PORT picks its port.
const greeter = `package main

import (
	"encoding/json"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"context"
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

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// readySink signals each time the API becomes ready.
type readySink struct {
	mu    sync.Mutex
	last  event.APIState
	ready chan struct{}
	lines []string
}

func (s *readySink) Line(l event.Line) {
	s.mu.Lock()
	s.lines = append(s.lines, l.Source.String()+" "+l.Text)
	s.mu.Unlock()
}

func (s *readySink) Status(st event.Status) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st.API == event.APIReady && s.last != event.APIReady {
		select {
		case s.ready <- struct{}{}:
		default:
		}
	}
	s.last = st.API
}

type answer struct {
	Greeting string `json:"greeting"`
	Pid      int    `json:"pid"`
}

func ask(t *testing.T, port int) answer {
	t.Helper()
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/", port))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var a answer
	if err := json.NewDecoder(resp.Body).Decode(&a); err != nil {
		t.Fatal(err)
	}
	return a
}

// without drops the named variables from env.
func without(env []string, names ...string) []string {
	var out []string
outer:
	for _, kv := range env {
		for _, n := range names {
			if strings.HasPrefix(kv, n+"=") {
				continue outer
			}
		}
		out = append(out, kv)
	}
	return out
}

// TestTwoWorktreesInOneProcess is the daemon's premise: one process runs
// two projects side by side, each in the environment it was given rather
// than the process's own, each with its own control socket.
func TestTwoWorktreesInOneProcess(t *testing.T) {
	if testing.Short() {
		t.Skip("builds two Go servers")
	}
	t.Setenv("FLASHPOINT_CACHE_DIR", t.TempDir())
	// The daemon's own environment must not reach either project.
	t.Setenv("GREETING", "from-the-daemon")
	t.Setenv("APP_PORT", "1")

	type wt struct {
		name, root string
		port       int
		sink       *readySink
		done       chan error
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var trees []*wt
	for _, name := range []string{"alpha", "beta"} {
		root, _ := filepath.EvalSymlinks(t.TempDir())
		port := freePort(t)
		files := map[string]string{
			"go.mod":  "module example.com/" + name + "\n\ngo 1.26.0\n",
			"main.go": greeter,
			// The app maps the caller's APP_PORT onto its own PORT; flashpoint
			// is told the port, as today.
			// Each worktree's own values, in its own env file.
			".env.worktree":   fmt.Sprintf("GREETING=%s\nAPP_PORT=%d\n", name, port),
			"flashpoint.toml": fmt.Sprintf("env_files = [\".env\", \".env.worktree\"]\n\n[api]\nbuild = \"go build -o $OUT .\"\nrun = \"$OUT\"\nwatch = [\"**/*.go\"]\nport = %d\nenv = { PORT = \"${APP_PORT}\" }\n\n[web]\nenabled = false\n\n[watch]\ndebounce = \"50ms\"\n", port),
		}
		for f, body := range files {
			if err := os.WriteFile(filepath.Join(root, f), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		f, err := config.Load(root)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := config.Resolve(root, f, config.Overrides{})
		if err != nil {
			t.Fatal(err)
		}
		w := &wt{name: name, root: root, port: port, sink: &readySink{ready: make(chan struct{}, 1)}, done: make(chan error, 1)}
		// The shell's GREETING must not reach the stack.
		env := append(without(os.Environ(), "GREETING", "APP_PORT"), "GREETING=from-the-shell")
		go func() { w.done <- Run(ctx, plan, w.sink, nil, Options{Env: env, NoSignals: true}) }()
		trees = append(trees, w)
	}

	waitReady := func(w *wt) {
		t.Helper()
		select {
		case <-w.sink.ready:
		case err := <-w.done:
			t.Fatalf("%s stopped: %v", w.name, err)
		case <-time.After(90 * time.Second):
			w.sink.mu.Lock()
			t.Fatalf("%s never became ready:\n%s", w.name, strings.Join(w.sink.lines, "\n"))
		}
	}
	for _, w := range trees {
		waitReady(w)
	}
	before := map[string]answer{}
	for _, w := range trees {
		a := ask(t, w.port)
		if a.Greeting != w.name {
			t.Fatalf("%s's server says GREETING=%q", w.name, a.Greeting)
		}
		before[w.name] = a
	}

	// A change in alpha rebuilds alpha alone.
	alpha, beta := trees[0], trees[1]
	edited := strings.Replace(greeter, `"pid": os.Getpid()`, `"pid": os.Getpid(), "v": 2`, 1)
	if err := os.WriteFile(filepath.Join(alpha.root, "main.go"), []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	waitReady(alpha)
	if a := ask(t, alpha.port); a.Pid == before["alpha"].Pid || a.Greeting != "alpha" {
		t.Fatalf("alpha after its edit: %+v (was %+v)", a, before["alpha"])
	}
	if b := ask(t, beta.port); b.Pid != before["beta"].Pid {
		t.Fatalf("beta restarted for alpha's edit: %+v (was %+v)", b, before["beta"])
	}

	// Each worktree's own control socket reaches its own project.
	res, err := Request(beta.root, "/reload", true, 60*time.Second)
	if err != nil || !res.OK {
		t.Fatalf("reload beta: %+v, %v", res, err)
	}
	if a := ask(t, alpha.port); a.Pid == before["alpha"].Pid {
		t.Fatal("alpha lost its rebuild")
	}

	cancel()
	for _, w := range trees {
		select {
		case err := <-w.done:
			if err != nil {
				t.Errorf("%s: %v", w.name, err)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("%s did not stop", w.name)
		}
		if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", w.port), 200*time.Millisecond); err == nil {
			c.Close()
			t.Errorf("%s's port is still answering after stop", w.name)
		}
	}
}

// Package daemon runs many worktrees' stacks in one process: it registers
// worktrees, gives "auto" ports from one pool so they never clash, limits
// how many builds run at once, and streams every worktree's events to any
// number of viewers over a unix socket.
package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/danielloader/flashpoint/internal/capture"
	"github.com/danielloader/flashpoint/internal/config"
	"github.com/danielloader/flashpoint/internal/event"
	"github.com/danielloader/flashpoint/internal/gitlock"
	"github.com/danielloader/flashpoint/internal/gitstate"
	"github.com/danielloader/flashpoint/internal/pull"
	"github.com/danielloader/flashpoint/internal/runner"
	"github.com/danielloader/flashpoint/internal/sock"
)

// StateDir is the daemon's directory: $FLASHPOINT_STATE_DIR, else
// $XDG_STATE_HOME/flashpoint, else ~/.local/state/flashpoint.
func StateDir() (string, error) {
	dir := os.Getenv("FLASHPOINT_STATE_DIR")
	if dir == "" {
		if x := os.Getenv("XDG_STATE_HOME"); x != "" {
			dir = filepath.Join(x, "flashpoint")
		} else {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			dir = filepath.Join(home, ".local", "state", "flashpoint")
		}
	}
	return dir, os.MkdirAll(dir, 0o700)
}

// SocketPath is where the daemon for stateDir listens: daemon.sock there,
// unless that is longer than a unix socket path may be; then a name derived
// from it in a private per-user directory, never a shared one.
func SocketPath(stateDir string) (string, error) {
	return sock.Path(stateDir, "daemon.sock")
}

// Listen opens the daemon's socket for stateDir, reachable only by this user.
func Listen(stateDir string) (net.Listener, error) {
	p, err := SocketPath(stateDir)
	if err != nil {
		return nil, err
	}
	return sock.Listen(p)
}

// Options configure a Daemon.
type Options struct {
	StateDir string
	// Builds is how many builds may run at once across all worktrees.
	Builds int
	// Tests is how many `flashpoint test` runs may run at once across all
	// worktrees; the rest queue.
	Tests int
	// RouterPort is where the gateway answers on loopback; 0 runs none, and
	// worktrees have only their localhost ports. PostgresPort is the port
	// every worktree's Postgres shares there.
	RouterPort   int
	PostgresPort int
	// GatewayProject is the gateway's compose project; default
	// flashpoint-gateway. Tests set their own.
	GatewayProject string
	// Build identifies the daemon's binary (BinaryID), so a client from
	// another build can say the daemon is stale.
	Build BuildInfo
	// CheckEvery is how often the daemon looks for worktrees whose folder
	// is gone (default 15s); two misses in a row remove the worktree's
	// whole stack, its containers and volumes included.
	CheckEvery time.Duration
	// Ports is the range "auto" ports come from; default 41000-41999. It
	// sits below the ports the kernel hands out for outgoing connections on
	// macOS (49152 up), so one of those cannot take a port between the
	// daemon picking it and the app binding it.
	Ports [2]int
	// Log receives the daemon's own messages.
	Log io.Writer
}

// Daemon supervises registered worktrees.
type Daemon struct {
	opts  Options
	hub   *hub
	slots chan struct{}
	tests *testQueue
	// gw is the gateway, nil without one; gwErr says why. ready closes once
	// that is known and the worktrees of the last run are back: a client's Up that came
	// between would be replaced by its own older registration.
	gw    atomic.Pointer[gateway]
	gwErr error
	ready chan struct{}

	git   gitstate.Cache
	pulls pull.Cache
	gwMu  sync.Mutex // guards gwErr, and is held while the gateway opens

	mu   sync.Mutex
	wts  map[string]*worktree // by name
	held map[int]string       // port -> worktree name
	// kept are registered worktrees that could not be brought back after a
	// restart for a reason that may pass; the registry keeps them.
	kept []UpRequest
}

type worktree struct {
	Name string
	Root string
	Env  []string

	plan    *config.Plan
	rec     *capture.Recorder // nil without a gateway
	lockDir string            // git's directory for the worktree, while flashpoint locks it
	reload  chan []string
	cancel  context.CancelFunc
	done    chan struct{}
}

// UpRequest is POST /worktrees.
type UpRequest struct {
	Root string   `json:"root"`
	Name string   `json:"name,omitempty"`
	Env  []string `json:"env"`
	// Ports are the ports the worktree had last time, by config key; an
	// "auto" port gets the same one back when it is free. The registry
	// keeps them, so URLs survive a daemon restart.
	Ports map[string]int `json:"ports,omitempty"`
	// Lock is git's directory for the worktree while flashpoint locks it,
	// so a restarted daemon can unlock a worktree whose folder is gone.
	Lock string `json:"lock,omitempty"`
}

// Info describes one registered worktree.
type Info struct {
	Name string `json:"name"`
	Root string `json:"root"`
	// URL is its own page, with links to everything in it.
	URL    string           `json:"url,omitempty"`
	Status runner.StatusDoc `json:"status"`
	// Git is its uncommitted and unpushed work, in a listing; nil when git
	// cannot say.
	Git *gitstate.State `json:"git,omitempty"`
	// Pull is its branch's pull request, once gh has found one.
	Pull *pull.Request `json:"pull,omitempty"`
}

// New returns a daemon; Serve runs it.
func New(opts Options) *Daemon {
	if opts.Builds < 1 {
		opts.Builds = 2
	}
	if opts.Ports[0] == 0 {
		opts.Ports = [2]int{41000, 41999}
	}
	if opts.Log == nil {
		opts.Log = io.Discard
	}
	return &Daemon{
		opts:  opts,
		hub:   newHub(),
		slots: make(chan struct{}, opts.Builds),
		tests: newTestQueue(opts.Tests),
		ready: make(chan struct{}),
		wts:   map[string]*worktree{},
		held:  map[int]string{},
	}
}

func (d *Daemon) logf(format string, args ...any) {
	fmt.Fprintf(d.opts.Log, "%s %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
}

// Serve answers on ln until ctx ends or a client asks it to stop, then
// stops every worktree. The worktrees registered when it last stopped are
// brought back up first.
func (d *Daemon) Serve(ctx context.Context, ln net.Listener) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	srv := &http.Server{Handler: d.handler(stop), ReadHeaderTimeout: 5 * time.Second}
	go srv.Serve(ln)
	// The gateway first: worktrees brought back take their names from it.
	d.gatewayUp(ctx)
	defer func() {
		if gw := d.gw.Load(); gw != nil {
			gw.close()
		}
	}()
	go func() {
		defer close(d.ready)
		d.restore()
	}()
	go d.watchGone(ctx)
	<-ctx.Done()
	d.logf("stopping")
	shut, cancel := context.WithTimeout(context.Background(), time.Second)
	srv.Shutdown(shut)
	cancel()
	d.mu.Lock()
	wts := make([]*worktree, 0, len(d.wts))
	for _, w := range d.wts {
		wts = append(wts, w)
	}
	d.mu.Unlock()
	var wg sync.WaitGroup
	for _, w := range wts {
		wg.Go(func() { w.cancel(); <-w.done })
	}
	wg.Wait()
	return nil
}

// registry is the worktrees to bring back after a restart. It holds each
// worktree's environment, so it is private to the user.
func (d *Daemon) registryPath() string { return filepath.Join(d.opts.StateDir, "registry.json") }

func (d *Daemon) restore() {
	b, err := os.ReadFile(d.registryPath())
	if err != nil {
		return
	}
	var recs []UpRequest
	if err := json.Unmarshal(b, &recs); err != nil {
		d.logf("registry: %v", err)
		return
	}
	for _, r := range recs {
		_, err := d.up(r)
		switch {
		case err == nil:
		case errors.Is(err, config.ErrNoConfig) || errors.Is(err, os.ErrNotExist):
			d.logf("forgetting %s: %v", r.Root, err)
			if r.Lock != "" {
				gitlock.UnlockDir(r.Lock)
			}
		default:
			// It may come up next time; keep it registered.
			d.logf("could not bring back %s: %v", r.Root, err)
			d.mu.Lock()
			d.kept = append(d.kept, r)
			d.mu.Unlock()
		}
	}
	d.save()
}

// save writes the registry; call it without mu held.
func (d *Daemon) save() {
	d.mu.Lock()
	recs := make([]UpRequest, 0, len(d.wts)+len(d.kept))
	roots := map[string]bool{}
	for _, w := range d.wts {
		recs = append(recs, UpRequest{Root: w.Root, Name: w.Name, Env: w.Env, Ports: w.plan.PortKeys(), Lock: w.lockDir})
		roots[w.Root] = true
	}
	for _, r := range d.kept {
		if !roots[r.Root] {
			recs = append(recs, r)
		}
	}
	d.mu.Unlock()
	slices.SortFunc(recs, func(a, b UpRequest) int { return strings.Compare(a.Name, b.Name) })
	b, _ := json.MarshalIndent(recs, "", "  ")
	tmp := d.registryPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		d.logf("registry: %v", err)
		return
	}
	os.Rename(tmp, d.registryPath())
}

// UpError is a failure to bring a worktree up; Code is "config", "name",
// "port" or "gateway".
type UpError struct {
	Code string
	Err  error
}

func (e *UpError) Error() string { return e.Err.Error() }
func (e *UpError) Unwrap() error { return e.Err }

// nameFor turns a directory name into a hostname label.
func nameFor(root string) string { return config.Name(root) }

// Up registers the worktree at r.Root and starts its stack. Up again with
// the same environment changes nothing; with a different one, the stack
// restarts with it.
func (d *Daemon) Up(r UpRequest) (Info, error) {
	<-d.ready
	// What was in the gateway's way, such as Docker not running, may have
	// gone since.
	d.gatewayUp(context.Background())
	return d.up(r)
}

// gatewayUp starts the gateway, unless it runs or none is wanted.
func (d *Daemon) gatewayUp(ctx context.Context) {
	d.gwMu.Lock()
	defer d.gwMu.Unlock()
	if d.opts.RouterPort == 0 || d.gw.Load() != nil {
		return
	}
	gw, err := d.openGateway(ctx)
	d.gwErr = err
	if err != nil {
		d.logf("no gateway: %v", err)
		return
	}
	d.gw.Store(gw)
	d.logf("gateway on %s, Postgres on :%d", gw.ports.URL("localhost"), gw.ports.Postgres)
}

func (d *Daemon) up(r UpRequest) (Info, error) {
	// Every address goes through the gateway: a stack without it would
	// come up with nothing able to find anything.
	d.gwMu.Lock()
	err := d.gwErr
	d.gwMu.Unlock()
	if err != nil {
		var pe *runner.PortError
		if errors.As(err, &pe) {
			return Info{}, &UpError{"port", err}
		}
		return Info{}, &UpError{"gateway", fmt.Errorf("the gateway that gives every worktree its addresses did not start: %w\n  (flashpoint daemon --port 0 runs without one, on localhost ports only)", err)}
	}
	// Only what passes to a stack is kept, so the registry holds no
	// secret from an agent's shell (older clients sent everything).
	r.Env = config.Passthrough(r.Env)
	root, err := config.FindRoot(r.Root)
	if err != nil {
		return Info{}, &UpError{"config", err}
	}
	if root != filepath.Clean(r.Root) {
		return Info{}, &UpError{"config", fmt.Errorf("%s has no %s of its own", r.Root, config.FileName)}
	}
	if r.Name != "" && nameFor(r.Name) != r.Name {
		return Info{}, &UpError{"name", fmt.Errorf("name %q must be lower-case letters, digits and dashes", r.Name)}
	}

	d.mu.Lock()
	if w := d.wts[r.Name]; r.Name != "" && w != nil && w.Root != root {
		d.mu.Unlock()
		return Info{}, &UpError{"name", fmt.Errorf("the name %s is taken by %s; pass another with --name", r.Name, w.Root)}
	}
	for _, w := range d.wts {
		if w.Root != root {
			continue
		}
		if slices.Equal(w.Env, r.Env) && (r.Name == "" || r.Name == w.Name) {
			d.mu.Unlock()
			return d.Info(w.Name)
		}
		// New environment or name: restart it, on the same ports.
		if r.Ports == nil {
			r.Ports = w.plan.PortKeys()
		}
		delete(d.wts, w.Name)
		d.mu.Unlock()
		d.stop(w, "")
		d.mu.Lock()
		if r.Name == "" {
			r.Name = w.Name
		}
		break
	}
	name := r.Name
	if name == "" {
		base := nameFor(root)
		name = base
		for i := 2; d.wts[name] != nil; i++ {
			name = base + "-" + strconv.Itoa(i)
		}
	} else if w := d.wts[name]; w != nil {
		d.mu.Unlock()
		return Info{}, &UpError{"name", fmt.Errorf("the name %s is taken by %s; pass another with --name", name, w.Root)}
	}
	w, err := d.start(name, root, r.Env, r.Ports)
	if err != nil {
		d.releasePorts(name)
		d.mu.Unlock()
		return Info{}, err
	}
	d.wts[name] = w
	d.kept = slices.DeleteFunc(d.kept, func(k UpRequest) bool { return k.Root == root })
	d.lock(w)
	d.mu.Unlock()
	d.logf("up %s (%s)", name, root)
	d.save()
	return d.Info(name)
}

// start resolves the worktree's config and runs it; mu is held.
func (d *Daemon) start(name, root string, env []string, prefer map[string]int) (*worktree, error) {
	f, err := config.Load(root)
	if err != nil {
		return nil, &UpError{"config", err}
	}
	allocate := func(key string) (int, error) { return d.allocate(name, key, prefer) }
	plan, err := config.Resolve(root, f, allocate)
	if err != nil {
		return nil, &UpError{"config", err}
	}
	opts := runner.Options{Name: name, Env: env, Gateway: d.gateway()}
	if err := runner.Prepare(context.Background(), plan, opts, allocate); err != nil {
		return nil, &UpError{"config", err}
	}

	ctx, cancel := context.WithCancel(context.Background())
	w := &worktree{Name: name, Root: root, Env: env, plan: plan, reload: make(chan []string, 4), cancel: cancel, done: make(chan struct{})}
	started := make(chan struct{})
	errc := make(chan error, 1)
	opts.Reload, opts.BuildGate = w.reload, d.gate
	opts.OnStart = func() { close(started) }
	if gw := d.gw.Load(); gw != nil {
		names, usual := recordable(plan)
		w.rec = capture.New(capture.Options{
			Names: names, Default: usual,
			File:        filepath.Join(root, runner.StateDirName, "logs", "http.jsonl"),
			FileMaxSize: 10 << 20,
			Warn:        func(err error) { d.logf("%s: %v; carrying on without it", name, err) },
		})
		opts.Recorder = w.rec
		opts.Captured = func(bool) {
			if err := gw.settle(ctx); err != nil {
				d.logf("%s: %v", name, err)
			}
		}
		opts.Attach = func(ctx context.Context) error {
			// Up holds mu until the worktree is registered, and only then
			// are its routes served.
			d.mu.Lock()
			d.mu.Unlock() //nolint:staticcheck // waiting, not guarding
			return gw.settle(ctx)
		}
	}
	go func() {
		defer close(w.done)
		errc <- runner.Run(ctx, plan, d.hub.sinkFor(name), opts)
	}()
	select {
	case <-started:
		return w, nil
	case err := <-errc:
		cancel()
		d.hub.remove(name, "")
		var pe *runner.PortError
		if errors.As(err, &pe) {
			return nil, &UpError{"port", err}
		}
		return nil, &UpError{"config", err}
	}
}

// recordable is what HTTP capture can record, and what it does when told
// nothing more: the components flashpoint rebuilds, which are the ones being
// worked on, rather than every file a dev server sends.
func recordable(plan *config.Plan) (names, usual []string) {
	for _, c := range plan.Components {
		if c.Port == 0 {
			continue
		}
		names = append(names, c.Name)
		if c.Rebuilt() {
			usual = append(usual, c.Name)
		}
	}
	if len(usual) == 0 {
		usual = slices.Clone(names)
	}
	for _, s := range plan.Services() {
		if s.Kind == config.HTTPPort {
			names = append(names, s.Label())
		}
	}
	return names, usual
}

// gateway is the gateway's ports, or none.
func (d *Daemon) gateway() config.Gateway {
	if gw := d.gw.Load(); gw != nil {
		return gw.ports
	}
	return config.Gateway{}
}

// allocate gives key the port it had last time (prefer[key]) if that is
// still free, else the lowest port in the pool that no registered worktree
// holds, nothing listens on, and none of this worktree's other keys had last
// time: a key new to the config must not take a port its neighbour is about
// to ask for back. mu is held.
func (d *Daemon) allocate(name, key string, prefer map[string]int) (int, error) {
	reserved := map[int]bool{}
	for k, p := range prefer {
		if k != key {
			reserved[p] = true
		}
	}
	free := func(p int) bool {
		if _, taken := d.held[p]; taken {
			return false
		}
		// Not just a bind: macOS lets a wildcard bind share a port that
		// something (Docker's port forward, Vite) holds on 127.0.0.1.
		return runner.PortFree(p)
	}
	if p := prefer[key]; p > 0 && free(p) {
		d.held[p] = name
		return p, nil
	}
	for p := d.opts.Ports[0]; p <= d.opts.Ports[1]; p++ {
		if !reserved[p] && free(p) {
			d.held[p] = name
			return p, nil
		}
	}
	return 0, fmt.Errorf("every port in %d-%d is taken", d.opts.Ports[0], d.opts.Ports[1])
}

// releasePorts frees name's ports; mu is held.
func (d *Daemon) releasePorts(name string) {
	for p, n := range d.held {
		if n == name {
			delete(d.held, p)
		}
	}
}

// gate is the runner's BuildGate: Options.Builds builds at once.
func (d *Daemon) gate(ctx context.Context, queued func()) (func(), bool) {
	release := func() { <-d.slots }
	select {
	case d.slots <- struct{}{}:
		return release, true
	default:
	}
	queued()
	select {
	case d.slots <- struct{}{}:
		return release, true
	case <-ctx.Done():
		return nil, false
	}
}

// stop ends a worktree's stack and forgets it; call without mu held.
func (d *Daemon) stop(w *worktree, reason string) {
	w.cancel()
	<-w.done
	d.mu.Lock()
	d.releasePorts(w.Name)
	d.mu.Unlock()
	d.hub.remove(w.Name, reason)
}

// Down stops the named worktree's stack and unregisters it. With purge, its
// compose containers and volumes go too.
func (d *Daemon) Down(name string, purge bool) error { return d.down(name, purge, "") }

func (d *Daemon) down(name string, purge bool, reason string) error {
	d.mu.Lock()
	w := d.wts[name]
	delete(d.wts, name)
	d.kept = slices.DeleteFunc(d.kept, func(k UpRequest) bool { return k.Name == name })
	d.mu.Unlock()
	if w == nil {
		return fmt.Errorf("no worktree named %s", name)
	}
	d.stop(w, reason)
	d.unlock(w)
	d.logf("down %s", name)
	d.save()
	if purge {
		if err := runner.Purge(w.plan, logSink{d}, runner.Options{Name: name, Env: w.Env, Gateway: d.gateway()}); err != nil {
			return err
		}
		d.logf("purged %s", name)
	}
	return nil
}

// logSink writes a runner's lines to the daemon's log.
type logSink struct{ d *Daemon }

func (s logSink) Line(l event.Line)   { s.d.logf("%s", l.Text) }
func (s logSink) Status(event.Status) {}

// Info describes the named worktree.
func (d *Daemon) Info(name string) (Info, error) {
	d.mu.Lock()
	w := d.wts[name]
	d.mu.Unlock()
	if w == nil {
		return Info{}, fmt.Errorf("no worktree named %s", name)
	}
	d.hub.mu.Lock()
	st := d.hub.status[name]
	d.hub.mu.Unlock()
	in := Info{Name: name, Root: w.Root, Status: runner.StatusOf(st)}
	if g := d.gateway(); g.On() {
		in.URL = g.URL(name + ".localhost")
	}
	return in, nil
}

// List describes every worktree, by name.
func (d *Daemon) List() []Info {
	d.mu.Lock()
	names := make([]string, 0, len(d.wts))
	for n := range d.wts {
		names = append(names, n)
	}
	d.mu.Unlock()
	slices.Sort(names)
	out := make([]Info, 0, len(names))
	var roots []string
	for _, n := range names {
		if in, err := d.Info(n); err == nil {
			out = append(out, in)
			roots = append(roots, in.Root)
		}
	}
	for i, g := range d.git.Read(roots) {
		out[i].Git, out[i].Pull = g, d.pulls.Read(roots[i], g)
		if out[i].Pull.Merged() && g.Unpushed > 0 {
			// Merged, often as one new commit, and its branch deleted: no
			// remote has these commits, but the work is in.
			in := *g
			in.Unpushed = 0
			out[i].Git = &in
		}
	}
	return out
}

// Reload rebuilds the named components of a worktree, or every one that
// flashpoint rebuilds.
func (d *Daemon) Reload(name string, components []string) error {
	d.mu.Lock()
	w := d.wts[name]
	d.mu.Unlock()
	if w == nil {
		return fmt.Errorf("no worktree named %s", name)
	}
	select {
	case w.reload <- components:
	default:
	}
	return nil
}

func (d *Daemon) handler(stop func()) http.Handler {
	mux := http.NewServeMux()
	fail := func(w http.ResponseWriter, code int, kind string, err error) {
		writeJSON(w, code, map[string]string{"error": err.Error(), "code": kind})
	}
	mux.HandleFunc("GET /worktrees", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, d.List())
	})
	mux.HandleFunc("POST /worktrees", func(w http.ResponseWriter, r *http.Request) {
		var req UpRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			fail(w, http.StatusBadRequest, "request", err)
			return
		}
		in, err := d.Up(req)
		var ue *UpError
		switch {
		case errors.As(err, &ue) && ue.Code == "port":
			fail(w, http.StatusConflict, ue.Code, err)
		case errors.As(err, &ue) && ue.Code == "name":
			fail(w, http.StatusConflict, ue.Code, err)
		case errors.As(err, &ue) && ue.Code == "gateway":
			fail(w, http.StatusServiceUnavailable, ue.Code, err)
		case err != nil:
			fail(w, http.StatusUnprocessableEntity, "config", err)
		default:
			writeJSON(w, http.StatusOK, in)
		}
	})
	mux.HandleFunc("GET /worktrees/{name}", func(w http.ResponseWriter, r *http.Request) {
		in, err := d.Info(r.PathValue("name"))
		if err != nil {
			fail(w, http.StatusNotFound, "name", err)
			return
		}
		writeJSON(w, http.StatusOK, in)
	})
	mux.HandleFunc("DELETE /worktrees/{name}", func(w http.ResponseWriter, r *http.Request) {
		purge := r.URL.Query().Get("purge") != ""
		if err := d.Down(r.PathValue("name"), purge); err != nil {
			fail(w, http.StatusNotFound, "name", err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /worktrees/{name}/reload", func(w http.ResponseWriter, r *http.Request) {
		if err := d.Reload(r.PathValue("name"), r.URL.Query()["component"]); err != nil {
			fail(w, http.StatusNotFound, "name", err)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("GET /events", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		n := 200
		if v, err := strconv.Atoi(q.Get("n")); err == nil {
			n = v
		}
		backlog, live, done := d.hub.subscribe(q.Get("wt"), n)
		defer done()
		w.Header().Set("Content-Type", "application/x-ndjson")
		enc := json.NewEncoder(w)
		for _, e := range backlog {
			enc.Encode(e)
		}
		fl, _ := w.(http.Flusher)
		if fl != nil {
			fl.Flush()
		}
		if f := q.Get("follow"); f == "" || f == "0" || f == "false" {
			return
		}
		for {
			select {
			case <-r.Context().Done():
				return
			case e := <-live:
				if enc.Encode(e) != nil {
					return
				}
				// Send what is queued in one write.
				for more := true; more; {
					select {
					case e := <-live:
						enc.Encode(e)
					default:
						more = false
					}
				}
				if fl != nil {
					fl.Flush()
				}
			}
		}
	})
	mux.HandleFunc("GET /build", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, d.opts.Build)
	})
	mux.HandleFunc("POST /tests/lease", d.serveLease)
	mux.HandleFunc("GET /tests", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, d.tests.snapshot())
	})
	mux.HandleFunc("POST /shutdown", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		go stop()
	})
	return mux
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// watchGone removes the whole stack of a worktree whose folder is gone:
// git worktree remove (or rm -rf) leaves no hook to tell flashpoint, so the
// daemon looks. A root without its flashpoint.toml on two checks in a row
// is gone; one miss could be a moment inside a git operation.
func (d *Daemon) watchGone(ctx context.Context) {
	every := d.opts.CheckEvery
	if every <= 0 {
		every = 15 * time.Second
	}
	missed := map[string]int{}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		d.mu.Lock()
		roots := map[string]string{}
		for name, w := range d.wts {
			roots[name] = w.Root
		}
		d.mu.Unlock()
		for name := range missed {
			if _, ok := roots[name]; !ok {
				delete(missed, name)
			}
		}
		for name, root := range roots {
			if _, err := os.Stat(filepath.Join(root, config.FileName)); err == nil {
				delete(missed, name)
				continue
			}
			if missed[name]++; missed[name] < 2 {
				continue
			}
			delete(missed, name)
			d.logf("%s: %s is gone; removing its stack, containers and volumes", name, root)
			if err := d.down(name, true, "its worktree was removed; flashpoint removed its stack, containers and volumes"); err != nil {
				d.logf("%s: %v", name, err)
			}
		}
	}
}

// lock locks the worktree in git while its stack runs, so `git worktree
// remove` refuses and tells whoever runs it to run flashpoint down first;
// only remove -f -f forces past it. mu is held.
func (d *Daemon) lock(w *worktree) {
	reason := fmt.Sprintf("%s %s's stack is up; run flashpoint down in %s first", gitlock.Marker, w.Name, w.Root)
	dir, ok, err := gitlock.Lock(w.Root, reason)
	switch {
	case errors.Is(err, gitlock.ErrNotLinked):
	case err != nil:
		d.logf("%s: could not lock the worktree: %v", w.Name, err)
	case !ok:
		d.logf("%s: the worktree is already locked by someone else; leaving that lock", w.Name)
	default:
		w.lockDir = dir
	}
}

// unlock removes flashpoint's lock, by git's directory for the worktree,
// which works when the folder is gone too.
func (d *Daemon) unlock(w *worktree) {
	if w.lockDir == "" {
		return
	}
	if err := gitlock.UnlockDir(w.lockDir); err != nil {
		d.logf("%s: could not unlock the worktree: %v", w.Name, err)
	}
}

// releaseTag is a version made by a release, not one built from a commit in
// between ("v0.6.0-rc.3.0.20261229…") or from a changed checkout ("+dirty").
var releaseTag = regexp.MustCompile(`^v?(\d+\.\d+\.\d+(-[a-z]+\.\d+)?)$`)

// Release is the page of the release v was built from, or "".
func (b BuildInfo) Release() string {
	if m := releaseTag.FindStringSubmatch(b.Version); m != nil {
		return "https://github.com/danielloader/flashpoint/releases/tag/v" + m[1]
	}
	return ""
}

// Shown is the version as people write it, with its v.
func (b BuildInfo) Shown() string {
	if b.Version != "" && b.Version[0] >= '0' && b.Version[0] <= '9' {
		return "v" + b.Version
	}
	return b.Version
}

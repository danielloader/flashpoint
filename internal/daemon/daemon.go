// Package daemon runs many worktrees' stacks in one process: it registers
// worktrees, gives "auto" ports from one pool so they never clash, limits
// how many builds run at once, and streams every worktree's events to any
// number of viewers over a unix socket.
package daemon

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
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
	"github.com/danielloader/flashpoint/internal/usage"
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
	// Queues is how many commands of a keyword may run at once on this
	// machine, whatever their projects say.
	Queues map[string]int
	// RouterPort is where the gateway answers on loopback; 0 runs none, and
	// worktrees have only their localhost ports. PostgresPort is the port
	// every worktree's Postgres shares there.
	RouterPort   int
	PostgresPort int
	// FallBack is which of those may be another port when something else
	// has it: one that nobody asked for by number.
	FallBack struct{ Web, Postgres bool }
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
	opts   Options
	hub    *hub
	slots  chan struct{}
	queues *queues
	// gw is the gateway, nil without one; gwErr says why. ready closes once
	// that is known and the worktrees of the last run are back: a client's Up that came
	// between would be replaced by its own older registration.
	gw    atomic.Pointer[gateway]
	gwErr error
	// noUsual is whether Docker has refused the usual ports.
	noUsual bool
	ready   chan struct{}

	// pageToken is in the pages that may suspend and resume worktrees.
	pageToken string

	git   gitstate.Cache
	pulls pull.Cache
	usage *usage.Sampler
	gwMu  sync.Mutex // guards gwErr, and is held while the gateway opens

	upping sync.Mutex // held through each up
	saving sync.Mutex // one write of the registry at a time, the newest last

	mu   sync.Mutex
	wts  map[string]*worktree // by name
	held map[int]string       // port -> worktree name
	// kept are registered worktrees whose stacks are not running: not yet
	// brought back, or not possible to for now. They keep their name, ports,
	// data and git lock until they are up again or taken down.
	kept []keptWorktree
	// closing refuses new stacks once the daemon is stopping them all.
	closing bool
}

type keptWorktree struct {
	UpRequest
	why string // it is not running; empty for a suspended one
	// stopped closes once nothing of its stack runs, for one that is being
	// suspended or taken down; else nil. leaving is the latter: it is here so
	// that nothing takes its name, or comes up in its place, before then.
	stopped chan struct{}
	leaving bool
}

// Suspended is why a worktree's events end when it is suspended.
const Suspended = "suspended; flashpoint up resumes it"

type worktree struct {
	Name string
	Root string
	Env  []string

	plan    *config.Plan
	rec     *capture.Recorder // nil without a gateway
	lockDir string            // git's directory for the worktree, while flashpoint locks it
	reload  chan []string
	revive  chan chan<- error // starts containers that have stopped; answers if asked to
	// registered closes once the worktree is in wts, and its routes served.
	registered chan struct{}
	containers bool // compose made some for it, by this config or an earlier one
	cancel     context.CancelFunc
	done       chan struct{}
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
	// Suspended keeps the worktree registered and its stack stopped, also
	// after a daemon restart, until it is brought up. The registry's alone:
	// an up always runs the stack.
	Suspended bool `json:"suspended,omitempty"`
	// Containers is whether compose ever made any for it, also when its
	// config no longer names a compose file.
	Containers bool `json:"containers,omitempty"`

	// Attach leaves a stack that runs as it is, whatever Env says; and Wait
	// has the answer wait for containers that had stopped. Not kept.
	Attach bool `json:"attach,omitempty"`
	Wait   bool `json:"wait,omitempty"`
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
	// Problem is why a registered worktree's stack does not run.
	Problem string `json:"problem,omitempty"`
	// Notes are what whoever brought it up should know, such as why its
	// addresses are not on port 80.
	Notes []string `json:"notes,omitempty"`
	// Changed names the variables that differed from those its stack ran
	// with, for which an up has restarted it.
	Changed []string `json:"changed,omitempty"`
	// Usage is what each component and container uses, by name, when asked
	// for.
	Usage map[string]Usage `json:"usage,omitempty"`
	// Queues are where it has something running or waiting; with Usage.
	Queues []QueueRun `json:"queues,omitempty"`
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
	d := &Daemon{
		opts:   opts,
		hub:    newHub(),
		slots:  make(chan struct{}, opts.Builds),
		queues: newQueues(opts.Queues),
		ready:  make(chan struct{}),
		wts:    map[string]*worktree{},
		held:   map[int]string{},

		pageToken: rand.Text(),
	}
	d.usage = usage.New(d.targets)
	return d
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
	d.queues.restore(filepath.Join(d.opts.StateDir, "queue.jsonl"))
	// The gateway first: worktrees brought back take their names from it.
	d.gatewayUp(ctx)
	defer func() {
		if gw := d.gw.Load(); gw != nil {
			gw.close()
		}
	}()
	go func() {
		defer close(d.ready)
		d.restore(ctx)
	}()
	go d.watchGone(ctx)
	<-ctx.Done()
	d.logf("stopping")
	shut, cancel := context.WithTimeout(context.Background(), time.Second)
	srv.Shutdown(shut)
	cancel()
	d.mu.Lock()
	d.closing = true
	d.mu.Unlock()
	<-d.ready // one being brought back is now either up, or never will be
	d.upping.Lock()
	d.upping.Unlock() //nolint:staticcheck // likewise; the next find it closing
	d.mu.Lock()
	wts := make([]*worktree, 0, len(d.wts))
	for _, w := range d.wts {
		wts = append(wts, w)
	}
	kept := slices.Clone(d.kept)
	d.mu.Unlock()
	var wg sync.WaitGroup
	for _, k := range kept {
		wg.Go(k.wait)
	}
	for _, w := range wts {
		wg.Go(func() { w.cancel(); <-w.done })
	}
	wg.Wait()
	return nil
}

// registry is the worktrees to bring back after a restart. It holds each
// worktree's environment, so it is private to the user.
func (d *Daemon) registryPath() string { return filepath.Join(d.opts.StateDir, "registry.json") }

func (d *Daemon) restore(ctx context.Context) {
	b, err := os.ReadFile(d.registryPath())
	if err != nil {
		return
	}
	var recs []UpRequest
	if err := json.Unmarshal(b, &recs); err != nil {
		d.logf("registry: %v", err)
		return
	}
	// All of them are kept until each is up, so one that is stopped halfway
	// forgets none.
	d.mu.Lock()
	for i, r := range recs {
		if real, err := filepath.EvalSymlinks(r.Root); err == nil {
			recs[i].Root = real
		}
		if f, err := config.Load(r.Root); err != nil || len(f.Compose) > 0 {
			recs[i].Containers = true
		}
		k := keptWorktree{UpRequest: recs[i]}
		if !r.Suspended {
			k.why = "it is being brought back"
		}
		d.kept = append(d.kept, k)
	}
	d.mu.Unlock()
	for _, r := range recs {
		if ctx.Err() != nil {
			return
		}
		if removed(r.Root) {
			d.logf("%s: %s is gone; removing its containers and volumes", r.Name, r.Root)
			if err := d.down(r.Name, true, ""); err != nil {
				d.logf("%s: %v", r.Name, err)
			}
			continue
		}
		if r.Suspended {
			// The daemon may have been killed while it stopped.
			d.stopContainers(r)
			continue
		}
		if _, err := d.up(r); err != nil {
			d.logf("could not bring back %s: %v", r.Root, err)
			d.mu.Lock()
			d.keep(r, err)
			d.mu.Unlock()
		}
	}
	d.save()
}

// keep registers a worktree without running it; mu is held.
func (d *Daemon) keep(r UpRequest, why error) {
	d.kept = slices.DeleteFunc(d.kept, func(k keptWorktree) bool { return k.Root == r.Root })
	d.kept = append(d.kept, keptWorktree{UpRequest: r, why: why.Error()})
}

// wait returns once nothing of a suspended worktree's stack runs.
func (k keptWorktree) wait() {
	if k.stopped != nil {
		<-k.stopped
	}
}

// missing is the error for a worktree that does not run.
func (d *Daemon) missing(name string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, k := range d.kept {
		if k.Name == name && k.Suspended && !k.leaving {
			return fmt.Errorf("%s is suspended; flashpoint up resumes it", name)
		}
	}
	return fmt.Errorf("no worktree named %s", name)
}

// taken returns the root of the worktree that has name, other than the one
// at root; mu is held.
func (d *Daemon) taken(name, root string) string {
	if w := d.wts[name]; w != nil && w.Root != root {
		return w.Root
	}
	for _, k := range d.kept {
		// Its containers and data carry the name.
		if k.Name == name && k.Root != root {
			return k.Root
		}
	}
	return ""
}

// removed reports that a worktree's directory was deleted: it is missing,
// but the one it was in is not, so this is no unmounted disk.
func removed(root string) bool {
	_, err := os.Stat(root)
	_, parent := os.Stat(filepath.Dir(root))
	return errors.Is(err, os.ErrNotExist) && parent == nil
}

// save writes the registry; call it without mu held.
func (d *Daemon) save() {
	d.saving.Lock()
	defer d.saving.Unlock()
	d.mu.Lock()
	recs := make([]UpRequest, 0, len(d.wts)+len(d.kept))
	roots := map[string]bool{}
	for _, w := range d.wts {
		recs = append(recs, w.record())
		roots[w.Root] = true
	}
	for _, r := range d.kept {
		if !roots[r.Root] {
			recs = append(recs, r.UpRequest)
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

// record is what brings the worktree back as it is.
func (w *worktree) record() UpRequest {
	return UpRequest{Root: w.Root, Name: w.Name, Env: w.Env, Ports: w.plan.PortKeys(), Lock: w.lockDir, Containers: w.containers}
}

// UpError is a failure to bring a worktree up; Code is "config", "name",
// "port", "gateway" or "containers".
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
	d.postgresFreed()
	in, err := d.up(r)
	if gw := d.gw.Load(); gw != nil {
		in.Notes = gw.moved
	}
	return in, err
}

// postgresFreed opens the gateway again if Postgres's port was taken when
// it opened and no longer is.
func (d *Daemon) postgresFreed() {
	d.gwMu.Lock()
	gw := d.gw.Load()
	freed := gw != nil && gw.ports.Postgres == 0 && d.opts.PostgresPort > 0 && runner.PortFree(d.opts.PostgresPort)
	if freed {
		d.gw.Store(nil)
		gw.close()
	}
	d.gwMu.Unlock()
	if freed {
		d.gatewayUp(context.Background())
	}
}

// gatewayUp starts the gateway, unless none is wanted, or starts it again
// if it no longer answers: Docker stops it when it restarts.
func (d *Daemon) gatewayUp(ctx context.Context) {
	d.gwMu.Lock()
	defer d.gwMu.Unlock()
	if d.opts.RouterPort == 0 {
		return
	}
	was := d.gwErr
	gw := d.gw.Load()
	switch {
	case gw == nil:
		if gw, d.gwErr = d.openGateway(ctx); d.gwErr == nil {
			d.gw.Store(gw)
			d.logf("gateway on %s, Postgres on :%d", gw.ports.URL("localhost"), gw.ports.Postgres)
		}
	case gw.answers(ctx):
		d.gwErr = nil
	default:
		if d.gwErr = gw.start(ctx); d.gwErr == nil {
			d.logf("the gateway had stopped; it is up again")
		}
	}
	// Tried again and again, it says so once.
	if d.gwErr != nil && ctx.Err() == nil && (was == nil || was.Error() != d.gwErr.Error()) {
		d.logf("no gateway: %v", d.gwErr)
	}
}

// up is Up once the daemon is ready. One runs at a time: a worktree being
// restarted must not be started twice.
func (d *Daemon) up(r UpRequest) (Info, error) {
	attach, wait := r.Attach, r.Wait
	r.Attach, r.Wait = false, false
	if real, err := filepath.EvalSymlinks(r.Root); err == nil {
		r.Root = real
	}
	// One that is being stopped comes up after that. The others need not
	// wait for it.
	d.upping.Lock()
	for ch := d.stoppingAt(r.Root); ch != nil; ch = d.stoppingAt(r.Root) {
		d.upping.Unlock()
		<-ch
		d.upping.Lock()
	}
	in, runs, changed, err := d.register(r, attach)
	d.upping.Unlock()
	if changed {
		d.save()
	}
	if runs == nil {
		return in, err
	}
	// It ran already; its containers may have stopped since.
	done := make(chan error, 1)
	select {
	case runs.revive <- done:
	case <-runs.done:
		return in, nil
	}
	if wait {
		select {
		case err := <-done:
			if err != nil {
				return in, &UpError{"containers", err}
			}
		case <-runs.done:
		}
	}
	return in, nil
}

// stoppingAt is closed once the stack at root has stopped; nil if none is
// being stopped.
func (d *Daemon) stoppingAt(root string) <-chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, k := range d.kept {
		if k.Root != root || k.stopped == nil {
			continue
		}
		select {
		case <-k.stopped:
		default:
			return k.stopped
		}
	}
	return nil
}

// register does what up does but write the registry, which changed says is
// needed, and see to the containers of runs, a stack that is left as it is.
func (d *Daemon) register(r UpRequest, attach bool) (in Info, runs *worktree, changed bool, err error) {
	// Every address goes through the gateway: a stack without it would
	// come up with nothing able to find anything.
	d.gwMu.Lock()
	err = d.gwErr
	d.gwMu.Unlock()
	if err != nil {
		var pe *runner.PortError
		if errors.As(err, &pe) {
			return Info{}, nil, changed, &UpError{"port", err}
		}
		return Info{}, nil, changed, &UpError{"gateway", fmt.Errorf("the gateway that gives every worktree its addresses did not start: %w\n  (flashpoint daemon --port 0 runs without one, on localhost ports only)", err)}
	}
	// Only what passes to a stack is kept, so the registry holds no
	// secret from an agent's shell (older clients sent everything).
	r.Env = config.Passthrough(r.Env)
	r.Suspended = false
	root, err := config.FindRoot(r.Root)
	if err != nil {
		return Info{}, nil, changed, &UpError{"config", err}
	}
	if root != filepath.Clean(r.Root) {
		return Info{}, nil, changed, &UpError{"config", fmt.Errorf("%s has no %s of its own", r.Root, config.FileName)}
	}
	if r.Name != "" && nameFor(r.Name) != r.Name {
		return Info{}, nil, changed, &UpError{"name", fmt.Errorf("name %q must be lower-case letters, digits and dashes", r.Name)}
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closing {
		return Info{}, nil, changed, &UpError{"gateway", errors.New("the daemon is stopping")}
	}
	if r.Name != "" {
		if by := d.taken(r.Name, root); by != "" {
			return Info{}, nil, changed, &UpError{"name", fmt.Errorf("the name %s is taken by %s; pass another with --name", r.Name, by)}
		}
	}
	var registered bool
	var differs []string
	for _, w := range d.wts {
		if w.Root != root {
			continue
		}
		differs = config.EnvDiff(w.Env, r.Env)
		if (attach || len(differs) == 0) && (r.Name == "" || r.Name == w.Name) {
			return d.describe(w), w, changed, nil
		}
		if r.Name != "" && r.Name != w.Name {
			return Info{}, nil, changed, renamed(w.Name)
		}
		// Another environment: restart it, on the same ports. Not for a
		// config that cannot replace what runs, though.
		if err := check(root); err != nil {
			return Info{}, nil, changed, &UpError{"config", err}
		}
		old := w.record()
		if r.Ports == nil {
			r.Ports = old.Ports
		}
		if r.Name == "" {
			r.Name = old.Name
		}
		r.Lock, registered, changed = old.Lock, true, true
		delete(d.wts, w.Name)
		d.keep(old, errors.New("it is being restarted"))
		d.mu.Unlock()
		d.stop(w, "")
		d.mu.Lock()
		if d.closing {
			return Info{}, nil, changed, &UpError{"gateway", errors.New("the daemon is stopping")}
		}
		break
	}
	// One that is registered but not running comes back as it was.
	for _, k := range d.kept {
		if k.Root == root {
			if r.Name != "" && r.Name != k.Name {
				return Info{}, nil, changed, renamed(k.Name)
			}
			registered, r.Name = true, k.Name
			if r.Ports == nil {
				r.Ports = k.Ports
			}
			r.Lock, r.Containers = k.Lock, k.Containers
		}
	}
	if r.Name == "" {
		base := nameFor(root)
		r.Name = base
		for i := 2; d.taken(r.Name, root) != ""; i++ {
			r.Name = base + "-" + strconv.Itoa(i)
		}
	}
	// Compose is asked what its files say, which can take a while: nothing
	// else waits for that. As upping is held, no other worktree comes or goes.
	d.mu.Unlock()
	w, err := d.start(r.Name, root, r.Env, r.Ports)
	d.mu.Lock()
	if err != nil {
		d.releasePorts(r.Name)
		if registered {
			r.Root = root
			d.keep(r, err)
			changed = true
		}
		return Info{}, nil, changed, err
	}
	w.containers = r.Containers || w.plan.Compose != nil
	d.wts[r.Name] = w
	close(w.registered)
	d.kept = slices.DeleteFunc(d.kept, func(k keptWorktree) bool { return k.Root == root })
	d.lock(w)
	d.logf("up %s (%s)", r.Name, root)
	in, changed = d.describe(w), true
	in.Changed = differs
	return in, nil, changed, nil
}

// renamed refuses another name for a registered worktree, whose containers
// and volumes carry the one it has and would be left behind.
func renamed(name string) error {
	return &UpError{"name", fmt.Errorf("this worktree is registered as %s, and so are its containers and data; run flashpoint down first (with --purge to remove them)", name)}
}

// check reports what is wrong with the config at root, starting nothing.
func check(root string) error {
	f, err := config.Load(root)
	if err != nil {
		return err
	}
	_, err = config.Resolve(root, f, func(string) (int, error) { return 1, nil })
	return err
}

// start resolves the worktree's config and runs it; mu is held.
func (d *Daemon) start(name, root string, env []string, prefer map[string]int) (*worktree, error) {
	f, err := config.Load(root)
	if err != nil {
		return nil, &UpError{"config", err}
	}
	allocate := func(key string) (int, error) {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.allocate(name, key, prefer)
	}
	plan, err := config.Resolve(root, f, allocate)
	if err != nil {
		return nil, &UpError{"config", err}
	}
	opts := runner.Options{Name: name, Env: env, Gateway: d.gateway()}
	if err := runner.Prepare(context.Background(), plan, opts, allocate); err != nil {
		return nil, &UpError{"config", err}
	}

	ctx, cancel := context.WithCancel(context.Background())
	w := &worktree{Name: name, Root: root, Env: env, plan: plan, reload: make(chan []string, 4), revive: make(chan chan<- error, 4), registered: make(chan struct{}), cancel: cancel, done: make(chan struct{})}
	started := make(chan struct{})
	errc := make(chan error, 1)
	opts.Reload, opts.Revive, opts.BuildGate = w.reload, w.revive, d.gate
	opts.OnStart = func() { close(started) }
	if d.gw.Load() != nil {
		names, usual := recordable(plan)
		w.rec = capture.New(capture.Options{
			Names: names, Default: usual,
			File:        filepath.Join(root, runner.StateDirName, "logs", "http.jsonl"),
			FileMaxSize: 10 << 20,
			Warn:        func(err error) { d.logf("%s: %v; carrying on without it", name, err) },
		})
		opts.Recorder = w.rec
		opts.Captured = func(bool) {
			if err := d.settle(ctx); err != nil {
				d.logf("%s: %v", name, err)
			}
		}
		opts.Attach = func(ctx context.Context) error {
			select {
			case <-w.registered:
			case <-ctx.Done():
				return ctx.Err()
			}
			return d.settle(ctx)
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

// settle waits until the gateway acts on the routes as they are now.
func (d *Daemon) settle(ctx context.Context) error {
	if gw := d.gw.Load(); gw != nil {
		return gw.settle(ctx)
	}
	return errors.New("the gateway is not running")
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
	for _, k := range d.kept {
		if k.Name != name {
			for _, p := range k.Ports {
				reserved[p] = true
			}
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
	if reason == Suspended {
		d.hub.systemLine(w.Name, "suspended")
		d.hub.pause(w.Name, reason)
		return
	}
	d.hub.remove(w.Name, reason)
}

// Down stops the named worktree's stack and unregisters it. With purge, its
// compose containers and volumes go too.
func (d *Daemon) Down(name string, purge bool) error {
	<-d.ready // or it would be brought back
	return d.down(name, purge, "")
}

func (d *Daemon) down(name string, purge bool, reason string) error {
	gone := fmt.Errorf("no worktree named %s", name)
	w, was, k, ok := d.leave(name, func(k *keptWorktree) { k.leaving = true })
	if !ok {
		return gone
	}
	if was.leaving {
		was.wait()
		return gone
	}
	if w != nil {
		d.stop(w, reason)
	} else {
		was.wait()
		if !purge {
			d.stopContainers(k.UpRequest)
		}
		d.hub.remove(name, reason)
	}
	d.unlock(name, k.Lock)
	d.logf("down %s", name)
	var err error
	if purge {
		switch err = runner.PurgeProject(name, k.Env, logSink{d}); {
		case err == nil:
			d.logf("purged %s", name)
		case errors.Is(err, exec.ErrNotFound), !k.Containers:
			// Without docker, or a compose file, there were none to remove.
			d.logf("%s: %v", name, err)
			err = nil
		}
	}
	d.mu.Lock()
	d.kept = slices.DeleteFunc(d.kept, func(o keptWorktree) bool { return o.stopped == k.stopped })
	if err != nil {
		// Its data is still there; down --purge can be tried again.
		rec := k.UpRequest
		rec.Lock, rec.Suspended = "", false
		d.keep(rec, fmt.Errorf("its containers and volumes could not be removed: %w", err))
	}
	d.mu.Unlock()
	close(k.stopped)
	d.save()
	return err
}

// leave takes the named worktree out of those that run, or that do not, and
// keeps it as set says until the caller, having stopped it, closes
// k.stopped. was is what it was kept as before, if it did not run. Nothing
// changes for one that is being taken down already.
func (d *Daemon) leave(name string, set func(*keptWorktree)) (w *worktree, was, k keptWorktree, ok bool) {
	d.upping.Lock() // not while it is coming up
	defer d.upping.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	k.stopped = make(chan struct{})
	if w = d.wts[name]; w != nil {
		k.UpRequest = w.record()
		set(&k)
		delete(d.wts, name)
		d.kept = append(d.kept, k)
		return w, was, k, true
	}
	i := slices.IndexFunc(d.kept, func(k keptWorktree) bool { return k.Name == name })
	if i < 0 {
		return nil, was, k, false
	}
	if was = d.kept[i]; !was.leaving {
		k.UpRequest = was.UpRequest
		set(&k)
		d.kept[i] = k
	}
	return nil, was, k, true
}

// stopContainers stops what compose may still run for a worktree whose
// stack this daemon does not: one that was killed leaves its containers.
func (d *Daemon) stopContainers(r UpRequest) {
	if !r.Containers {
		return
	}
	if err := runner.StopProject(r.Name, r.Env, logSink{d}); err != nil {
		d.logf("%s: %v", r.Name, err)
	}
}

// logSink writes a runner's lines to the daemon's log.
type logSink struct{ d *Daemon }

func (s logSink) Line(l event.Line)   { s.d.logf("%s", l.Text) }
func (s logSink) Status(event.Status) {}

// Suspend stops the named worktree's stack but keeps it registered: its
// name, ports, data and git lock stay, and Up or Resume starts it again as
// it was. It returns once the stack has stopped.
func (d *Daemon) Suspend(name string) error {
	<-d.ready
	w, was, k, ok := d.leave(name, func(k *keptWorktree) { k.Suspended = true })
	if !ok || was.leaving {
		return fmt.Errorf("no worktree named %s", name)
	}
	d.save()
	if w != nil {
		d.stop(w, Suspended)
	} else if was.wait(); !was.Suspended {
		// One that could not be started is not tried again either.
		d.stopContainers(k.UpRequest)
	}
	close(k.stopped)
	d.logf("suspended %s", name)
	return nil
}

// Resume starts a suspended worktree's stack, with the environment it had.
func (d *Daemon) Resume(name string) (Info, error) {
	d.mu.Lock()
	i := slices.IndexFunc(d.kept, func(k keptWorktree) bool { return k.Name == name })
	if i < 0 || d.kept[i].leaving {
		d.mu.Unlock()
		return d.Info(name) // it runs, or there is none
	}
	r := d.kept[i].UpRequest
	d.mu.Unlock()
	return d.Up(r)
}

// Info describes the named worktree.
func (d *Daemon) Info(name string) (Info, error) {
	d.mu.Lock()
	w := d.wts[name]
	d.mu.Unlock()
	if w == nil {
		return Info{}, d.missing(name)
	}
	return d.describe(w), nil
}

func (d *Daemon) describe(w *worktree) Info {
	d.hub.mu.Lock()
	st := d.hub.status[w.Name]
	d.hub.mu.Unlock()
	in := Info{Name: w.Name, Root: w.Root, Status: runner.StatusOf(st)}
	if g := d.gateway(); g.On() {
		in.URL = g.URL(w.Name + ".localhost")
	}
	return in
}

// List describes every registered worktree, by name.
func (d *Daemon) List() []Info {
	d.mu.Lock()
	out := make([]Info, 0, len(d.wts)+len(d.kept))
	for _, w := range d.wts {
		out = append(out, d.describe(w))
	}
	for _, k := range d.kept {
		in := Info{Name: k.Name, Root: k.Root, Status: runner.StatusDoc{State: "not running"}, Problem: k.why}
		switch {
		case k.leaving:
			in.Status.State, in.Problem = "stopping", ""
		case k.Suspended:
			in.Status.State = "suspended"
		}
		out = append(out, in)
	}
	d.mu.Unlock()
	slices.SortFunc(out, func(a, b Info) int { return strings.Compare(a.Name, b.Name) })
	roots := make([]string, len(out))
	for i, in := range out {
		roots[i] = in.Root
	}
	for i, g := range d.git.Read(roots) {
		out[i].Git, out[i].Pull = g, d.pulls.Read(roots[i], g)
		if out[i].Pull.Merged() && (g.Unpushed > 0 || !g.Counted) {
			// Merged, often as one new commit, and its branch deleted: no
			// remote has these commits, but the work is in.
			in := *g
			in.Unpushed, in.Counted = 0, true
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
		return d.missing(name)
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
	upped := func(w http.ResponseWriter, in Info, err error) {
		var ue *UpError
		switch {
		case errors.As(err, &ue) && (ue.Code == "port" || ue.Code == "name"):
			fail(w, http.StatusConflict, ue.Code, err)
		case errors.As(err, &ue) && (ue.Code == "gateway" || ue.Code == "containers"):
			fail(w, http.StatusServiceUnavailable, ue.Code, err)
		case errors.As(err, &ue):
			fail(w, http.StatusUnprocessableEntity, "config", err)
		case err != nil:
			fail(w, http.StatusNotFound, "name", err)
		default:
			writeJSON(w, http.StatusOK, in)
		}
	}
	mux.HandleFunc("GET /worktrees", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("usage") != "" {
			writeJSON(w, http.StatusOK, d.ListUsage())
			return
		}
		writeJSON(w, http.StatusOK, d.List())
	})
	mux.HandleFunc("POST /worktrees", func(w http.ResponseWriter, r *http.Request) {
		var req UpRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			fail(w, http.StatusBadRequest, "request", err)
			return
		}
		in, err := d.Up(req)
		upped(w, in, err)
	})
	mux.HandleFunc("POST /worktrees/{name}/suspend", func(w http.ResponseWriter, r *http.Request) {
		if err := d.Suspend(r.PathValue("name")); err != nil {
			fail(w, http.StatusNotFound, "name", err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /worktrees/{name}/resume", func(w http.ResponseWriter, r *http.Request) {
		in, err := d.Resume(r.PathValue("name"))
		upped(w, in, err)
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
		backlog, live, done := d.hub.subscribe(q.Get("wt"), event.Source(q.Get("source")), n)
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
	mux.HandleFunc("POST /queues/lease", d.serveLease)
	mux.HandleFunc("GET /queues", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, d.queues.list())
	})
	mux.HandleFunc("POST /queues/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseUint(r.PathValue("id"), 10, 64)
		if err := d.CancelRun(id); err != nil {
			fail(w, http.StatusNotFound, "not_found", err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /queues/ended", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseUint(r.URL.Query().Get("id"), 10, 64)
		exit, err := strconv.Atoi(r.URL.Query().Get("exit"))
		if err != nil {
			fail(w, http.StatusBadRequest, "request", err)
			return
		}
		d.queues.ended(id, exit)
		w.WriteHeader(http.StatusNoContent)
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

// watchGone removes the whole stack of a worktree whose directory was
// deleted: git worktree remove (or rm -rf) leaves no hook to tell
// flashpoint, so the daemon looks, twice in a row, as one miss could be a
// moment inside a git operation. A directory that is there but has no
// flashpoint.toml, as on an older commit, is a worktree still in use. It
// also starts a gateway that has stopped.
func (d *Daemon) watchGone(ctx context.Context) {
	every := d.opts.CheckEvery
	if every <= 0 {
		every = 15 * time.Second
	}
	missed := map[string]int{}
	t := time.NewTicker(every)
	defer t.Stop()
	<-d.ready
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if d.gw.Load() != nil {
			d.gatewayUp(ctx)
		}
		d.mu.Lock()
		roots := map[string]string{}
		for name, w := range d.wts {
			roots[name] = w.Root
		}
		for _, k := range d.kept {
			if !k.leaving {
				roots[k.Name] = k.Root
			}
		}
		d.mu.Unlock()
		for name := range missed {
			if _, ok := roots[name]; !ok {
				delete(missed, name)
			}
		}
		for name, root := range roots {
			if !removed(root) {
				delete(missed, name)
				continue
			}
			// Again now and then, if Docker was not there to remove them.
			if missed[name]++; missed[name] != 2 && missed[name]%20 != 0 {
				continue
			}
			d.logf("%s: %s is gone; removing its stack, containers and volumes", name, root)
			if err := d.down(name, true, "its worktree was removed; flashpoint removed its stack, containers and volumes"); err != nil {
				d.logf("%s: %v", name, err)
			}
		}
	}
}

// lock locks the worktree in git while it is registered, so `git worktree
// remove` refuses and tells whoever runs it to run flashpoint down first;
// only remove -f -f forces past it. mu is held.
func (d *Daemon) lock(w *worktree) {
	reason := fmt.Sprintf("%s %s has a stack; run flashpoint down in %s first", gitlock.Marker, w.Name, w.Root)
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
func (d *Daemon) unlock(name, lockDir string) {
	if lockDir == "" {
		return
	}
	if err := gitlock.UnlockDir(lockDir); err != nil {
		d.logf("%s: could not unlock the worktree: %v", name, err)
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

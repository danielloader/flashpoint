package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/danielloader/flashpoint/internal/capture"
	"github.com/danielloader/flashpoint/internal/config"
	"github.com/danielloader/flashpoint/internal/event"
	"github.com/danielloader/flashpoint/internal/proc"
)

// trigger is one reason to build: saved files, or a request.
type trigger struct {
	files   []string
	saved   time.Time // no later than this, for files
	reasons []string  // "signal", "cli", "key"
	force   bool      // restart even if the binary did not change
	waiters []chan<- Result
}

// Result is how a build cycle ended, for `flashpoint reload --wait`.
type Result struct {
	OK      bool     `json:"ok"`
	State   string   `json:"state"` // queued, ready, no_change, build_failed, not_ready, stopping
	BuildMs int64    `json:"buildMs,omitempty"`
	Detail  string   `json:"detail,omitempty"`
	Errors  []string `json:"errors,omitempty"` // compiler output, or the server's last lines
	took    time.Duration
}

func marker(n int, r Result) string {
	switch r.State {
	case "ready":
		return fmt.Sprintf("--- build #%d ok in %s", n, event.Seconds(r.took))
	case "no_change":
		return fmt.Sprintf("--- build #%d ok in %s, no change", n, event.Seconds(r.took))
	case "build_failed":
		return fmt.Sprintf("--- build #%d failed in %s", n, event.Seconds(r.took))
	}
	return fmt.Sprintf("--- build #%d %s: %s", n, strings.ReplaceAll(r.State, "_", " "), r.Detail)
}

// queue holds at most one pending trigger; pushes while a build runs merge
// into it, so a burst during a build is one more build, not many.
type queue struct {
	mu sync.Mutex
	t  *trigger
	c  chan struct{}
}

func newQueue() *queue { return &queue{c: make(chan struct{}, 1)} }

func (q *queue) push(t trigger) {
	q.mu.Lock()
	if q.t == nil {
		q.t = &trigger{}
	}
	q.t.files = append(q.t.files, t.files...)
	if t.saved.After(q.t.saved) {
		q.t.saved = t.saved
	}
	q.t.reasons = append(q.t.reasons, t.reasons...)
	q.t.waiters = append(q.t.waiters, t.waiters...)
	q.t.force = q.t.force || t.force
	q.mu.Unlock()
	select {
	case q.c <- struct{}{}:
	default:
	}
}

// peek is what take would return, left where it is.
func (q *queue) peek() (trigger, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.t == nil {
		return trigger{}, false
	}
	return *q.t, true
}

func (q *queue) take() (trigger, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.t == nil {
		return trigger{}, false
	}
	t := *q.t
	q.t = nil
	return t, true
}

// component builds and runs one of the project's components. All of its
// methods run on the loop goroutine except where noted.
type component struct {
	plan config.ComponentPlan
	log  *logger
	src  event.Source
	// readEnv reads the environment afresh, env files included.
	readEnv  func() ([]string, error)
	env      []string
	envFiles []string // relative to the root, as the watcher names them
	bin      string   // what the build wrote to $OUT, if it did
	started  bool
	read     time.Time // when the last build began to read the sources

	p       *proc.Proc
	gate    func(context.Context, func()) (func(), bool)
	svc     *services
	sum     [sha256.Size]byte // of what runs, when that is a file
	wrote   bool              // a build has written the program Run starts
	made    [sha256.Size]byte // of what the last build made, to become sum once it runs
	serving atomic.Bool       // it runs, and listens if it should
	failed  bool              // the last build failed
	built   bool              // a build has succeeded, so a restart alone can run it
	off     *offline
	rec     *capture.Recorder // the HTTP capture, or nil
	ipv4    bool              // the gateway reaches it on 127.0.0.1 only
	exited  chan *proc.Proc
	ends    sync.WaitGroup // until each that ran has been counted
	tail    *tail
	dials   *dialCounter
	builds  int
	queue   *queue
	begun   time.Time // when what runs was started
	retries int       // since the last trigger
}

// set changes the component's part of the status.
func (a *component) set(f func(*event.Component)) {
	a.log.update(func(s *event.Status) {
		for i := range s.Components {
			if c := &s.Components[i]; c.Name == a.plan.Name {
				was := c.State
				f(c)
				if c.State != was {
					c.Since = time.Now()
				}
			}
		}
	})
}

func (a *component) loop(ctx context.Context, q *queue, rescan func()) {
	a.queue = q
	for {
		select {
		case <-ctx.Done():
			if t, ok := q.take(); ok {
				reply(t.waiters, Result{State: "stopping", Detail: "flashpoint is stopping"})
			}
			a.off.stop()
			a.stopChild()
			return
		case <-q.c:
			t, ok := q.take()
			if !ok || a.covers(t) {
				continue
			}
			a.builds++
			if a.plan.Rebuilt() {
				a.svc.built.Store(time.Now().UnixNano())
			}
			why := "start"
			switch {
			case len(t.reasons) > 0:
				why = strings.Join(uniq(t.reasons), ", ")
			case len(t.files) > 0:
				why = summarise(t.files)
			}
			a.log.line(a.src, event.Marker, fmt.Sprintf("--- build #%d started (%s)", a.builds, why))
			res := a.cycle(ctx, t)
			if ctx.Err() != nil {
				res = Result{State: "stopping", Detail: "flashpoint is stopping"}
			}
			a.log.line(a.src, event.Marker, marker(a.builds, res))
			reply(t.waiters, res)
			if ctx.Err() == nil {
				rescan()
			}
		case p := <-a.exited:
			if p != a.p || p.Stopping() {
				continue
			}
			a.serving.Store(false)
			if a.pending() {
				continue // it is about to be started again anyway
			}
			// One that listens, or has no port, before it connects to what it
			// needs was ready for a moment.
			if time.Since(a.begun) < earlyExit && a.retry(ctx) {
				a.restart(ctx, time.Now(), 0)
				continue
			}
			if ctx.Err() != nil || a.pending() {
				continue
			}
			code := p.ExitCode()
			hint := "waiting for a change"
			if !a.plan.Rebuilt() {
				hint = "flashpoint reload " + a.plan.Name + " starts it again"
			}
			what := fmt.Sprintf("exited with code %d", code)
			if a.retries > 0 {
				what += fmt.Sprintf(", after %d retries", a.retries)
			}
			a.log.errorf(a.src, "%s; %s", what, hint)
			a.set(func(c *event.Component) { c.State, c.Serving, c.Detail = event.Crashed, false, what })
			a.goOffline(fmt.Sprintf("%s exited with code %d.\n\nIts last output:\n\n%s", a.plan.Name, code, a.tail.String()))
		}
	}
}

// covers reports whether the last build already read the files of t. A
// reload right after a save builds at once, and the watcher then reports
// the save: building it again would only push the first build's log lines
// out of --since-build.
func (a *component) covers(t trigger) bool {
	return len(t.files) > 0 && len(t.reasons) == 0 && !t.force && t.saved.Before(a.read)
}

// pending reports whether something waits that will start it again, which a
// save that the last build covers does not.
func (a *component) pending() bool {
	t, ok := a.queue.peek()
	return ok && !a.covers(t)
}

func (a *component) cycle(ctx context.Context, t trigger) Result {
	began := time.Now()
	a.retries = 0
	changed := a.reloadEnv()
	envOnly := len(t.files) > 0 && len(t.reasons) == 0 && !t.force && a.built && !a.failed
	for _, f := range t.files {
		envOnly = envOnly && slices.Contains(a.envFiles, f)
	}
	if envOnly {
		// The binary is current; only a restart picks up the new values.
		if len(changed) == 0 && a.p.Running() {
			msg := fmt.Sprintf("%s changed; no variable changed", summarise(t.files))
			a.log.infof(a.src, "%s", msg)
			return Result{OK: true, State: "no_change", Detail: msg}
		}
		a.log.infof(a.src, "%s changed (%s); restarting", summarise(t.files), strings.Join(changed, ", "))
		return a.restart(ctx, time.Now(), 0)
	}
	if len(changed) > 0 {
		a.log.infof(a.src, "environment changed (%s)", strings.Join(changed, ", "))
		t.force = true
	}
	a.read = began
	if a.plan.Build == "" {
		// Nothing to build: every change is a restart.
		switch {
		case len(t.files) > 0:
			a.log.infof(a.src, "%s changed; restarting", summarise(t.files))
		case len(t.reasons) > 0:
			a.log.infof(a.src, "reload requested (%s); restarting", strings.Join(uniq(t.reasons), ", "))
		}
		a.built = true
		return a.restart(ctx, time.Now(), 0)
	}

	switch {
	case len(t.files) > 0 && len(t.reasons) > 0:
		a.log.infof(a.src, "%s changed, and reload requested (%s); building", summarise(t.files), strings.Join(uniq(t.reasons), ", "))
	case len(t.files) > 0:
		a.log.infof(a.src, "%s changed; building", summarise(t.files))
	case len(t.reasons) > 0:
		a.log.infof(a.src, "reload requested (%s); building", strings.Join(uniq(t.reasons), ", "))
	case a.started:
		a.log.infof(a.src, "building")
	}
	release := func() {}
	if a.gate != nil {
		r, ok := a.gate(ctx, func() {
			a.log.infof(a.src, "waiting for a build slot")
			a.set(func(s *event.Component) { s.State = event.Queued })
		})
		if !ok {
			return Result{}
		}
		release = r
	}
	a.set(func(s *event.Component) { s.State = event.Building })

	t0 := time.Now()
	was := stamp(a.artifact())
	out, err := a.build(ctx)
	// The slot is for the build alone, not the restart that follows.
	release()
	if ctx.Err() != nil {
		return Result{}
	}
	tb := time.Since(t0)
	if err != nil {
		summary := a.buildFailed(out, tb)
		return Result{State: "build_failed", BuildMs: tb.Milliseconds(), Detail: summary, Errors: lines(string(out)), took: tb}
	}
	// What the build wrote can be compared with what runs, when it is a
	// file flashpoint can name: the program Run starts, once a build has
	// been seen to write it (not a launcher, which no build changes), or
	// $OUT. Anything else always restarts.
	next := a.artifact()
	if stamp(next) != was {
		a.wrote = true
	}
	if !a.wrote {
		next = ""
	}
	if st, err := os.Stat(a.next()); err == nil && st.Mode().IsRegular() {
		next = a.next()
	}
	var sum [sha256.Size]byte
	if next != "" {
		if sum, err = hashFile(next); err != nil {
			a.log.errorf(a.src, "%v", err)
			return Result{State: "not_ready", Detail: err.Error()}
		}
		// Only if what runs is this very build and is well: one that never
		// listened, or whose containers are down, gets another try.
		if sum == a.sum && a.serving.Load() && a.svc.running() && !t.force {
			os.Remove(a.next())
			msg := fmt.Sprintf("no change (%s)", event.Seconds(tb))
			a.log.infof(a.src, "%s", msg)
			a.set(func(s *event.Component) {
				s.State, s.Detail, s.LastBuild, s.LastReady, s.LastReload = event.Ready, "", tb, 0, 0
			})
			return Result{OK: true, State: "no_change", BuildMs: tb.Milliseconds(), Detail: msg, took: tb}
		}
	}
	if next == a.next() {
		if err := os.Rename(next, a.bin); err != nil {
			a.log.errorf(a.src, "%v", err)
			return Result{State: "not_ready", Detail: err.Error()}
		}
	}
	a.made, a.built, a.failed = sum, true, false
	return a.restart(ctx, t0, tb)
}

// artifact is the program Run starts, when its first word is a path to a
// file, such as bin/server; else "".
func (a *component) artifact() string {
	word, _, _ := strings.Cut(a.plan.Run, " ")
	if !strings.Contains(word, "/") || strings.ContainsAny(word, "$\"'`") {
		return ""
	}
	if !filepath.IsAbs(word) {
		word = filepath.Join(a.plan.Dir, word)
	}
	if st, err := os.Stat(word); err != nil || !st.Mode().IsRegular() {
		return ""
	}
	return word
}

// restart stops the running server and starts the current binary. t0 is
// when the cycle began and tb how long its build took, zero for none.
func (a *component) restart(ctx context.Context, t0 time.Time, tb time.Duration) Result {
	if a.plan.Run == "" {
		// Nothing to run: built is all it can be.
		a.log.infof(a.src, "built in %s", event.Seconds(tb))
		a.set(func(s *event.Component) {
			s.State, s.Detail, s.Serving, s.LastBuild, s.LastReady, s.LastReload = event.Ready, "", true, tb, time.Since(t0), 0
		})
		return Result{OK: true, State: "ready", BuildMs: tb.Milliseconds(), Detail: "built in " + event.Seconds(tb), took: time.Since(t0)}
	}
	a.set(func(s *event.Component) { s.State = event.Starting })
	if err := a.svc.Up(ctx, t0); err != nil {
		if ctx.Err() != nil {
			return Result{}
		}
		detail := "the containers did not start: " + err.Error()
		a.set(func(s *event.Component) { s.State, s.Serving, s.Detail = event.Offline, a.p.Running(), detail })
		if !a.p.Running() {
			a.goOffline("flashpoint could not start the compose services, so nothing runs:\n\n" + err.Error() + "\n\nSee the flashpoint log, then reload to try again.")
		}
		return Result{State: "not_ready", BuildMs: tb.Milliseconds(), Detail: detail}
	}
	t1 := time.Now()
	// The gateway retries new requests until the next server answers; those
	// already sent finish as the old one drains.
	a.stopChild()
	a.off.stop()
	a.off = nil
	if a.plan.Port > 0 {
		a.waitPortFree()
	}
	a.rec.SetBuild(a.plan.Name, a.builds)
	for {
		if err := a.startChild(); err != nil {
			a.log.errorf(a.src, "start: %v", err)
			a.set(func(s *event.Component) { s.State, s.Serving, s.Detail = event.Offline, false, err.Error() })
			a.goOffline("flashpoint could not start it: " + err.Error())
			return Result{State: "not_ready", Detail: err.Error()}
		}
		if a.waitReady(ctx) {
			break
		}
		if !a.p.Running() && a.retry(ctx) {
			continue
		}
		detail := a.notListening()
		if !a.p.Running() {
			detail = fmt.Sprintf("exited with code %d", a.p.ExitCode())
		}
		return Result{State: "not_ready", BuildMs: tb.Milliseconds(), Detail: detail, Errors: lines(a.tail.String())}
	}
	total, reload := time.Since(t0), time.Since(t1)
	msg := fmt.Sprintf("ready in %s (build %s, restart %s)", event.Seconds(total), event.Seconds(tb), event.Seconds(reload))
	if tb == 0 {
		msg = fmt.Sprintf("ready in %s (restart only)", event.Seconds(total))
	}
	a.log.infof(a.src, "%s", msg)
	if a.ipv4 && a.plan.Port > 0 && !onIPv4(ctx, a.dials, a.plan.Port) {
		a.log.errorf(a.src, "%s", ipv6Only(a.plan.Port))
	}
	a.set(func(s *event.Component) {
		s.State, s.Detail, s.Serving, s.LastBuild, s.LastReady, s.LastReload = event.Ready, "", true, tb, total, reload
	})
	a.started = true
	a.serving.Store(true)
	return Result{OK: true, State: "ready", BuildMs: tb.Milliseconds(), Detail: msg, took: total}
}

// maxRetries is how often a component that exits while its stack starts is
// started again, after 1, 2 and 4 seconds, and earlyExit how soon after its
// start that is.
const (
	maxRetries = 3
	earlyExit  = 10 * time.Second
)

// retry waits a little and reports whether to start what has just exited
// again. It does so only while the stack is settling: what it needs may be
// about to answer, whereas later its own code is to blame, and whoever
// changed it wants to know at once.
func (a *component) retry(ctx context.Context) bool {
	if a.retries >= maxRetries || ctx.Err() != nil || a.retries == 0 && !a.svc.settling() {
		return false
	}
	wait := time.Second << a.retries
	a.retries++
	why := fmt.Sprintf("exited with code %d while the stack was starting", a.p.ExitCode())
	a.log.errorf(a.src, "%s; trying again in %s (%d of %d)", why, wait, a.retries, maxRetries)
	a.set(func(s *event.Component) {
		s.State, s.Serving, s.Detail = event.Starting, false, fmt.Sprintf("%s; retry %d of %d", why, a.retries, maxRetries)
	})
	for deadline := time.Now().Add(wait); time.Now().Before(deadline); {
		if a.pending() {
			return false // a change, or a reload: that starts it
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(50 * time.Millisecond):
		}
	}
	if a.plan.Port > 0 {
		a.waitPortFree()
	}
	return true
}

// reloadEnv reads the environment again and returns the names of the
// variables that changed. If an env file no longer parses, the old
// environment stays.
func (a *component) reloadEnv() []string {
	env, err := a.readEnv()
	if err != nil {
		a.log.errorf(a.src, "%v; keeping the previous environment", err)
		return nil
	}
	changed := envDiff(a.env, env)
	a.env = env
	return changed
}

func lines(s string) []string {
	var out []string
	for _, l := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

func reply(waiters []chan<- Result, r Result) {
	for _, w := range waiters {
		w <- r
	}
}

func uniq(s []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, v := range s {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// next is where a build writes: $OUT for the build command. It becomes bin
// only once the build succeeds, so a failed build leaves the running server's
// file alone.
func (a *component) next() string { return a.bin + ".next" }

func (a *component) build(ctx context.Context) ([]byte, error) {
	os.Remove(a.next())
	var mu sync.Mutex
	var out bytes.Buffer
	// Under the shim, as what it builds runs: a build that is cancelled, or
	// whose flashpoint is killed, takes everything it started with it.
	p, err := proc.Start(proc.Spec{
		Path: "sh", Args: []string{"-c", a.plan.Build}, Dir: a.plan.Dir,
		Env:        append(slices.Clone(a.env), "OUT="+a.next()),
		StopSignal: syscall.SIGTERM, Grace: 2 * time.Second,
		Line: func(l string) {
			mu.Lock()
			defer mu.Unlock()
			out.WriteString(l + "\n")
		},
	})
	if err != nil {
		return nil, err
	}
	a.runs(p)
	select {
	case <-p.Done():
	case <-ctx.Done():
		p.Stop()
		err = ctx.Err()
	}
	a.ended(p)
	if code := p.ExitCode(); err == nil && code != 0 {
		err = fmt.Errorf("exit code %d", code)
	}
	mu.Lock()
	defer mu.Unlock()
	return bytes.Clone(out.Bytes()), err
}

// stamp changes when the file at path is written; "" is no file.
func stamp(path string) string {
	if st, err := os.Stat(path); path != "" && err == nil {
		return fmt.Sprint(st.ModTime().UnixNano(), " ", st.Size())
	}
	return ""
}

// diagnostic is how most compilers begin an error: file.go:12:3: …
var diagnostic = regexp.MustCompile(`^\S+\.\w+:\d+(:\d+)?: `)

func (a *component) buildFailed(out []byte, tb time.Duration) string {
	a.failed = true
	state := "nothing is serving until it builds"
	if a.p.Running() {
		state = "still serving the last good build"
	}
	a.log.errorf(a.src, "build failed in %s; %s", event.Seconds(tb), state)
	var first uint64
	var summary string
	var errs int
	proc.Lines(bytes.NewReader(out), func(l string) {
		n := a.log.line(a.src, event.Diagnostic, l)
		if first == 0 {
			first = n
		}
		if diagnostic.MatchString(l) {
			errs++
			if summary == "" {
				summary = l
			}
		}
	})
	if summary == "" {
		summary = firstLine(out)
	}
	if errs > 1 {
		summary += fmt.Sprintf(" (+%d more)", errs-1)
	}
	running := a.p.Running()
	a.set(func(s *event.Component) {
		s.State, s.Detail, s.ErrorSeq, s.LastBuild, s.LastReady, s.LastReload, s.Serving = event.BuildFailed, summary, first, tb, 0, 0, running
	})
	if !running {
		a.goOffline("the build of " + a.plan.Name + " failed:\n\n" + string(out))
	}
	return summary
}

func firstLine(b []byte) string {
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			return l
		}
	}
	return "the build failed"
}

// portFreeTimeout bounds the wait for the old server's port to be released.
const portFreeTimeout = 2 * time.Second

// waitPortFree waits until the port can be bound again. The old process has
// exited by now, but a child it left behind could still hold the socket;
// after the bound the new server is started anyway and reports the clash.
func (a *component) waitPortFree() {
	addr := a.addr()
	deadline := time.Now().Add(portFreeTimeout)
	for {
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			ln.Close()
			return
		}
		if time.Now().After(deadline) {
			a.log.errorf(a.src, "port %d still in use %s after the old server stopped", a.plan.Port, portFreeTimeout)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// addr is where it listens, on any address.
func (a *component) addr() string {
	return ":" + strconv.Itoa(a.plan.Port)
}

func (a *component) startChild() error {
	spec := proc.Spec{
		Path:       "sh",
		Args:       []string{"-c", a.plan.Run},
		Dir:        a.plan.Dir,
		Env:        append(slices.Clone(a.env), "OUT="+a.bin),
		StopSignal: a.plan.StopSignal,
		Grace:      a.plan.StopTimeout,
		Line: func(s string) {
			a.tail.add(s)
			a.log.line(a.src, event.Output, s)
		},
	}
	a.tail.reset()
	p, err := proc.Start(spec)
	if err != nil {
		return err
	}
	a.p, a.sum, a.begun = p, a.made, time.Now()
	a.runs(p)
	a.ends.Add(1)
	go func() {
		<-p.Done()
		a.ended(p)
		a.ends.Done()
		a.exited <- p
	}()
	return nil
}

// runs and ended keep what the component uses countable: a build is often
// over before anyone has looked.
func (a *component) runs(p *proc.Proc) {
	a.set(func(s *event.Component) { s.Pids = append(slices.Clone(s.Pids), p.Pid()) })
}

func (a *component) ended(p *proc.Proc) {
	cpu, disk := p.Spent()
	a.set(func(s *event.Component) {
		s.Pids = slices.DeleteFunc(slices.Clone(s.Pids), func(pid int) bool { return pid == p.Pid() })
		s.Spent += cpu
		s.SpentDisk += disk
	})
}

func (a *component) stopChild() {
	a.serving.Store(false)
	if a.p.Running() {
		a.p.Stop()
	}
	// Its last word, or that could come once the worktree is gone.
	a.ends.Wait()
}

// notListening is the hint for a component that never accepts on its port.
func (a *component) notListening() string {
	return fmt.Sprintf("not listening on $PORT (%d); if it listens on nothing, set address = false", a.plan.Port)
}

// accepts reports whether the app accepts connections on its port.
func (a *component) accepts(ctx context.Context) bool {
	return dialable(ctx, a.dials, a.plan.Port)
}

// waitReady waits for the new process to accept on its port, or without one
// to have stayed up a moment. After ReadyTimeout it says so, and keeps
// checking every couple of seconds in the background in case it is only
// slow.
func (a *component) waitReady(ctx context.Context) bool {
	p := a.p
	if a.plan.Port == 0 {
		select {
		case <-ctx.Done():
		case <-p.Done():
		case <-time.After(settled):
			return true
		}
		return false
	}
	poll := backoff{d: 20 * time.Millisecond, max: 250 * time.Millisecond}
	deadline := time.Now().Add(a.plan.ReadyTimeout)
	for {
		if !p.Running() || ctx.Err() != nil {
			return false
		}
		if a.accepts(ctx) {
			return true
		}
		if time.Now().After(deadline) {
			hint := a.notListening()
			a.log.errorf(a.src, "%s after %s", hint, a.plan.ReadyTimeout)
			a.set(func(s *event.Component) { s.State, s.Serving, s.Detail = event.Offline, false, hint })
			go a.watchLate(ctx, p)
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-p.Done():
			return false
		case <-time.After(poll.next()):
		}
	}
}

// settled is how long a process without a port must run to count as up.
const settled = 300 * time.Millisecond

// watchLate marks a slow server ready if it does start listening.
func (a *component) watchLate(ctx context.Context, p *proc.Proc) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.Done():
			return
		case <-t.C:
			if a.accepts(ctx) {
				a.serving.Store(true)
				a.log.infof(a.src, "now listening on :%d", a.plan.Port)
				a.set(func(s *event.Component) { s.State, s.Serving, s.Detail = event.Ready, true, "" })
				return
			}
		}
	}
}

// goOffline answers on the port while nothing runs, until the next start,
// which closes it first.
func (a *component) goOffline(text string) {
	a.off.stop()
	a.off = nil
	if a.plan.Port > 0 {
		a.off = serveOffline(net.JoinHostPort("127.0.0.1", strconv.Itoa(a.plan.Port)), "flashpoint: "+text)
	}
}

// summarise names the changed files for a log line.
func summarise(files []string) string {
	switch len(files) {
	case 0:
		return "nothing"
	case 1:
		return files[0]
	case 2:
		return files[0] + " and " + files[1]
	}
	return fmt.Sprintf("%s and %d more", files[0], len(files)-1)
}

func hashFile(name string) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	f, err := os.Open(name)
	if err != nil {
		return sum, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return sum, err
	}
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

// tail keeps the server's last lines for the offline page after a crash.
type tail struct {
	mu    sync.Mutex
	lines []string
}

const tailLines = 30

func (t *tail) add(s string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lines = append(t.lines, s)
	if len(t.lines) > tailLines {
		t.lines = t.lines[len(t.lines)-tailLines:]
	}
}

func (t *tail) reset() {
	t.mu.Lock()
	t.lines = nil
	t.mu.Unlock()
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.Join(t.lines, "\n")
}

package runner

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/danielloader/flashpoint/internal/capture"
	"github.com/danielloader/flashpoint/internal/config"
	"github.com/danielloader/flashpoint/internal/event"
	"github.com/danielloader/flashpoint/internal/proc"
)

// readyTimeout bounds the wait for a new server to answer its health path.
const readyTimeout = 60 * time.Second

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
	// Logs are the log files in use, by stream.
	Logs map[string]string `json:"logs,omitempty"`

	took time.Duration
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

// apiServer builds the Go server and restarts it. All of its methods run on
// the loop goroutine except where noted.
type apiServer struct {
	plan     *config.Plan
	log      *logger
	bin      string
	base     []string       // the stack's environment: shell minimum, env files, FLASHPOINT_*
	shell    []string       // what passes from the shell
	vars     []string       // flashpoint's variables
	onBase   func([]string) // told of a new base after an env file change
	env      []string
	envFiles []string // relative to the root, as the watcher names them
	started  bool
	read     time.Time // when the last build began to read the sources

	p       *proc.Proc
	gate    func(context.Context, func()) (func(), bool)
	svc     *services
	sum     [sha256.Size]byte // of bin, when the build writes a file at $OUT
	built   bool              // a build has succeeded, so a restart alone can run it
	off     *offline
	rec     *capture.Recorder // the HTTP capture, or nil
	gateway bool              // the daemon's gateway must reach the API
	exited  chan *proc.Proc
	tail    *tail
	dials   *dialCounter
	builds  int
	logs    map[string]string
}

func (a *apiServer) loop(ctx context.Context, q *queue, rescan func()) {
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
			if !ok {
				continue
			}
			if a.covers(t) {
				continue
			}
			a.builds++
			a.svc.built.Store(time.Now().UnixNano())
			why := "start"
			switch {
			case len(t.reasons) > 0:
				why = strings.Join(uniq(t.reasons), ", ")
			case len(t.files) > 0:
				why = summarise(t.files)
			}
			a.log.line(event.API, event.Marker, fmt.Sprintf("--- build #%d started (%s)", a.builds, why))
			res := a.cycle(ctx, t)
			if ctx.Err() != nil {
				res = Result{State: "stopping", Detail: "flashpoint is stopping"}
			}
			a.log.line(event.API, event.Marker, marker(a.builds, res))
			res.Logs = a.logs
			reply(t.waiters, res)
			if ctx.Err() == nil {
				rescan()
			}
		case p := <-a.exited:
			if p != a.p || p.Stopping() {
				continue
			}
			code := p.ExitCode()
			a.log.errorf(event.API, "exited with code %d; waiting for a change (r rebuilds)", code)
			a.log.update(func(s *event.Status) {
				s.API, s.Serving, s.APIDetail = event.APICrashed, false, fmt.Sprintf("exited with code %d", code)
			})
			a.goOffline(fmt.Sprintf("the API server exited with code %d.\n\nIts last output:\n\n%s", code, a.tail.String()))
		}
	}
}

// covers reports whether the last build already read the files of t. A
// reload right after a save builds at once, and the watcher then reports
// the save: building it again would only push the first build's log lines
// out of --since-build.
func (a *apiServer) covers(t trigger) bool {
	return len(t.files) > 0 && len(t.reasons) == 0 && !t.force && t.saved.Before(a.read)
}

func (a *apiServer) cycle(ctx context.Context, t trigger) Result {
	began := time.Now()
	changed := a.reloadEnv()
	envOnly := len(t.files) > 0 && len(t.reasons) == 0 && !t.force && a.built
	for _, f := range t.files {
		envOnly = envOnly && slices.Contains(a.envFiles, f)
	}
	if envOnly {
		// The binary is current; only a restart picks up the new values.
		if len(changed) == 0 && a.p.Running() {
			msg := fmt.Sprintf("%s changed; no variable changed", summarise(t.files))
			a.log.infof(event.API, "%s", msg)
			return Result{OK: true, State: "no_change", Detail: msg}
		}
		a.log.infof(event.API, "%s changed (%s); restarting", summarise(t.files), strings.Join(changed, ", "))
		return a.restart(ctx, time.Now(), 0)
	}
	if len(changed) > 0 {
		a.log.infof(event.API, "environment changed (%s)", strings.Join(changed, ", "))
		t.force = true
	}
	a.read = began
	if a.plan.Build == "" {
		// Nothing to build: every change is a restart.
		switch {
		case len(t.files) > 0:
			a.log.infof(event.API, "%s changed; restarting", summarise(t.files))
		case len(t.reasons) > 0:
			a.log.infof(event.API, "reload requested (%s); restarting", strings.Join(uniq(t.reasons), ", "))
		}
		a.built = true
		return a.restart(ctx, time.Now(), 0)
	}

	switch {
	case len(t.files) > 0 && len(t.reasons) > 0:
		a.log.infof(event.API, "%s changed, and reload requested (%s); building", summarise(t.files), strings.Join(uniq(t.reasons), ", "))
	case len(t.files) > 0:
		a.log.infof(event.API, "%s changed; building", summarise(t.files))
	case len(t.reasons) > 0:
		a.log.infof(event.API, "reload requested (%s); building", strings.Join(uniq(t.reasons), ", "))
	case a.started:
		a.log.infof(event.API, "building")
	}
	release := func() {}
	if a.gate != nil {
		r, ok := a.gate(ctx, func() {
			a.log.infof(event.API, "waiting for a build slot")
			a.log.update(func(s *event.Status) { s.API = event.APIQueued })
		})
		if !ok {
			return Result{}
		}
		release = r
	}
	a.log.update(func(s *event.Status) { s.API = event.APIBuilding })

	t0 := time.Now()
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
	// A build that wrote a file at $OUT can be compared with the running
	// one; a build that wrote something else always restarts.
	var sum [sha256.Size]byte
	if st, err := os.Stat(a.next()); err == nil && st.Mode().IsRegular() {
		if sum, err = hashFile(a.next()); err != nil {
			a.log.errorf(event.API, "%v", err)
			return Result{State: "not_ready", Detail: err.Error()}
		}
		if sum == a.sum && a.p.Running() && !t.force {
			os.Remove(a.next())
			msg := fmt.Sprintf("no change (%s)", event.Seconds(tb))
			a.log.infof(event.API, "%s", msg)
			a.log.update(func(s *event.Status) { s.API, s.APIDetail, s.LastBuild, s.LastReady = event.APIReady, "", tb, 0 })
			return Result{OK: true, State: "no_change", BuildMs: tb.Milliseconds(), Detail: msg, took: tb}
		}
		if err := os.Rename(a.next(), a.bin); err != nil {
			a.log.errorf(event.API, "%v", err)
			return Result{State: "not_ready", Detail: err.Error()}
		}
	}
	a.sum, a.built = sum, true
	return a.restart(ctx, t0, tb)
}

// restart stops the running server and starts the current binary. t0 is
// when the cycle began and tb how long its build took, zero for none.
func (a *apiServer) restart(ctx context.Context, t0 time.Time, tb time.Duration) Result {
	if err := a.svc.Up(ctx); err != nil {
		if ctx.Err() != nil {
			return Result{}
		}
		detail := "the containers did not start: " + err.Error()
		a.log.update(func(s *event.Status) { s.API, s.Serving, s.APIDetail = event.APIOffline, a.p.Running(), detail })
		if !a.p.Running() {
			a.goOffline("flashpoint could not start the compose services, so the API is not running:\n\n" + err.Error() + "\n\nSee the flashpoint log, then reload to try again.")
		}
		return Result{State: "not_ready", BuildMs: tb.Milliseconds(), Detail: detail}
	}
	t1 := time.Now()
	// The gateway retries new requests until the next server answers; those
	// already sent finish as the old one drains.
	a.stopChild()
	a.off.stop()
	a.off = nil
	a.waitPortFree()
	a.rec.SetBuild(a.builds)
	if err := a.startChild(); err != nil {
		a.log.errorf(event.API, "start: %v", err)
		a.log.update(func(s *event.Status) { s.API, s.Serving, s.APIDetail = event.APIOffline, false, err.Error() })
		a.goOffline("flashpoint could not start the API server: " + err.Error())
		return Result{State: "not_ready", Detail: err.Error()}
	}
	if !a.waitReady(ctx) {
		detail := a.notListening()
		if !a.p.Running() {
			detail = fmt.Sprintf("the server exited with code %d", a.p.ExitCode())
		}
		return Result{State: "not_ready", BuildMs: tb.Milliseconds(), Detail: detail, Errors: lines(a.tail.String())}
	}
	total := time.Since(t0)
	msg := fmt.Sprintf("ready in %s (build %s, restart %s)", event.Seconds(total), event.Seconds(tb), event.Seconds(time.Since(t1)))
	if tb == 0 {
		msg = fmt.Sprintf("ready in %s (restart only)", event.Seconds(total))
	}
	a.log.infof(event.API, "%s", msg)
	if a.gateway && !onIPv4(ctx, a.dials, a.plan.APIPort) {
		a.log.errorf(event.API, "%s", ipv6Only(a.plan.APIPort))
	}
	a.log.update(func(s *event.Status) {
		s.API, s.APIDetail, s.Serving, s.LastBuild, s.LastReady = event.APIReady, "", true, tb, total
	})
	a.started = true
	return Result{OK: true, State: "ready", BuildMs: tb.Milliseconds(), Detail: msg, took: total}
}

// reloadEnv re-reads the env files and returns the names of the API's
// variables that changed. If one no longer parses, the old environment
// stays.
func (a *apiServer) reloadEnv() []string {
	files, err := envFiles(a.plan)
	if err != nil {
		a.log.errorf(event.API, "%v; keeping the previous environment", err)
		return nil
	}
	base := layer(a.shell, files, a.vars)
	env := apiEnv(a.plan, base)
	changed := envDiff(a.env, env)
	if len(envDiff(a.base, base)) > 0 && a.onBase != nil {
		a.onBase(base)
	}
	a.base, a.env = base, env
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
func (a *apiServer) next() string { return a.bin + ".next" }

func (a *apiServer) build(ctx context.Context) ([]byte, error) {
	os.Remove(a.next())
	cmd := exec.CommandContext(ctx, "sh", "-c", a.plan.Build)
	cmd.Dir = a.plan.Root
	cmd.Env = append(slices.Clone(a.base), "OUT="+a.next())
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	return buf.Bytes(), err
}

var goErr = regexp.MustCompile(`^\S+\.go:\d+(:\d+)?: `)

func (a *apiServer) buildFailed(out []byte, tb time.Duration) string {
	state := "nothing is serving until it builds"
	if a.p.Running() {
		state = "still serving the last good build"
	}
	a.log.errorf(event.API, "build failed in %s; %s", event.Seconds(tb), state)
	var first uint64
	var summary string
	var errs int
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		l := sc.Text()
		n := a.log.line(event.API, event.Diagnostic, l)
		if first == 0 {
			first = n
		}
		if goErr.MatchString(l) {
			errs++
			if summary == "" {
				summary = l
			}
		}
	}
	if summary == "" {
		summary = firstLine(out)
	}
	if errs > 1 {
		summary += fmt.Sprintf(" (+%d more)", errs-1)
	}
	running := a.p.Running()
	a.log.update(func(s *event.Status) {
		s.API, s.APIDetail, s.ErrorSeq, s.LastBuild, s.LastReady, s.Serving = event.APIBuildFailed, summary, first, tb, 0, running
	})
	if !running {
		a.goOffline("the API build failed:\n\n" + string(out))
	}
	return summary
}

func firstLine(b []byte) string {
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			return l
		}
	}
	return "go build failed"
}

// portFreeTimeout bounds the wait for the old server's port to be released.
const portFreeTimeout = 2 * time.Second

// waitPortFree waits until the port can be bound again. The old process has
// exited by now, but a child it left behind could still hold the socket;
// after the bound the new server is started anyway and reports the clash.
func (a *apiServer) waitPortFree() {
	addr := a.addr()
	deadline := time.Now().Add(portFreeTimeout)
	for {
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			ln.Close()
			return
		}
		if time.Now().After(deadline) {
			a.log.errorf(event.API, "port %d still in use %s after the old server stopped", a.plan.APIPort, portFreeTimeout)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// addr is where the app listens: the API port, or the internal one behind
// the HTTP proxy.
func (a *apiServer) addr() string {
	return ":" + strconv.Itoa(a.plan.APIPort)
}

func (a *apiServer) startChild() error {
	script := a.plan.Run
	if len(a.plan.Args) > 0 {
		script += ` "$@"`
	}
	spec := proc.Spec{
		Path:       "sh",
		Args:       append([]string{"-c", script, "sh"}, a.plan.Args...),
		Dir:        a.plan.Root,
		Env:        append(slices.Clone(a.env), "OUT="+a.bin),
		StopSignal: a.plan.StopSignal,
		Grace:      a.plan.StopTimeout,
		Line: func(s string) {
			a.tail.add(s)
			a.log.line(event.API, event.Output, s)
		},
	}
	a.tail.reset()
	p, err := proc.Start(spec)
	if err != nil {
		return err
	}
	a.p = p
	go func() {
		<-p.Done()
		a.exited <- p
	}()
	return nil
}

func (a *apiServer) stopChild() {
	if a.p.Running() {
		a.p.Stop()
	}
}

// notListening is the hint for a server that never accepts on its port.
func (a *apiServer) notListening() string {
	return fmt.Sprintf("API not listening on :%d (check --api-port)", a.plan.APIPort)
}

// accepts reports whether the app accepts connections on its port.
func (a *apiServer) accepts(ctx context.Context) bool {
	return dialable(ctx, a.dials, a.plan.APIPort)
}

// waitReady waits for the new server to accept on its port. After
// ReadyTimeout it says so, and keeps checking every couple of seconds in
// the background in case the server is only slow.
func (a *apiServer) waitReady(ctx context.Context) bool {
	p := a.p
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
			a.log.errorf(event.API, "%s after %s", hint, a.plan.ReadyTimeout)
			a.log.update(func(s *event.Status) { s.API, s.Serving, s.APIDetail = event.APIOffline, false, hint })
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

// watchLate marks a slow server ready if it does start listening.
func (a *apiServer) watchLate(ctx context.Context, p *proc.Proc) {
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
				a.log.infof(event.API, "now listening on :%d", a.plan.APIPort)
				a.log.update(func(s *event.Status) { s.API, s.Serving, s.APIDetail = event.APIReady, true, "" })
				return
			}
		}
	}
}

// goOffline answers on the API port while no server runs, until the next
// start, which closes it first.
func (a *apiServer) goOffline(text string) {
	a.off.stop()
	a.off = serveOffline(a.addr(), "flashpoint: "+text)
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

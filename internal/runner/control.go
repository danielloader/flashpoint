package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/danielloader/flashpoint/internal/capture"
	"github.com/danielloader/flashpoint/internal/event"
	"github.com/danielloader/flashpoint/internal/logfile"
	"github.com/danielloader/flashpoint/internal/sock"
)

// StateDirName is the per-project directory for the pidfile and the control
// socket. It ignores itself in git.
const StateDirName = ".flashpoint"

// ErrNotRunning means no flashpoint is running for the project.
var ErrNotRunning = errors.New("no flashpoint is running for this project")

// request asks for a rebuild of the named components, or without names of
// every one flashpoint rebuilds.
type request struct {
	names []string
	done  chan Result // nil: fire and forget
}

func waiters(c chan Result) []chan<- Result {
	if c == nil {
		return nil
	}
	return []chan<- Result{c}
}

// control is how the CLI reaches a running worktree: HTTP on a unix socket
// in its .flashpoint directory.
type control struct {
	pidfile, sock, addrFile string
	ln                      net.Listener
	requests                chan request
	http                    http.Handler // the HTTP capture's routes, if any
	svc                     *services    // for the compose services' logs
	vars                    []string     // flashpoint's own variables
}

func openControl(root string) (*control, error) {
	dir := filepath.Join(root, StateDirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	gi := filepath.Join(dir, ".gitignore")
	if _, err := os.Stat(gi); err != nil {
		os.WriteFile(gi, []byte("*\n"), 0o644)
	}
	c := &control{
		pidfile:  filepath.Join(dir, "pid"),
		addrFile: filepath.Join(dir, "ctl.addr"),
		requests: make(chan request),
	}
	if pid := readPid(c.pidfile); pid > 0 && pid != os.Getpid() && alive(pid) {
		return nil, fmt.Errorf("flashpoint is already running for this project (pid %d)", pid)
	}
	if err := os.WriteFile(c.pidfile, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o644); err != nil {
		return nil, err
	}
	var err error
	if c.sock, err = sock.Path(dir, "ctl"); err != nil {
		os.Remove(c.pidfile)
		return nil, fmt.Errorf("control socket: %w", err)
	}
	ln, err := sock.Listen(c.sock)
	if err != nil {
		os.Remove(c.pidfile)
		return nil, fmt.Errorf("control socket: %w", err)
	}
	c.ln = ln
	if link := filepath.Join(dir, "ctl"); link != c.sock {
		// connect(2) follows a symlink, and the link's own path is short
		// when given relatively, so `curl --unix-socket .flashpoint/ctl`
		// still works.
		os.Remove(link)
		os.Symlink(c.sock, link)
	}
	os.WriteFile(c.addrFile, []byte(c.sock+"\n"), 0o644)
	return c, nil
}

func (c *control) serve(ctx context.Context, status func() event.Status, logs *logfile.Sink) {
	send := func(r request) bool {
		select {
		case c.requests <- r:
			return true
		case <-ctx.Done():
			return false
		}
	}
	srv := &http.Server{Handler: c.handler(ctx, send, status, logs), ReadHeaderTimeout: 5 * time.Second}
	go srv.Serve(c.ln)
}

// handler is the control API, plain HTTP on the unix socket:
//
//	POST /reload[?name=api][&wait=1]  rebuild; with wait, 200 when ready, 422 on failure
//	GET  /status                      each component's state, the addresses and the last builds
//	GET  /logs/{name}                 the tail of a component's log, or a compose service's
//	GET  /env                         flashpoint's own variables, one NAME=value a line
//	/http...                          the HTTP capture (see capture.Recorder.Handler)
func (c *control) handler(ctx context.Context, send func(request) bool, status func() event.Status, logs *logfile.Sink) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /reload", func(w http.ResponseWriter, r *http.Request) {
		req := request{names: r.URL.Query()["name"], done: make(chan Result, 1)}
		wait := truthy(r.URL.Query().Get("wait"))
		res := Result{OK: true, State: "queued"}
		if !wait {
			// An unknown name is worth saying; anything else is in the log.
			known := map[string]bool{}
			for _, comp := range status().Components {
				known[comp.Name] = true
			}
			for _, n := range req.names {
				wait = wait || !known[n]
			}
		}
		if !wait {
			req.done = nil
		}
		if !send(req) {
			res = stopping
		} else if wait {
			select {
			case res = <-req.done:
			case <-ctx.Done():
				res = stopping
			case <-r.Context().Done():
				return
			}
		}
		code := http.StatusOK
		switch {
		case res.State == "unknown":
			code = http.StatusNotFound
		case res.State == "build_failed":
			code = http.StatusUnprocessableEntity
		case res.State == "stopping":
			code = http.StatusServiceUnavailable
		case !res.OK:
			code = http.StatusBadGateway
		}
		writeJSON(w, code, res)
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, StatusOf(status()))
	})
	mux.HandleFunc("GET /env", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		for _, kv := range c.vars {
			fmt.Fprintln(w, kv)
		}
	})
	capt := c.http
	if capt == nil {
		capt = http.HandlerFunc(capture.Off)
	}
	mux.Handle("/http", capt)
	mux.Handle("/http/", capt)
	mux.HandleFunc("GET /logs/{stream}", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.URL.Query().Get("n"))
		sinceBuild := truthy(r.URL.Query().Get("since_build"))
		name := r.PathValue("stream")
		lines, ok := logs.Tail(name, n, sinceBuild)
		if !ok {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			lctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			defer context.AfterFunc(ctx, cancel)()
			if ok, err := c.svc.logs(lctx, name, n, sinceBuild, truthy(r.URL.Query().Get("follow")), flushing{w}); !ok {
				http.Error(w, fmt.Sprintf("no log named %s; use %s", name, strings.Join(append(slices.Clone(logs.Names()), c.svc.names()...), ", ")), http.StatusNotFound)
			} else if err != nil && lctx.Err() == nil {
				fmt.Fprintf(w, "docker compose logs: %v\n", err)
			}
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if !truthy(r.URL.Query().Get("follow")) {
			for _, l := range lines {
				fmt.Fprintln(w, l)
			}
			return
		}
		lines, more, stop := logs.Follow(name, n, sinceBuild)
		defer stop()
		out := flushing{w}
		fmt.Fprint(out, strings.Join(append(lines, ""), "\n"))
		for {
			select {
			case <-ctx.Done():
				return
			case <-r.Context().Done():
				return
			case l := <-more:
				if _, err := fmt.Fprintln(out, l); err != nil {
					return
				}
			}
		}
	})
	return mux
}

func truthy(s string) bool { return s != "" && s != "0" && s != "false" }

// flushing sends each write on at once, for a log being followed.
type flushing struct{ w http.ResponseWriter }

func (f flushing) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	http.NewResponseController(f.w).Flush()
	return n, err
}

var stopping = Result{State: "stopping", Detail: "flashpoint is stopping"}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

// StatusDoc is GET /status.
type StatusDoc struct {
	// State is the whole stack's: "ready" once every component is, else
	// that of the one furthest from it.
	State      string            `json:"state"`
	Components []ComponentStatus `json:"components"`
	Services   []event.Service   `json:"services,omitempty"`
	// HTTP is "on" or "off", absent when nothing can record requests.
	HTTP       string `json:"http,omitempty"`
	ProbeDials int64  `json:"probeDials"` // connections flashpoint opened to see whether components are up
}

// ComponentStatus is one component in StatusDoc.
type ComponentStatus struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Detail  string `json:"detail,omitempty"`
	Serving bool   `json:"serving"`
	// URL is its address, and Local its own port, for a program that
	// cannot find the name.
	URL     string `json:"url,omitempty"`
	Local   string `json:"local,omitempty"`
	BuildMs int64  `json:"buildMs,omitempty"`
	ReadyMs int64  `json:"readyMs,omitempty"`
	// ReloadMs is how much of ReadyMs nothing answered.
	ReloadMs int64     `json:"reloadMs,omitempty"`
	Since    time.Time `json:"since,omitzero"` // when State last changed
}

// Timing says how long the last build and reload took, or how long what is
// under way has been.
func (c ComponentStatus) Timing() string {
	ms := time.Millisecond
	return event.Timing(c.State, time.Duration(c.BuildMs)*ms, time.Duration(c.ReloadMs)*ms, c.Since, time.Now())
}

// Took and Age are Timing in two parts, for the page.
func (c ComponentStatus) Took() string {
	ms := time.Millisecond
	return event.Took(c.State, time.Duration(c.BuildMs)*ms, time.Duration(c.ReloadMs)*ms)
}

func (c ComponentStatus) Age() string { return event.Age(c.State, c.Since, time.Now()) }

// Component returns the named component's status.
func (d StatusDoc) Component(name string) ComponentStatus {
	for _, c := range d.Components {
		if c.Name == name {
			return c
		}
	}
	return ComponentStatus{}
}

// StatusOf is the status document for s.
func StatusOf(s event.Status) StatusDoc {
	overall, _ := s.Overall()
	d := StatusDoc{State: overall.String(), Services: s.Services, ProbeDials: s.ProbeDials}
	for _, c := range s.Components {
		d.Components = append(d.Components, ComponentStatus{
			Name: c.Name, State: c.State.String(), Detail: c.Detail, Serving: c.Serving, URL: c.URL, Local: c.Local,
			BuildMs: c.LastBuild.Milliseconds(), ReadyMs: c.LastReady.Milliseconds(), ReloadMs: c.LastReload.Milliseconds(), Since: c.Since,
		})
	}
	if s.HTTP != event.HTTPNone {
		d.HTTP = s.HTTP.String()
	}
	return d
}

// Text is the status for a person, one line per component and service.
func (d StatusDoc) Text() string {
	width := 0
	for _, c := range d.Components {
		width = max(width, len(c.Name))
	}
	for _, s := range d.Services {
		width = max(width, len(s.Name))
	}
	var b strings.Builder
	for _, c := range d.Components {
		line := fmt.Sprintf("%-*s  %-12s", width, c.Name, c.State)
		if c.URL != "" {
			line += "  " + c.URL
		}
		if t := c.Timing(); t != "" {
			line += "  (" + t + ")"
		}
		if c.Detail != "" {
			line += "  " + c.Detail
		}
		b.WriteString(strings.TrimRight(line, " ") + "\n")
	}
	if len(d.Services) > 0 {
		b.WriteString("\ncontainers\n")
	}
	for _, s := range d.Services {
		line := fmt.Sprintf("%-*s  %-12s  %s", width, s.Name, s.State, s.Address)
		if !strings.Contains(s.Address, s.Local) {
			line += "  or " + s.Local
		}
		b.WriteString(line + "\n")
	}
	if d.HTTP != "" {
		fmt.Fprintf(&b, "\nhttp capture %s (flashpoint http on|off; flashpoint http reads it)\n", d.HTTP)
	}
	return b.String()
}

func (c *control) close() {
	c.ln.Close()
	os.Remove(c.sock)
	os.Remove(c.addrFile)
	if link := filepath.Join(filepath.Dir(c.pidfile), "ctl"); link != c.sock {
		os.Remove(link)
	}
	if readPid(c.pidfile) == os.Getpid() {
		os.Remove(c.pidfile)
	}
}

func readPid(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// Client returns an HTTP client that talks to the control socket of the
// flashpoint running for root, or ErrNotRunning.
func Client(root string) (*http.Client, error) {
	addr, err := os.ReadFile(filepath.Join(root, StateDirName, "ctl.addr"))
	if err != nil {
		return nil, ErrNotRunning
	}
	path := strings.TrimSpace(string(addr))
	if err := sock.Check(path); err != nil {
		return nil, err
	}
	if c, err := net.DialTimeout("unix", path, 2*time.Second); err != nil {
		return nil, ErrNotRunning
	} else {
		c.Close()
	}
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
	}}, nil
}

// Reload asks root's flashpoint to rebuild the named components, or every
// one it rebuilds. With wait it returns once they are ready.
func Reload(root string, names []string, wait bool, timeout time.Duration) (Result, error) {
	c, err := Client(root)
	if err != nil {
		return Result{}, err
	}
	c.Timeout = timeout
	q := url.Values{"name": names}
	if wait {
		q.Set("wait", "1")
	}
	resp, err := c.Post("http://flashpoint/reload?"+q.Encode(), "", nil)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return Result{}, ErrTimeout
		}
		return Result{}, err
	}
	defer resp.Body.Close()
	var res Result
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return Result{}, fmt.Errorf("control socket: %s: %w", resp.Status, err)
	}
	return res, nil
}

// ErrTimeout means the rebuild did not finish within the timeout.
var ErrTimeout = errors.New("timed out waiting for the rebuild")

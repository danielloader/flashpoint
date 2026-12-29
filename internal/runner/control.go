package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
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

type reqKind int

const (
	reqReload reqKind = iota
	reqRestartWeb
)

type request struct {
	kind   reqKind
	reason string      // "signal" or "cli"
	done   chan Result // nil: fire and forget
}

func waiters(c chan Result) []chan<- Result {
	if c == nil {
		return nil
	}
	return []chan<- Result{c}
}

// control is how something outside the TUI asks for a rebuild: SIGUSR1
// (SIGUSR2 restarts the web server), or `flashpoint reload` over a unix
// socket, which can wait for the result.
type control struct {
	pidfile, sock, addrFile string
	ln                      net.Listener
	sigs                    chan os.Signal
	requests                chan request
	http                    http.Handler // the HTTP capture's routes, if any
	svc                     *services    // for the compose services' logs
	vars                    []string     // flashpoint's own variables
}

func openControl(root string, signals bool) (*control, error) {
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
		sigs:     make(chan os.Signal, 4),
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
	if signals {
		signal.Notify(c.sigs, syscall.SIGUSR1, syscall.SIGUSR2)
	}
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
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case s := <-c.sigs:
				if s == syscall.SIGUSR2 {
					send(request{kind: reqRestartWeb, reason: "signal"})
				} else {
					send(request{kind: reqReload, reason: "signal"})
				}
			}
		}
	}()
	srv := &http.Server{Handler: c.handler(ctx, send, status, logs), ReadHeaderTimeout: 5 * time.Second}
	go srv.Serve(c.ln)
}

// handler is the control API, plain HTTP on the unix socket:
//
//	POST /reload[?wait=1]   rebuild; with wait, 200 when ready, 422 on failure
//	POST /restart-web       restart the dev server
//	GET  /status            both processes' states, URLs and the last build
//	GET  /logs/{stream}     the tail of a log stream, or of a compose service
//	GET  /env               flashpoint's own variables, one NAME=value a line
//	/http...                the HTTP capture (see capture.Recorder.Handler)
func (c *control) handler(ctx context.Context, send func(request) bool, status func() event.Status, logs *logfile.Sink) http.Handler {
	mux := http.NewServeMux()
	queue := func(w http.ResponseWriter, r *http.Request, kind reqKind) {
		req := request{kind: kind, reason: "cli"}
		wait := r.URL.Query().Get("wait")
		if wait != "" && wait != "0" && wait != "false" {
			req.done = make(chan Result, 1)
		}
		res := Result{OK: true, State: "queued"}
		if !send(req) {
			res = stopping
		} else if req.done != nil {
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
		case res.State == "build_failed":
			code = http.StatusUnprocessableEntity
		case res.State == "stopping":
			code = http.StatusServiceUnavailable
		case !res.OK:
			code = http.StatusBadGateway
		}
		writeJSON(w, code, res)
	}
	mux.HandleFunc("POST /reload", func(w http.ResponseWriter, r *http.Request) { queue(w, r, reqReload) })
	mux.HandleFunc("POST /restart-web", func(w http.ResponseWriter, r *http.Request) { queue(w, r, reqRestartWeb) })
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		d := statusJSON(status())
		d.Logs = logs.Paths()
		writeJSON(w, http.StatusOK, d)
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
		since := r.URL.Query().Get("since_build")
		sinceBuild := since != "" && since != "0" && since != "false"
		name := r.PathValue("stream")
		lines, ok := logs.Tail(name, n, sinceBuild)
		if !ok {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			lctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			defer context.AfterFunc(ctx, cancel)()
			if ok, err := c.svc.logs(lctx, name, n, sinceBuild, r.URL.Query().Get("follow") != "", flushing{w}); !ok {
				http.Error(w, fmt.Sprintf("no log named %s; use %s", name, strings.Join(c.svc.streams(), ", ")), http.StatusNotFound)
			} else if err != nil && lctx.Err() == nil {
				fmt.Fprintf(w, "docker compose logs: %v\n", err)
			}
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		for _, l := range lines {
			fmt.Fprintln(w, l)
		}
	})
	return mux
}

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
	API struct {
		State    string `json:"state"`
		Detail   string `json:"detail,omitempty"`
		Serving  bool   `json:"serving"`
		URL      string `json:"url"`
		BuildMs  int64  `json:"buildMs"`
		ReadyMs  int64  `json:"readyMs"`
		Watching bool   `json:"watching"`
	} `json:"api"`
	// HTTP is "on" or "off" behind the gateway, absent without one.
	HTTP       string            `json:"http,omitempty"`
	Services   []event.Service   `json:"services,omitempty"`
	ProbeDials int64             `json:"probeDials"` // connections flashpoint opened to see whether servers are up
	Logs       map[string]string `json:"logs,omitempty"`
	Web        *WebStatus        `json:"web,omitempty"`
}

// WebStatus is the web part of StatusDoc.
type WebStatus struct {
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
	URL    string `json:"url"`
}

// StatusOf is the status document for s.
func StatusOf(s event.Status) StatusDoc { return statusJSON(s) }

func statusJSON(s event.Status) StatusDoc {
	var d StatusDoc
	d.API.State, d.API.Detail, d.API.Serving, d.API.URL = s.API.String(), s.APIDetail, s.Serving, s.APIURL
	d.API.Watching = s.Watching
	d.API.BuildMs, d.API.ReadyMs = s.LastBuild.Milliseconds(), s.LastReady.Milliseconds()
	d.ProbeDials, d.Services = s.ProbeDials, s.Services
	if s.HTTP != event.HTTPNone {
		d.HTTP = s.HTTP.String()
	}
	if s.Web != event.WebNone {
		d.Web = &WebStatus{s.Web.String(), s.WebDetail, s.WebURL}
	}
	return d
}

// Text is the status for a person, one line per process.
func (d StatusDoc) Text() string {
	var b strings.Builder
	api := fmt.Sprintf("api  %-12s %s", d.API.State, d.API.URL)
	if d.API.BuildMs > 0 {
		api += fmt.Sprintf("  (last build %dms", d.API.BuildMs)
		if d.API.ReadyMs > 0 {
			api += fmt.Sprintf(", ready in %dms", d.API.ReadyMs)
		}
		api += ")"
	}
	if d.API.Detail != "" {
		api += "  " + d.API.Detail
	}
	b.WriteString(api + "\n")
	if d.Web != nil {
		web := fmt.Sprintf("web  %-12s %s", d.Web.State, d.Web.URL)
		if d.Web.Detail != "" {
			web += "  " + d.Web.Detail
		}
		b.WriteString(web + "\n")
	}
	for _, s := range d.Services {
		line := fmt.Sprintf("%-12s %s", s.Name, s.Address)
		if s.Note != "" {
			line += "  (" + s.Note + ")"
		}
		if s.Local != s.Address && "http://"+s.Local != s.Address {
			line += "  or " + s.Local
		}
		b.WriteString(line + "\n")
	}
	if d.HTTP != "" {
		fmt.Fprintf(&b, "http capture %s (flashpoint http on|off; flashpoint http reads it)\n", d.HTTP)
	}
	if !d.API.Watching {
		b.WriteString("file watching is off; flashpoint reload rebuilds\n")
	}
	for _, name := range logfile.Streams {
		if p := d.Logs[name]; p != "" {
			fmt.Fprintf(&b, "%s log: %s\n", name, p)
		}
	}
	return b.String()
}

func (c *control) close() {
	signal.Stop(c.sigs)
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

// Request POSTs to path ("/reload" or "/restart-web") on root's flashpoint.
// With wait it returns once the rebuild has finished.
func Request(root, path string, wait bool, timeout time.Duration) (Result, error) {
	c, err := Client(root)
	if err != nil {
		return Result{}, err
	}
	c.Timeout = timeout
	url := "http://flashpoint" + path
	if wait {
		url += "?wait=1"
	}
	resp, err := c.Post(url, "", nil)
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

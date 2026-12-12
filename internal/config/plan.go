package config

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// Overrides are the command-line flags; the zero value overrides nothing.
type Overrides struct {
	APIPort *int
	WebPort *int
	NoWeb   bool
	NoWatch bool
	Args    []string
	// Logs are the --log-* flags; their paths are already absolute.
	Logs     Logs
	LogTimes *bool
	// Allocate picks a port for a port = "auto". nil: any free port.
	Allocate func() (int, error)
}

// Plan is everything flashpoint needs to run, from flashpoint.toml and the
// flags, which win.
type Plan struct {
	Root       string
	ConfigFile string

	// Build and Run are shell commands; Build may be empty.
	Build string
	Run   string
	// Args follow "--" on the command line and are appended to Run.
	Args     []string
	Env      []string
	EnvFiles []string // absolute
	APIPort  int
	// ReadyTimeout bounds the wait for a new server to accept on APIPort.
	ReadyTimeout time.Duration
	StopSignal   syscall.Signal
	StopTimeout  time.Duration

	Web *WebPlan // nil when there is no [web] table or it is disabled

	Logs     LogPlan
	Watch    bool     // rebuild on file changes, not only on request
	Include  []string // api.watch
	Exclude  []string
	Debounce time.Duration
}

// LogPlan says where each stream is teed; a stream without a path is kept
// in memory only.
type LogPlan struct {
	Paths      map[string]string // api, web, flashpoint, all
	Timestamps bool
	Truncate   bool
	MaxSize    int64
}

const defaultLogMaxSize = 10 << 20

func resolveLogs(root string, f, o Logs, times *bool) LogPlan {
	abs := func(p, base string) string {
		if p == "" || filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(base, p)
	}
	lp := LogPlan{Paths: map[string]string{}, Timestamps: true, Truncate: f.Truncate || o.Truncate, MaxSize: defaultLogMaxSize}
	for _, src := range []struct {
		l    Logs
		base string
	}{{f, root}, {o, ""}} {
		if d := abs(src.l.Dir, src.base); d != "" {
			for _, name := range []string{"api", "web", "flashpoint", "all"} {
				lp.Paths[name] = filepath.Join(d, name+".log")
			}
		}
		for name, p := range map[string]string{"api": src.l.API, "web": src.l.Web, "flashpoint": src.l.Flashpoint, "all": src.l.All} {
			if p != "" {
				lp.Paths[name] = abs(p, src.base)
			}
		}
	}
	if f.Timestamps != nil {
		lp.Timestamps = *f.Timestamps
	}
	if times != nil {
		lp.Timestamps = *times
	}
	if f.MaxSize.Bytes > 0 {
		lp.MaxSize = f.MaxSize.Bytes
	}
	if o.MaxSize.Bytes > 0 {
		lp.MaxSize = o.MaxSize.Bytes
	}
	return lp
}

// WebPlan is how to run the dev server.
type WebPlan struct {
	Dir  string
	Argv []string
	Port int
	Env  []string
}

// APIDisplayURL is the address shown to a person.
func (p *Plan) APIDisplayURL() string { return fmt.Sprintf("http://localhost:%d", p.APIPort) }

// WebURL is the dev server's address, or "" without one.
func (p *Plan) WebURL() string {
	if p.Web == nil {
		return ""
	}
	return fmt.Sprintf("http://localhost:%d", p.Web.Port)
}

// Resolve builds the Plan for the project at root. It reports every missing
// required key at once.
func Resolve(root string, f File, o Overrides) (*Plan, error) {
	p := &Plan{
		Root:         root,
		ConfigFile:   filepath.Join(root, FileName),
		Build:        strings.TrimSpace(f.API.Build),
		Run:          strings.TrimSpace(f.API.Run),
		Args:         o.Args,
		ReadyTimeout: or(f.API.ReadyTimeout.Duration, 15*time.Second),
		Logs:         resolveLogs(root, f.Logs, o.Logs, o.LogTimes),
		Watch:        !o.NoWatch && (f.Watch.Enabled == nil || *f.Watch.Enabled),
		Include:      f.API.Watch,
		Exclude:      f.Watch.Exclude,
		Debounce:     or(f.Watch.Debounce.Duration, 150*time.Millisecond),
		StopTimeout:  or(f.API.StopTimeout.Duration, 10*time.Second),
		Env:          envList(f.API.Env),
	}
	var missing []string
	if p.Run == "" {
		missing = append(missing, `api.run, the command that starts the server (e.g. "$OUT")`)
	}
	if p.Watch && len(p.Include) == 0 {
		missing = append(missing, `api.watch, the files that rebuild the server (e.g. ["**/*.go", "go.mod"]), or set watch.enabled = false`)
	}
	apiPort, err := port("api.port", o.APIPort, f.API.Port, o.Allocate)
	if errors.Is(err, errNoPort) {
		missing = append(missing, `api.port, the port your server listens on, or "auto" (or --api-port)`)
	} else if err != nil {
		return nil, err
	}

	var web *Web
	enabled := f.Web.Enabled == nil || *f.Web.Enabled
	if !o.NoWeb && enabled && f.Web.configured() {
		web = &f.Web
		if strings.TrimSpace(web.Command) == "" {
			missing = append(missing, `web.command, the command that starts the dev server (e.g. "pnpm run dev")`)
		}
		if o.WebPort == nil && web.Port == nil {
			missing = append(missing, `web.port, the port your dev server listens on, or "auto" (or --web-port)`)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("%s is missing:\n  %s", FileName, strings.Join(missing, "\n  "))
	}

	sig, err := ParseSignal(first(f.API.StopSignal, "SIGINT"))
	if err != nil {
		return nil, err
	}
	p.StopSignal = sig
	if p.APIPort, err = checkPort("API", apiPort); err != nil {
		return nil, err
	}
	for _, name := range f.API.EnvFile {
		if !filepath.IsAbs(name) {
			name = filepath.Join(root, name)
		}
		p.EnvFiles = append(p.EnvFiles, filepath.Clean(name))
	}
	if web == nil {
		return p, nil
	}

	dir := first(web.Dir, ".")
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(root, dir)
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("web.dir %q is not a directory", web.Dir)
	}
	w := &WebPlan{Dir: filepath.Clean(dir), Env: envList(web.Env), Argv: []string{"sh", "-c", web.Command}}
	n, err := port("web.port", o.WebPort, web.Port, o.Allocate)
	if err != nil {
		return nil, err
	}
	if w.Port, err = checkPort("web", n); err != nil {
		return nil, err
	}
	if w.Port == p.APIPort {
		return nil, fmt.Errorf("the API and web ports are both %d", w.Port)
	}
	p.Web = w
	return p, nil
}

// configured reports whether flashpoint.toml has a [web] table with anything
// in it.
func (w Web) configured() bool {
	return w.Enabled != nil || w.Dir != "" || w.Command != "" || w.Port != nil || len(w.Env) > 0
}

var errNoPort = errors.New("no port")

// port is the flag's value, else the file's: a number, or "auto" for one
// from allocate (any free port when nil).
func port(key string, flag *int, file any, allocate func() (int, error)) (int, error) {
	if flag != nil {
		return *flag, nil
	}
	switch v := file.(type) {
	case nil:
		return 0, errNoPort
	case int64:
		return int(v), nil
	case string:
		if v != "auto" {
			break
		}
		if allocate == nil {
			allocate = FreePort
		}
		n, err := allocate()
		if err != nil {
			return 0, fmt.Errorf("%s = \"auto\": %w", key, err)
		}
		return n, nil
	}
	return 0, fmt.Errorf("%s must be a port number or \"auto\", not %v", key, file)
}

// FreePort asks the kernel for a port nothing is listening on.
func FreePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func checkPort(name string, n int) (int, error) {
	if n < 1 || n > 65535 {
		return 0, fmt.Errorf("%s port %d is out of range", name, n)
	}
	return n, nil
}

// ParseSignal accepts "SIGINT", "INT" or "int".
func ParseSignal(s string) (syscall.Signal, error) {
	switch strings.TrimPrefix(strings.ToUpper(s), "SIG") {
	case "INT":
		return syscall.SIGINT, nil
	case "TERM":
		return syscall.SIGTERM, nil
	case "HUP":
		return syscall.SIGHUP, nil
	case "QUIT":
		return syscall.SIGQUIT, nil
	case "KILL":
		return syscall.SIGKILL, nil
	}
	return 0, fmt.Errorf("unknown stop signal %q (use SIGINT, SIGTERM, SIGHUP, SIGQUIT or SIGKILL)", s)
}

func envList(m map[string]string) []string {
	var env []string
	for k, v := range m {
		env = append(env, k+"="+v)
	}
	sort.Strings(env)
	return env
}

func first(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

func or(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

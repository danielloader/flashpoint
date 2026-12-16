package config

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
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
	// Allocate picks a port for a port = "auto"; key names it ("api.port",
	// "web.port", "ports.db"), so a caller can give back the same port as
	// last time. nil: any free port.
	Allocate func(key string) (int, error)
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
	EnvFiles []string // absolute, read in order for every process
	// APIPort is the public API port, $FLASHPOINT_API_PORT. APIListen is
	// where the app itself listens, $FLASHPOINT_API_LISTEN: the same port,
	// unless the HTTP proxy holds APIPort.
	APIPort   int
	APIListen int
	// HTTP is the capture proxy's settings; nil when it is off.
	HTTP *HTTPPlan
	// ReadyTimeout bounds the wait for a new server to accept on APIPort.
	ReadyTimeout time.Duration
	StopSignal   syscall.Signal
	StopTimeout  time.Duration

	Web *WebPlan // nil when there is no [web] table or it is disabled

	// Ports are the named ports from [ports], resolved.
	Ports   map[string]int
	Compose []ComposePlan

	Logs     LogPlan
	Watch    bool     // rebuild on file changes, not only on request
	Include  []string // api.watch
	Exclude  []string
	Debounce time.Duration
}

// HTTPPlan configures the capture proxy.
type HTTPPlan struct {
	Capture       bool
	MaxBody       int64
	RedactHeaders []string
	RedactFields  []string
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

// ComposePlan is one compose stack to run; Project and Env are not yet
// expanded, since they may use the ports' variables.
type ComposePlan struct {
	Files    []string // absolute
	Services []string
	Project  string
	Env      []string
}

var portName = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// PortKeys are the plan's ports by config key: "api.port", "web.port",
// "http.listen_port" and "ports.<name>".
func (p *Plan) PortKeys() map[string]int {
	m := map[string]int{"api.port": p.APIPort}
	if p.APIListen != p.APIPort {
		m["http.listen_port"] = p.APIListen
	}
	if p.Web != nil {
		m["web.port"] = p.Web.Port
	}
	for name, n := range p.Ports {
		m["ports."+name] = n
	}
	return m
}

// PortVar is the environment variable a named port is exported as.
func PortVar(name string) string { return "FLASHPOINT_PORT_" + strings.ToUpper(name) }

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
	if err := resolveHTTP(p, f.HTTP, o.Allocate); err != nil {
		return nil, err
	}
	for _, name := range f.EnvFiles {
		if !filepath.IsAbs(name) {
			name = filepath.Join(root, name)
		}
		p.EnvFiles = append(p.EnvFiles, filepath.Clean(name))
	}
	if err := resolveExtras(p, root, f, o.Allocate); err != nil {
		return nil, err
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
	if w.Port == p.APIPort || w.Port == p.APIListen {
		return nil, fmt.Errorf("the API and web ports are both %d", w.Port)
	}
	for name, n := range p.Ports {
		if n == w.Port {
			return nil, fmt.Errorf("ports.%s and the web port are both %d", name, n)
		}
	}
	p.Web = w
	return p, nil
}

const defaultMaxBody = 64 << 10

// resolveHTTP sets up the capture proxy, if [http] asks for it, and the
// port the app listens on behind it.
func resolveHTTP(p *Plan, h HTTP, allocate func(string) (int, error)) error {
	p.APIListen = p.APIPort
	if !h.Proxy {
		if h.configured() {
			return errors.New("[http] settings need http.proxy = true")
		}
		return nil
	}
	file := h.ListenPort
	if file == nil {
		file = "auto"
	}
	n, err := port("http.listen_port", nil, file, allocate)
	if err != nil {
		return err
	}
	if p.APIListen, err = checkPort("http.listen_port", n); err != nil {
		return err
	}
	if p.APIListen == p.APIPort {
		return fmt.Errorf("http.listen_port and the API port are both %d; the proxy holds the API port", n)
	}
	p.HTTP = &HTTPPlan{
		Capture:       h.Capture,
		MaxBody:       h.MaxBody.Bytes,
		RedactHeaders: h.RedactHeaders,
		RedactFields:  h.RedactFields,
	}
	if p.HTTP.MaxBody == 0 {
		p.HTTP.MaxBody = defaultMaxBody
	}
	return nil
}

// resolveExtras fills in the named ports and the compose stacks.
func resolveExtras(p *Plan, root string, f File, allocate func(string) (int, error)) error {
	names := make([]string, 0, len(f.Ports))
	for name := range f.Ports {
		names = append(names, name)
	}
	sort.Strings(names)
	p.Ports = map[string]int{}
	seen := map[int]string{p.APIPort: "the API port"}
	if p.APIListen != p.APIPort {
		seen[p.APIListen] = "the API's listen port"
	}
	for _, name := range names {
		if !portName.MatchString(name) {
			return fmt.Errorf("ports.%s: a port's name is lower-case letters, digits and _, starting with a letter", name)
		}
		n, err := port("ports."+name, nil, f.Ports[name], allocate)
		if err != nil {
			return err
		}
		if n, err = checkPort("ports."+name, n); err != nil {
			return err
		}
		if other, ok := seen[n]; ok {
			return fmt.Errorf("ports.%s and %s are both %d", name, other, n)
		}
		seen[n] = "ports." + name
		p.Ports[name] = n
	}
	for i, c := range f.Compose {
		if len(c.Files) == 0 {
			return fmt.Errorf("compose #%d has no files", i+1)
		}
		cp := ComposePlan{Services: c.Services, Project: c.Project, Env: envList(c.Env)}
		for _, name := range c.Files {
			if !filepath.IsAbs(name) {
				name = filepath.Join(root, name)
			}
			if _, err := os.Stat(name); err != nil {
				return fmt.Errorf("compose #%d: %w", i+1, err)
			}
			cp.Files = append(cp.Files, filepath.Clean(name))
		}
		p.Compose = append(p.Compose, cp)
	}
	return nil
}

// configured reports whether flashpoint.toml has a [web] table with anything
// in it.
func (w Web) configured() bool {
	return w.Enabled != nil || w.Dir != "" || w.Command != "" || w.Port != nil || len(w.Env) > 0
}

var errNoPort = errors.New("no port")

// port is the flag's value, else the file's: a number, or "auto" for one
// from allocate (any free port when nil).
func port(key string, flag *int, file any, allocate func(string) (int, error)) (int, error) {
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
			allocate = func(string) (int, error) { return FreePort() }
		}
		n, err := allocate(key)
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

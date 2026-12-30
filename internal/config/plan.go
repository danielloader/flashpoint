package config

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
)

// Plan is everything flashpoint needs to run a worktree, from its
// flashpoint.toml.
type Plan struct {
	Root       string
	ConfigFile string
	Components []ComponentPlan
	Env        []string // for every component and compose; not yet expanded
	EnvFiles   []string // absolute
	Compose    *ComposePlan
	// Queues is how many commands of a queue may run at once, by keyword.
	Queues map[string]int
}

// ComponentPlan is one component, resolved.
type ComponentPlan struct {
	Name  string
	Dir   string // absolute
	Build string
	Run   string
	Watch []string
	// Exclude includes DefaultExclude.
	Exclude []string
	Env     []string // not yet expanded
	// Port is its $PORT; 0 when it has no address.
	Port         int
	ReadyTimeout time.Duration
	StopSignal   syscall.Signal
	StopTimeout  time.Duration
}

// Rebuilt reports whether flashpoint, not the component itself, brings a
// change to it.
func (c ComponentPlan) Rebuilt() bool { return c.Build != "" || len(c.Watch) > 0 }

// Key names its port for allocation and the daemon's registry.
func (c ComponentPlan) Key() string { return c.Name + ".port" }

// ComposePlan is the worktree's compose stack.
type ComposePlan struct {
	Files []string // absolute
	// Override is a compose file flashpoint wrote, which `up` adds after
	// Files. Names are the stack's services and Services their ports. The
	// runner fills these in (runner.Prepare), as only compose can read its
	// files.
	Override string
	Names    []string
	Services []Service
}

// Component returns the named component, or nil.
func (p *Plan) Component(name string) *ComponentPlan {
	for i := range p.Components {
		if p.Components[i].Name == name {
			return &p.Components[i]
		}
	}
	return nil
}

// Services are the compose stack's ports.
func (p *Plan) Services() []Service {
	if p.Compose == nil {
		return nil
	}
	return p.Compose.Services
}

// PortKeys are the plan's ports by key, for the daemon to give back.
func (p *Plan) PortKeys() map[string]int {
	m := map[string]int{}
	for _, c := range p.Components {
		if c.Port > 0 {
			m[c.Key()] = c.Port
		}
	}
	for _, s := range p.Services() {
		m[s.Key()] = s.Port
	}
	return m
}

// Resolve builds the Plan for the project at root. allocate gives a free
// port that stays the worktree's own; key names what for.
func Resolve(root string, f File, allocate func(key string) (int, error)) (*Plan, error) {
	p := &Plan{Root: root, ConfigFile: filepath.Join(root, FileName), Env: envList(f.Env), Queues: f.Queues}
	abs := func(name string) string {
		if filepath.IsAbs(name) {
			return filepath.Clean(name)
		}
		return filepath.Join(root, name)
	}
	if len(f.Components) == 0 {
		return nil, fmt.Errorf("%s has no components; add one, e.g.\n  [api]\n  build = \"go build -o bin/server ./cmd/server\"\n  run = \"bin/server\"\n  watch = [\"**/*.go\", \"go.mod\"]", FileName)
	}
	for _, name := range f.EnvFiles {
		p.EnvFiles = append(p.EnvFiles, abs(name))
	}
	if len(f.Compose) > 0 {
		p.Compose = &ComposePlan{}
		for _, name := range f.Compose {
			if _, err := os.Stat(abs(name)); err != nil {
				return nil, fmt.Errorf("compose: %w", err)
			}
			p.Compose.Files = append(p.Compose.Files, abs(name))
		}
	}
	for _, c := range f.Components {
		cp, err := resolveComponent(c, abs(c.Dir), allocate)
		if err != nil {
			return nil, fmt.Errorf("[%s] %w", c.Name, err)
		}
		p.Components = append(p.Components, cp)
	}
	return p, nil
}

func resolveComponent(c Component, dir string, allocate func(string) (int, error)) (ComponentPlan, error) {
	p := ComponentPlan{
		Name:         c.Name,
		Dir:          dir,
		Build:        strings.TrimSpace(c.Build),
		Run:          strings.TrimSpace(c.Run),
		Watch:        c.Watch,
		Exclude:      append(slices.Clone(DefaultExclude), c.Exclude...),
		Env:          envList(c.Env),
		ReadyTimeout: or(c.ReadyTimeout.Duration, 60*time.Second),
		StopTimeout:  or(c.StopTimeout.Duration, 10*time.Second),
	}
	var err error
	if p.Watch, err = patterns("watch", p.Watch); err != nil {
		return p, err
	}
	if p.Exclude, err = patterns("exclude", p.Exclude); err != nil {
		return p, err
	}
	if p.Build == "" && p.Run == "" {
		return p, errors.New("needs build or run, or both")
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return p, fmt.Errorf("dir %q is not a directory", c.Dir)
	}
	// A server flashpoint restarts is stopped as Ctrl-C would stop it. One
	// that only ever stops for good, such as a dev server, often runs under
	// a shell, whose background jobs ignore SIGINT.
	def := "SIGTERM"
	if p.Rebuilt() {
		def = "SIGINT"
	}
	sig := c.StopSignal
	if sig == "" {
		sig = def
	}
	if p.StopSignal, err = ParseSignal(sig); err != nil {
		return p, err
	}
	if p.Run != "" && (c.Address == nil || *c.Address) {
		if p.Port, err = allocate(p.Key()); err != nil {
			return p, err
		}
	}
	return p, nil
}

// patterns checks a key's globs, and writes them as changed files are
// named: ./src/** is src/**.
func patterns(key string, globs []string) ([]string, error) {
	out := make([]string, len(globs))
	for i, g := range globs {
		out[i] = path.Clean(g)
		if path.IsAbs(g) || out[i] == ".." || strings.HasPrefix(out[i], "../") {
			return nil, fmt.Errorf("%s %q is outside the project; patterns are from its root", key, g)
		}
		if _, err := path.Match(out[i], ""); g == "" || err != nil {
			return nil, fmt.Errorf("%s %q is not a valid pattern", key, g)
		}
	}
	return out, nil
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
	return 0, fmt.Errorf("unknown stop_signal %q (use SIGINT, SIGTERM, SIGHUP, SIGQUIT or SIGKILL)", s)
}

func envList(m map[string]string) []string {
	var env []string
	for k, v := range m {
		env = append(env, k+"="+v)
	}
	sort.Strings(env)
	return env
}

func or(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

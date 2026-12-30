// Package runner builds and runs a worktree's components and containers, and
// keeps them current.
package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/joho/godotenv"

	"github.com/danielloader/flashpoint/internal/capture"
	"github.com/danielloader/flashpoint/internal/config"
	"github.com/danielloader/flashpoint/internal/event"
	"github.com/danielloader/flashpoint/internal/logfile"
	"github.com/danielloader/flashpoint/internal/proc"
	"github.com/danielloader/flashpoint/internal/watch"
)

// Options tune Run.
type Options struct {
	// Name is the worktree's name: $WORKTREE, the compose project, and part
	// of every hostname.
	Name string
	// Env is the environment of the shell that asked for the worktree. Only
	// what tools need passes from it (config.Passes).
	Env []string
	// Gateway is the daemon's gateway, which gives the hostnames.
	Gateway config.Gateway
	// Reload rebuilds the components named, or without a name every one
	// flashpoint rebuilds.
	Reload <-chan []string
	// Revive starts any containers that have stopped.
	Revive <-chan chan<- error
	// OnStart is called once the ports are free and the control socket is
	// open, so a caller can tell a worktree that started from one that
	// failed to (Run returns early with the error).
	OnStart func()
	// BuildGate, when set, is called before each build and returns once the
	// build may run. It calls queued first if the build has to wait. ok is
	// false when ctx ended while waiting; otherwise release ends the build.
	BuildGate func(ctx context.Context, queued func()) (release func(), ok bool)
	// Attach is called once the compose stack is up, if there is one,
	// before the first component starts. It returns when the gateway has
	// the worktree's routes, so what is ready can be reached by name.
	Attach func(context.Context) error
	// Recorder keeps the HTTP exchanges the gateway reports; nil without a
	// gateway. Captured is called after each `flashpoint http on|off` and
	// returns once the gateway acts on it.
	Recorder *capture.Recorder
	Captured func(on bool)
}

// debounce is how long the files must be quiet before a change counts.
const debounce = 100 * time.Millisecond

// Run supervises the worktree until ctx ends. It returns an error only for
// a failure to start, such as a port already in use (a *PortError).
func Run(ctx context.Context, plan *config.Plan, sink event.Sink, opts Options) error {
	env, err := readLayers(plan, opts)
	if err != nil {
		return err
	}
	var names []string
	for _, c := range plan.Components {
		names = append(names, c.Name)
	}
	recent := logfile.New(names)
	log := &logger{sink: multi{sink, recent}}
	log.infof(event.System, "config %s", plan.ConfigFile)
	log.update(func(s *event.Status) {
		s.Components, s.Services = snapshot(plan, opts)
		if opts.Recorder != nil {
			s.HTTP = event.HTTPOff
		}
	})
	for _, c := range plan.Components {
		if c.Port > 0 {
			if err := CheckFree(c.Name, c.Port); err != nil {
				return err
			}
		}
	}
	ctlr, err := openControl(plan.Root)
	if err != nil {
		return err
	}
	defer ctlr.close()
	state, err := stateDir(plan.Root)
	if err != nil {
		return err
	}
	w, err := watchFiles(plan, log)
	if err != nil {
		return err
	}
	defer w.Close()

	svc := newServices(plan, opts.Name, env.stack(), log)
	svc.attach = opts.Attach
	svc.readEnv = func() ([]string, error) {
		e, err := readLayers(plan, opts)
		return e.stack(), err
	}
	var dials dialCounter
	comps := map[string]*component{}
	queues := map[string]*queue{}
	for _, c := range plan.Components {
		a := &component{
			plan: c,
			log:  log,
			src:  event.Source(c.Name),
			readEnv: func() ([]string, error) {
				e, err := readLayers(plan, opts)
				if err != nil {
					return nil, err
				}
				return e.component(c), nil
			},
			env:    env.component(c),
			bin:    filepath.Join(state, c.Name),
			gate:   opts.BuildGate,
			svc:    svc,
			rec:    opts.Recorder,
			ipv4:   opts.Gateway.IPv4Only,
			exited: make(chan *proc.Proc, 4),
			tail:   &tail{},
			dials:  &dials,
		}
		for _, name := range plan.EnvFiles {
			a.envFiles = append(a.envFiles, rel(plan.Root, name))
		}
		if _, pkg := os.Stat(filepath.Join(c.Dir, "package.json")); pkg == nil && strings.HasPrefix(c.Run, "npm ") {
			if _, err := os.Stat(filepath.Join(c.Dir, "node_modules")); err != nil {
				log.errorf(a.src, "no node_modules in %s; install its dependencies first", rel(plan.Root, c.Dir))
			}
		}
		comps[c.Name], queues[c.Name] = a, newQueue()
	}
	ctlr.svc, ctlr.vars = svc, env.vars
	if rec := opts.Recorder; rec != nil {
		defer rec.Close()
		ctlr.http = rec.Handler(captureToggled(log, opts.Captured))
	}

	// The containers start while the first builds run; every component's
	// first start waits for them.
	go svc.Up(ctx, time.Now())
	watching := make(chan struct{})
	go func() { defer close(watching); svc.watch(ctx) }()
	for _, q := range queues {
		q.push(trigger{force: true})
	}
	go func() {
		for files := range w.Changes {
			// The batch comes once nothing has changed for debounce.
			saved := time.Now().Add(-debounce)
			for name, a := range comps {
				if mine := a.concerns(plan.Root, files); len(mine) > 0 {
					queues[name].push(trigger{files: mine, saved: saved})
				}
			}
		}
	}()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case names := <-opts.Reload:
				reload(plan, queues, names, "dashboard", true, nil)
			case done := <-opts.Revive:
				go func() { done <- svc.Revive(ctx) }()
			case r := <-ctlr.requests:
				// Asked for by name, it restarts even if nothing changed.
				reload(plan, queues, r.names, "cli", len(r.names) > 0, r.done)
			}
		}
	}()
	if opts.OnStart != nil {
		opts.OnStart()
	}
	ctlr.serve(ctx, func() event.Status {
		s := log.status()
		s.ProbeDials = dials.n.Load()
		return s
	}, recent)

	var wg sync.WaitGroup
	for name, a := range comps {
		wg.Go(func() { a.loop(ctx, queues[name], func() { w.Rescan() }) })
	}
	wg.Wait()
	<-watching
	svc.Stop()
	log.update(func(s *event.Status) {
		for i := range s.Components {
			c := &s.Components[i]
			c.State, c.Serving, c.Since = event.Offline, false, time.Now()
		}
	})
	return nil
}

// snapshot is the stack before anything has started.
func snapshot(plan *config.Plan, opts Options) ([]event.Component, []event.Service) {
	var comps []event.Component
	for _, c := range plan.Components {
		e := event.Component{Name: c.Name, State: event.Starting, Since: time.Now(), Rebuilt: c.Rebuilt()}
		if c.Port > 0 {
			e.Local = config.Local(c.Port)
			e.URL = "http://" + e.Local
			if opts.Gateway.On() {
				e.URL = opts.Gateway.URL(config.Host(opts.Name, c.Name))
			}
		}
		comps = append(comps, e)
	}
	var svcs []event.Service
	for _, s := range plan.Services() {
		svcs = append(svcs, event.Service{Name: s.Label(), Service: s.Name, State: "starting", Address: s.Shown(opts.Name, opts.Gateway), Local: config.Local(s.Port)})
	}
	return comps, svcs
}

// watchFiles watches what any component asks for, and the env files.
func watchFiles(plan *config.Plan, log *logger) (*watch.Watcher, error) {
	opts := watch.Options{
		Root:     plan.Root,
		Exclude:  append([]string{".flashpoint/**"}, config.DefaultExclude...),
		Debounce: debounce,
		OnError:  func(err error) { log.errorf(event.System, "watch: %v", err) },
		// Each directory watched costs descriptors, on macOS one for each of
		// its files, so not those that every component excludes.
		Skip: func(dir string) bool {
			for _, c := range plan.Components {
				if len(c.Watch) > 0 && !watch.Excludes(c.Exclude, dir) {
					return false
				}
			}
			return !slices.ContainsFunc(plan.EnvFiles, func(f string) bool {
				return strings.HasPrefix(filepath.ToSlash(rel(plan.Root, f)), dir+"/")
			})
		},
	}
	for _, c := range plan.Components {
		opts.Include = append(opts.Include, c.Watch...)
	}
	patterns := uniq(opts.Include)
	for _, name := range plan.EnvFiles {
		opts.Include = append(opts.Include, filepath.ToSlash(rel(plan.Root, name)))
	}
	w, dirs, err := watch.New(opts)
	if err == nil && len(patterns) > 0 {
		log.infof(event.System, "watching %s in %d directories", strings.Join(patterns, ", "), dirs)
	}
	return w, err
}

// concerns picks the changed files that matter to the component: those it
// watches, and the env files.
func (a *component) concerns(root string, files []string) []string {
	return slices.DeleteFunc(slices.Clone(files), func(f string) bool {
		return !slices.Contains(a.envFiles, f) &&
			!watch.Relevant(watch.Options{Root: root, Include: a.plan.Watch, Exclude: a.plan.Exclude}, filepath.Join(root, f))
	})
}

// reload rebuilds the named components, or every one flashpoint rebuilds,
// or failing that every one there is. With force each restarts even if its
// build changes nothing. done, if set, gets one result for all.
func reload(plan *config.Plan, queues map[string]*queue, names []string, why string, force bool, done chan<- Result) {
	for _, n := range names {
		if queues[n] == nil {
			if done != nil {
				done <- Result{State: "unknown", Detail: fmt.Sprintf("there is no component %s; the components are %s", n, strings.Join(slices.Sorted(maps.Keys(queues)), ", "))}
			}
			return
		}
	}
	if len(names) == 0 {
		for _, c := range plan.Components {
			if c.Rebuilt() {
				names = append(names, c.Name)
			}
		}
	}
	if len(names) == 0 {
		names = slices.Sorted(maps.Keys(queues))
	}
	results := make([]chan Result, len(names))
	for i, n := range names {
		t := trigger{reasons: []string{why}, force: force}
		if done != nil {
			results[i] = make(chan Result, 1)
			t.waiters = waiters(results[i])
		}
		queues[n].push(t)
	}
	if done == nil {
		return
	}
	go func() {
		all := Result{OK: true, State: "ready"}
		var details []string
		for i, n := range names {
			r := <-results[i]
			if len(names) == 1 {
				all = r
				details = []string{r.Detail}
				break
			}
			details = append(details, n+": "+r.Detail)
			all.BuildMs = max(all.BuildMs, r.BuildMs)
			if !r.OK && all.OK {
				all.OK, all.State, all.Errors = false, r.State, r.Errors
			}
		}
		all.Detail = strings.Join(details, "\n")
		done <- all
	}()
}

// layers are where the environment comes from.
type layers struct {
	shell  []string // only what tools need to run (config.Passes)
	shared []string // [env]
	files  []string // the env files, in order
	vars   []string // flashpoint's own, which nothing overrides
}

// readLayers reads the environment afresh.
func readLayers(plan *config.Plan, opts Options) (layers, error) {
	e := layers{shell: config.Passthrough(opts.Env), vars: flashpointVars(plan, opts)}
	var err error
	if e.files, err = envFiles(plan); err != nil {
		return e, err
	}
	e.shared = expandAmong(plan.Env, envMap(join(e.files, e.vars)), lookup(e.shell))
	return e, nil
}

// stack is compose's environment.
func (e layers) stack() []string { return join(e.shell, e.shared, e.files, e.vars) }

// component is one component's environment. The env files come after its own
// env, so a developer's value wins over the project's.
func (e layers) component(c config.ComponentPlan) []string {
	vars := slices.Clone(e.vars)
	if c.Port > 0 {
		vars = append(vars, "PORT="+strconv.Itoa(c.Port))
	}
	own := expandAmong(c.Env, envMap(join(e.files, vars)), lookup(e.shell, e.shared))
	out := join(e.shell, e.shared, own, e.files, vars)
	if !c.Rebuilt() {
		// A dev server's stdout is a pipe; keep its colours.
		out = append(out, "FORCE_COLOR=1")
	}
	return out
}

// lookup resolves ${VAR} against environments; a later one wins.
func lookup(envs ...[]string) func(string) string {
	m := envMap(join(envs...))
	return func(k string) string { return m[k] }
}

// join joins environments; a later entry wins, as for exec.
func join(envs ...[]string) []string {
	var out []string
	for _, e := range envs {
		out = append(out, e...)
	}
	return out
}

// envFiles reads the env files in order; a missing one is skipped.
func envFiles(plan *config.Plan) ([]string, error) {
	var env []string
	for _, name := range plan.EnvFiles {
		b, err := os.ReadFile(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		m, err := godotenv.UnmarshalBytes(b)
		if err != nil {
			// The parser's error quotes the file, secrets and all.
			return nil, fmt.Errorf("%s, line %d: not a NAME=value that can be read", rel(plan.Root, name), badLine(b))
		}
		for _, k := range slices.Sorted(maps.Keys(m)) {
			env = append(env, k+"="+m[k])
		}
	}
	return env, nil
}

// flashpointVars are flashpoint's own variables: the worktree's name, for
// addresses such as http://web.$WORKTREE.localhost, and the localhost
// address of each component and service, for a program that cannot find such
// a name.
func flashpointVars(plan *config.Plan, opts Options) []string {
	vars := []string{"WORKTREE=" + opts.Name, "WORKTREE_HOST=" + opts.Gateway.WithPort(opts.Name+".localhost")}
	for _, c := range plan.Components {
		if c.Port > 0 {
			vars = append(vars, config.AddrVar(c.Name)+"="+config.Local(c.Port))
		}
	}
	for _, s := range plan.Services() {
		vars = append(vars, config.AddrVar(s.Label())+"="+config.Local(s.Port))
	}
	return vars
}

// PurgeProject removes the worktree's compose containers and volumes. What
// compose made for it is known by its name, whatever its config says now.
func PurgeProject(worktree string, env []string, sink event.Sink) error {
	return byName(worktree, env, sink).Purge()
}

// StopProject stops containers that compose may still run for a worktree
// that has no stack here.
func StopProject(worktree string, env []string, sink event.Sink) error {
	s := byName(worktree, env, sink)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	return s.run(ctx, []string{"compose", "-p", s.project, "stop"}, true)
}

func byName(worktree string, env []string, sink event.Sink) *services {
	return &services{plan: &config.ComposePlan{}, project: Project(worktree), env: config.Passthrough(env), log: &logger{sink: sink}}
}

// multi sends events to several sinks.
type multi []event.Sink

func (m multi) Line(l event.Line) {
	for _, s := range m {
		s.Line(l)
	}
}

func (m multi) Status(st event.Status) {
	for _, s := range m {
		s.Status(st)
	}
}

// badLine is the line at which an env file stops making sense: the one
// after the longest beginning of it that parses.
func badLine(b []byte) int {
	lines := bytes.SplitAfter(b, []byte("\n"))
	for n := len(lines) - 1; n > 0; n-- {
		if _, err := godotenv.UnmarshalBytes(bytes.Join(lines[:n], nil)); err == nil {
			return n + 1
		}
	}
	return 1
}

// envMap resolves an environment list; a later entry wins, as for exec.
func envMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

// envDiff names the variables that differ between two environments.
func envDiff(a, b []string) []string {
	ma, mb := envMap(a), envMap(b)
	var out []string
	for k, v := range mb {
		if old, ok := ma[k]; !ok || old != v {
			out = append(out, k)
		}
	}
	for k := range ma {
		if _, ok := mb[k]; !ok {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// ExpandEnv expands the variables in each KEY=value: from over first, then
// from the entries themselves, then from under.
func ExpandEnv(kvs []string, over map[string]string, under func(string) string) []string {
	return expandAmong(kvs, over, under)
}

// expandAmong is ExpandEnv. An entry that refers to itself, as PATH may,
// means the one under it.
func expandAmong(kvs []string, over map[string]string, under func(string) string) []string {
	raw := envMap(kvs)
	busy := map[string]bool{}
	var value func(name string) string
	value = func(name string) string {
		if v, ok := over[name]; ok {
			return v
		}
		v, ok := raw[name]
		if !ok || busy[name] {
			return under(name)
		}
		busy[name] = true
		defer delete(busy, name)
		return expand(v, value)
	}
	out := make([]string, len(kvs))
	for i, kv := range kvs {
		k, v, _ := strings.Cut(kv, "=")
		busy[k] = true
		out[i] = k + "=" + expand(v, value)
		delete(busy, k)
	}
	return out
}

// expand expands $VAR, ${VAR} and ${VAR:-default}.
func expand(s string, getenv func(string) string) string {
	return os.Expand(s, func(name string) string {
		if n, def, ok := strings.Cut(name, ":-"); ok {
			if val := getenv(n); val != "" {
				return val
			}
			return def
		}
		return getenv(name)
	})
}

// stateDir is a per-worktree directory for build output, outside the
// project so it never needs a .gitignore entry.
func stateDir(root string) (string, error) {
	base := os.Getenv("FLASHPOINT_CACHE_DIR")
	if base == "" {
		var err error
		if base, err = os.UserCacheDir(); err != nil {
			base = os.TempDir()
		}
		base = filepath.Join(base, "flashpoint")
	}
	sum := sha256.Sum256([]byte(root))
	dir := filepath.Join(base, filepath.Base(root)+"-"+hex.EncodeToString(sum[:])[:10])
	return dir, os.MkdirAll(dir, 0o755)
}

func rel(root, p string) string {
	if r, err := filepath.Rel(root, p); err == nil {
		return r
	}
	return p
}

// Package runner runs the API and the web app and keeps them current.
package runner

import (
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

	"github.com/danielloader/flashpoint/internal/capture"
	"github.com/danielloader/flashpoint/internal/config"
	"github.com/danielloader/flashpoint/internal/event"
	"github.com/danielloader/flashpoint/internal/logfile"
	"github.com/danielloader/flashpoint/internal/proc"
	"github.com/danielloader/flashpoint/internal/watch"
	"github.com/joho/godotenv"
)

// Control is a request from the front end.
type Control int

const (
	Rebuild Control = iota
	RestartWeb
)

// Options tune Run for the front end.
type Options struct {
	// Color asks children for coloured output (FORCE_COLOR) though their
	// stdout is a pipe.
	Color bool
	// Env is the environment the project runs in: the base for both
	// children and the build command, and what ${VAR} in the config expands
	// against. nil means this process's own environment. A daemon
	// running several worktrees passes each one the environment of the
	// shell that registered it.
	Env []string
	// NoSignals leaves SIGUSR1 and SIGUSR2 alone. A process running several
	// projects cannot tell which one a signal means; the control socket can.
	NoSignals bool
	// Name is the worktree's name, exported as $FLASHPOINT_NAME and the
	// default compose project; default the project directory's name.
	Name string
	// Gateway is the daemon's gateway, when it runs one: the worktree's URLs
	// are then http://<name>.localhost:<port> and the like.
	Gateway config.Gateway
	// Attach is called once the compose stacks are up, if there are any,
	// before the API first starts. It returns when the gateway has the
	// worktree's routes, so what is ready can be reached by name.
	Attach func(context.Context) error
	// Recorder keeps the HTTP exchanges the gateway reports; nil without a
	// gateway. Captured is called after each `flashpoint http on|off` and
	// returns once the gateway acts on it.
	Recorder *capture.Recorder
	Captured func(on bool)
	// OnStart is called once the ports are free and the control socket is
	// open, so a caller can tell a project that started from one that
	// failed to (Run returns early with the error).
	OnStart func()
	// BuildGate, when set, is called before each build and returns once the
	// build may run. It calls queued first if the build has to wait. ok is
	// false when ctx ended while waiting; otherwise release ends the build.
	BuildGate func(ctx context.Context, queued func()) (release func(), ok bool)
}

// Run supervises the project until ctx ends. It returns an error only for a
// failure to start, such as a port already in use (a *PortError).
func Run(ctx context.Context, plan *config.Plan, sink event.Sink, ctl <-chan Control, opts Options) error {
	base, err := projectEnv(plan, opts)
	if err != nil {
		return err
	}
	tee, err := logfile.New(logfile.Options{
		Paths:      plan.Logs.Paths,
		Timestamps: plan.Logs.Timestamps,
		Truncate:   plan.Logs.Truncate,
		MaxSize:    plan.Logs.MaxSize,
	}, nil)
	if err != nil {
		return err
	}
	defer tee.Close()
	log := &logger{sink: multi{sink, tee}}
	tee.SetWarn(func(err error) { log.errorf(event.System, "%v; carrying on without it", err) })
	log.infof(event.System, "config %s", plan.ConfigFile)
	for _, name := range logfile.Streams {
		if p := plan.Logs.Paths[name]; p != "" {
			log.infof(event.System, "%s log: %s", name, rel(plan.Root, p))
		}
	}
	log.update(func(s *event.Status) {
		u := plan.URLs(worktreeName(plan, opts), opts.Gateway)
		s.API, s.APIURL, s.WebURL = event.APIStarting, u.API, u.Web
		s.Services = serviceList(plan, worktreeName(plan, opts), opts.Gateway)
		if plan.Web != nil {
			s.Web = event.WebStarting
		}
	})

	if plan.Web != nil {
		if err := checkFree("web", plan.Web.Port); err != nil {
			return err
		}
	}
	ctlr, err := openControl(plan.Root, !opts.NoSignals)
	if err != nil {
		return err
	}
	defer ctlr.close()
	var (
		w      *watch.Watcher
		rescan = func() {}
	)
	if plan.Watch {
		var dirs int
		w, dirs, err = watch.New(watch.Options{
			Root:     plan.Root,
			Include:  append(slices.Clone(plan.Include), envPatterns(plan)...),
			Exclude:  append([]string{".flashpoint/**"}, plan.Exclude...),
			Debounce: plan.Debounce,
			OnError:  func(err error) { log.errorf(event.System, "watch: %v", err) },
		})
		if err != nil {
			return err
		}
		defer w.Close()
		rescan = func() { w.Rescan() }
		log.infof(event.API, "watching %s in %d directories", strings.Join(plan.Include, ", "), dirs)
	}
	log.update(func(s *event.Status) { s.Watching = plan.Watch })

	var apiDials, webDials dialCounter
	state, err := stateDir(plan.Root)
	if err != nil {
		return err
	}
	api := &apiServer{
		plan:   plan,
		log:    log,
		bin:    filepath.Join(state, "api"),
		svc:    newServices(plan, log, base),
		gate:   opts.BuildGate,
		base:   base,
		shell:  shellEnv(opts),
		vars:   flashpointVars(plan, opts),
		exited: make(chan *proc.Proc, 4),
		tail:   &tail{},
		dials:  &apiDials,
		logs:   tee.Paths(),
	}
	if err := checkFree("API", plan.APIPort); err != nil {
		return err
	}
	api.env = apiEnv(plan, base)
	api.svc.attach = opts.Attach
	ctlr.svc, ctlr.vars = api.svc, api.vars
	api.ipv4 = opts.Gateway.IPv4Only
	if rec := opts.Recorder; rec != nil {
		defer rec.Close()
		api.rec = rec
		toggled := captureToggled(log, opts.Captured)
		ctlr.http = rec.Handler(plan.URLs(worktreeName(plan, opts), opts.Gateway).API, toggled)
		log.update(func(s *event.Status) {
			s.HTTP = event.HTTPOff
			if rec.Capturing() {
				s.HTTP = event.HTTPOn
			}
		})
	}
	for _, name := range plan.EnvFiles {
		api.envFiles = append(api.envFiles, rel(plan.Root, name))
	}

	var web *webServer
	if plan.Web != nil {
		web = &webServer{plan: plan.Web, log: log, ipv4: opts.Gateway.IPv4Only, env: webEnv(plan, base, opts.Color), dials: &webDials}
		_, pkg := os.Stat(filepath.Join(plan.Web.Dir, "package.json"))
		if _, mods := os.Stat(filepath.Join(plan.Web.Dir, "node_modules")); pkg == nil && mods != nil {
			log.errorf(event.Web, "no node_modules in %s; install its dependencies first", rel(plan.Root, plan.Web.Dir))
		}
		web.start(ctx)
		// An env file change reaches the web server too: it restarts when
		// its environment changed.
		api.onBase = func(base []string) {
			env := webEnv(plan, base, opts.Color)
			if changed := envDiff(web.environ(), env); len(changed) > 0 {
				log.infof(event.Web, "environment changed (%s)", strings.Join(changed, ", "))
				web.setEnv(env)
				go web.restart(ctx)
			}
		}
	}

	// The containers start while the first build runs; the API's first
	// start waits for them.
	go api.svc.Up(ctx)
	q := newQueue()
	q.push(trigger{force: true})
	if w != nil {
		go func() {
			for files := range w.Changes {
				// The batch comes once nothing has changed for Debounce.
				q.push(trigger{files: files, saved: time.Now().Add(-plan.Debounce)})
			}
		}()
	}
	restartWeb := func(reason string) {
		if web == nil {
			return
		}
		log.infof(event.Web, "restart requested (%s)", reason)
		go web.restart(ctx)
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case c := <-ctl:
				switch c {
				case Rebuild:
					q.push(trigger{reasons: []string{"key"}, force: true})
				case RestartWeb:
					restartWeb("key")
				}
			case r := <-ctlr.requests:
				switch r.kind {
				case reqReload:
					q.push(trigger{reasons: []string{r.reason}, waiters: waiters(r.done)})
				case reqRestartWeb:
					restartWeb(r.reason)
					if r.done != nil {
						r.done <- Result{OK: web != nil, State: "queued"}
					}
				}
			}
		}
	}()
	if opts.OnStart != nil {
		opts.OnStart()
	}
	ctlr.serve(ctx, func() event.Status {
		s := log.status()
		s.ProbeDials = apiDials.n.Load() + webDials.n.Load()
		return s
	}, tee)
	if !plan.Watch {
		if opts.NoSignals {
			log.infof(event.API, "file watching is off; reload with: flashpoint reload")
		} else {
			log.infof(event.API, "file watching is off; reload with: kill -USR1 %d, or flashpoint reload", os.Getpid())
		}
	}

	var wg sync.WaitGroup
	if web != nil {
		wg.Go(func() {
			<-ctx.Done()
			web.stop()
		})
	}
	api.loop(ctx, q, rescan)
	wg.Wait()
	api.svc.Stop()
	log.update(func(s *event.Status) {
		s.API, s.Serving = event.APIOffline, false
		if s.Web != event.WebNone {
			s.Web = event.WebDown
		}
	})
	return nil
}

// projectEnv is the environment the project runs in, plus flashpoint's
// variables: the ports, for the config to pass on (PORT =
// "${FLASHPOINT_API_PORT}"; flashpoint does not set the app's port itself),
// and the worktree's name.
func projectEnv(plan *config.Plan, opts Options) ([]string, error) {
	files, err := envFiles(plan)
	if err != nil {
		return nil, err
	}
	return layer(shellEnv(opts), files, flashpointVars(plan, opts)), nil
}

// layer joins environments; a later entry wins, as for exec.
func layer(envs ...[]string) []string {
	var out []string
	for _, e := range envs {
		out = append(out, e...)
	}
	return out
}

// shellEnv is what passes from the shell: only what tools need to run (see
// config.Passes). The stack's values come from its env files and config.
func shellEnv(opts Options) []string {
	if opts.Env == nil {
		return config.Passthrough(os.Environ())
	}
	return config.Passthrough(opts.Env)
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
			return nil, fmt.Errorf("%s: %w", rel(plan.Root, name), err)
		}
		for _, k := range slices.Sorted(maps.Keys(m)) {
			env = append(env, k+"="+m[k])
		}
	}
	return env, nil
}

// flashpointVars are flashpoint's own variables, which no env file can
// override.
func flashpointVars(plan *config.Plan, opts Options) []string {
	base := []string{"FLASHPOINT_API_PORT=" + strconv.Itoa(plan.APIPort)}
	if plan.Web != nil {
		base = append(base, "FLASHPOINT_WEB_PORT="+strconv.Itoa(plan.Web.Port))
	}
	for _, name := range slices.Sorted(maps.Keys(plan.Ports)) {
		base = append(base, config.PortVar(name)+"="+strconv.Itoa(plan.Ports[name]))
	}
	name := worktreeName(plan, opts)
	// Where browsers and people reach each server: the gateway's hostnames
	// under the daemon, localhost ports otherwise. A config uses these for
	// the app's public URLs (PUBLIC_URL = "${FLASHPOINT_WEB_URL}").
	u := plan.URLs(name, opts.Gateway)
	base = append(base, "FLASHPOINT_API_URL="+u.API)
	if u.Web != "" {
		base = append(base, "FLASHPOINT_WEB_URL="+u.Web)
	}
	for _, n := range slices.Sorted(maps.Keys(u.Ports)) {
		base = append(base, config.URLVar(n)+"="+u.Ports[n])
	}
	// Where the stack's own processes reach the API and the compose services
	// (FLASHPOINT_ADDR_POSTGRES is host:port), and where a browser reaches
	// an HTTP service (FLASHPOINT_URL_DEX).
	base = append(base, "FLASHPOINT_API_ENDPOINT="+plan.APIEndpoint(name, opts.Gateway))
	for _, s := range plan.Services {
		if s.Addr() == "" {
			continue
		}
		base = append(base, "FLASHPOINT_ADDR_"+s.Var()+"="+s.Addr())
		if s.Kind == config.HTTPPort {
			base = append(base, config.URLVar(s.Var())+"=http://"+s.Shown(name, opts.Gateway))
		}
	}
	return append(base, "FLASHPOINT_NAME="+name)
}

// serviceList is every server but the API and the web app.
func serviceList(plan *config.Plan, name string, g config.Gateway) []event.Service {
	var out []event.Service
	urls := plan.URLs(name, g).Ports
	for _, n := range slices.Sorted(maps.Keys(plan.Ports)) {
		out = append(out, event.Service{Name: config.RouteLabel(n), Address: urls[n], Local: fmt.Sprintf("localhost:%d", plan.Ports[n])})
	}
	for _, s := range plan.Services {
		if s.Addr() == "" {
			continue
		}
		sv := event.Service{Name: s.Label(), Address: s.Shown(name, g), Local: s.Addr()}
		switch {
		case s.Kind == config.HTTPPort:
			sv.Address = "http://" + sv.Address
		case s.Kind == config.PostgresPort && sv.Address != sv.Local:
			sv.Note = "needs TLS: sslmode=require"
		}
		out = append(out, sv)
	}
	return out
}

func worktreeName(plan *config.Plan, opts Options) string {
	if opts.Name != "" {
		return opts.Name
	}
	return config.Name(plan.Root)
}

// Purge removes the project's compose containers and volumes. Call it once
// the project has stopped.
func Purge(plan *config.Plan, sink event.Sink, opts Options) error {
	env, err := projectEnv(plan, opts)
	if err != nil {
		// Purging needs no values; the files' error stays theirs.
		env = layer(shellEnv(opts), flashpointVars(plan, opts))
	}
	return newServices(plan, &logger{sink: sink}, env).Purge()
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

// apiEnv is the API's environment: the stack's (base), then api.env, which
// expands ${VAR} against it.
func apiEnv(plan *config.Plan, base []string) []string {
	vars := envMap(base)
	return append(slices.Clone(base), expandEnv(plan.Env, func(k string) string { return vars[k] })...)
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

func webEnv(plan *config.Plan, base []string, color bool) []string {
	vars := envMap(base)
	env := append(slices.Clone(base), expandEnv(plan.Web.Env, func(k string) string { return vars[k] })...)
	if color {
		// The dev server's stdout is a pipe; keep its colours for the TUI.
		env = append(env, "FORCE_COLOR=1")
	}
	return env
}

// ExpandEnv is expandEnv for callers outside the runner.
func ExpandEnv(kvs []string, getenv func(string) string) []string { return expandEnv(kvs, getenv) }

// expandEnv expands $VAR, ${VAR} and ${VAR:-default} in each KEY=value
// against the caller's environment, so a config value can be a default
// that the caller overrides. A plain value always wins.
func expandEnv(kvs []string, getenv func(string) string) []string {
	out := make([]string, len(kvs))
	for i, kv := range kvs {
		k, v, _ := strings.Cut(kv, "=")
		out[i] = k + "=" + os.Expand(v, func(name string) string {
			if n, def, ok := strings.Cut(name, ":-"); ok {
				if val := getenv(n); val != "" {
					return val
				}
				return def
			}
			return getenv(name)
		})
	}
	return out
}

// stateDir is a per-checkout directory for the build output, outside the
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

// envPatterns are the env files as watch patterns, so a change to one
// reaches the build loop.
func envPatterns(plan *config.Plan) []string {
	var out []string
	for _, name := range plan.EnvFiles {
		out = append(out, filepath.ToSlash(rel(plan.Root, name)))
	}
	return out
}

func rel(root, p string) string {
	if r, err := filepath.Rel(root, p); err == nil {
		return r
	}
	return p
}

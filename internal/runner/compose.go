package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/danielloader/flashpoint/internal/config"
	"github.com/danielloader/flashpoint/internal/event"
	"github.com/danielloader/flashpoint/internal/proc"
)

// services runs the project's compose stack. Up starts it once; components
// wait for it before their first start, so builds overlap the containers
// starting. A nil *services has no containers.
type services struct {
	plan    *config.ComposePlan // nil for no stack
	project string
	root    string
	log     *logger
	// readEnv reads the environment afresh, env files included; nil for one
	// that does not change.
	readEnv func() ([]string, error)
	envMu   sync.Mutex
	env     []string // what compose last had
	// attach, when set, is called once the stack is up, or at once without
	// one, and waits until the gateway has the worktree's routes.
	attach func(context.Context) error

	mu     sync.Mutex
	up     bool
	upAt   time.Time // when Up last succeeded
	failed time.Time // when Up last failed, with err
	err    error
	built  atomic.Int64 // when the last build started, in Unix nanoseconds
}

func (s *services) environ() []string {
	s.envMu.Lock()
	defer s.envMu.Unlock()
	return s.env
}

// refreshEnv reads the environment again and names the variables that
// changed. While an env file does not parse, the environment stays.
func (s *services) refreshEnv() []string {
	if s.readEnv == nil {
		return nil
	}
	env, err := s.readEnv()
	if err != nil {
		s.log.errorf(event.System, "%v; the containers keep the previous environment", err)
		return nil
	}
	s.envMu.Lock()
	defer s.envMu.Unlock()
	changed := envDiff(s.env, env)
	s.env = env
	return changed
}

// Revive is Up for a stack that ran: it starts what has stopped, and gives
// the containers what has changed in the env files since they started.
func (s *services) Revive(ctx context.Context) error {
	if s.plan == nil {
		return s.Up(ctx, time.Now())
	}
	// Docker's word, and at once: what it has just announced may still be on
	// its way to watch. The answer is not older than what was done either.
	s.refresh(ctx)
	defer s.refresh(ctx)
	s.mu.Lock()
	if changed := s.refreshEnv(); len(changed) > 0 && s.up {
		s.log.infof(event.System, "environment changed (%s); updating the containers", strings.Join(changed, ", "))
		s.up = false
	}
	s.mu.Unlock()
	return s.Up(ctx, time.Now())
}

// Project is a worktree's compose project. It is never what compose itself
// would call a project run in that directory without flashpoint, nor the
// gateway's own, so stopping or purging one leaves those alone.
func Project(worktree string) string { return "fp-" + worktree }

func newServices(plan *config.Plan, worktree string, env []string, log *logger) *services {
	return &services{plan: plan.Compose, project: Project(worktree), root: plan.Root, env: env, log: log}
}

// args starts a compose command with the project's files.
func (s *services) args() []string {
	args := []string{"compose", "-p", s.project}
	for _, f := range s.plan.Files {
		args = append(args, "-f", f)
	}
	return args
}

// base starts a compose command: by project and files, or by project alone
// once the files are gone (a deleted worktree), which compose can still stop
// through its labels. byName says which.
func (s *services) base() (args []string, byName bool) {
	for _, f := range s.plan.Files {
		if _, err := os.Stat(f); err != nil {
			return []string{"compose", "-p", s.project}, true
		}
	}
	return s.args(), false
}

// names are the compose services.
func (s *services) names() []string {
	if s.plan == nil {
		return nil
	}
	return s.plan.Names
}

// logs writes a compose service's log to w: the last n lines (0 for all),
// or those since the last build started, and with follow each new one until
// ctx ends. ok is false when the project has no such service.
func (s *services) logs(ctx context.Context, service string, n int, sinceBuild, follow bool, w io.Writer) (ok bool, err error) {
	if s.plan == nil || !slices.Contains(s.plan.Names, service) {
		return false, nil
	}
	args := []string{"compose", "-p", s.project, "logs", "--no-color", "--no-log-prefix"}
	if n > 0 {
		args = append(args, "--tail", strconv.Itoa(n))
	}
	if at := s.built.Load(); sinceBuild && at > 0 {
		args = append(args, "--since", time.Unix(0, at).UTC().Format(time.RFC3339Nano))
	}
	if follow {
		args = append(args, "--follow")
	}
	return true, s.output(ctx, append(args, service), w)
}

// output runs a compose command by project name, sending what it prints to
// w.
func (s *services) output(ctx context.Context, args []string, w io.Writer) error {
	dir, err := os.MkdirTemp("", "flashpoint-compose-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Dir, cmd.Env = dir, withoutCompose(s.environ())
	cmd.Stdout, cmd.Stderr = w, w
	return cmd.Run()
}

// withoutCompose is env without what steers compose to a project's files.
func withoutCompose(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool { return strings.HasPrefix(kv, "COMPOSE_") })
}

// Up starts the stack and waits for its services to be healthy. After it
// succeeds once it returns at once. After a failure the next call tries
// again, so a reload retries; but a caller that began before the failure is
// told of it, so components starting together try once.
func (s *services) Up(ctx context.Context, began time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.up {
		return nil
	}
	if s.failed.After(began) {
		return s.err
	}
	if err := s.start(ctx); err != nil {
		s.failed, s.err = time.Now(), err
		return err
	}
	s.up, s.upAt = true, time.Now()
	return nil
}

// settling reports whether the stack came up so recently that what it needs
// may not answer yet: compose takes a service without a health check for
// ready once its container runs.
func (s *services) settling() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Since(s.upAt) < settlingFor
}

const settlingFor = 30 * time.Second

// running reports whether the stack is up, as far as is known.
func (s *services) running() bool {
	if !s.mu.TryLock() {
		return false // Up or Stop is at work
	}
	defer s.mu.Unlock()
	return s.up
}

func (s *services) start(ctx context.Context) error {
	s.refreshEnv()
	if s.plan != nil {
		s.log.infof(event.System, "compose: starting project %s", s.project)
		t0 := time.Now()
		args := s.args()
		if s.plan.Override != "" {
			args = append(args, "-f", s.plan.Override)
		}
		err := s.run(ctx, append(args, "up", "-d", "--wait"), false)
		if err != nil && ctx.Err() == nil && s.finished(ctx) {
			// --wait fails when any container exits, even one that has done
			// its work, such as a migration.
			err = nil
		}
		if err != nil {
			s.log.errorf(event.System, "compose: %s: %v", s.project, err)
			return fmt.Errorf("compose project %s: %w", s.project, err)
		}
		s.log.infof(event.System, "compose: %s ready in %s", s.project, event.Seconds(time.Since(t0)))
	}
	if s.attach != nil {
		if err := s.attach(ctx); err != nil {
			s.log.errorf(event.System, "gateway: %v", err)
			return fmt.Errorf("gateway: %w", err)
		}
	}
	return nil
}

// finished waits, after compose has given up, until every service is
// either running well or has exited with success, and reports whether that
// came about.
func (s *services) finished(ctx context.Context) bool {
	oneShot := map[string]bool{}
	for _, n := range s.plan.Names {
		oneShot[n] = !slices.ContainsFunc(s.plan.Services, func(p config.Service) bool { return p.Name == n })
	}
	for deadline := time.Now().Add(5 * time.Minute); ; {
		var out bytes.Buffer
		if err := s.output(ctx, []string{"compose", "-p", s.project, "ps", "--all", "--format", "json"}, &out); err != nil {
			return false
		}
		settled, seen := true, map[string]bool{}
		for _, c := range containers(out.Bytes()) {
			seen[c.Service] = true
			switch state := c.state(); {
			case state == "ready", state == "stopped" && c.ExitCode == 0 && oneShot[c.Service]:
			case state == "starting" && time.Now().Before(deadline):
				settled = false
			default:
				return false
			}
		}
		if len(seen) < len(s.plan.Names) {
			return false // one was never made: its image is missing, say
		}
		if settled {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// Stop stops the stack, keeping its containers and volumes for next time.
func (s *services) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.up = false
	if s.plan == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	s.log.infof(event.System, "compose: stopping project %s", s.project)
	args, byName := s.base()
	if err := s.run(ctx, append(args, "stop"), byName); err != nil {
		s.log.errorf(event.System, "compose: stop %s: %v", s.project, err)
	}
}

// Purge removes the stack's containers and volumes. Always by project name,
// never with the files: compose then removes only what carries this
// project's label, while a file that fixes a volume's name would have it
// remove that volume, which belongs to the project run without flashpoint.
func (s *services) Purge() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.up = false
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	s.log.infof(event.System, "compose: removing project %s and its volumes", s.project)
	if err := s.run(ctx, []string{"compose", "-p", s.project, "down", "--volumes", "--remove-orphans"}, true); err != nil {
		return fmt.Errorf("compose project %s: %w", s.project, err)
	}
	return nil
}

// run runs a compose command, logging what it prints. byName (no compose
// files) runs it from a fresh private empty directory with no COMPOSE_*
// variables: compose looks for a compose file and a .env in its working
// directory, and a file there could declare volumes by name, which down
// --volumes would then delete.
func (s *services) run(ctx context.Context, args []string, byName bool) error {
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		proc.Lines(pr, func(l string) {
			if l = strings.TrimSpace(l); l != "" {
				s.log.line(event.System, event.Output, "compose │ "+l)
			}
		})
	}()
	var err error
	if byName {
		err = s.output(ctx, args, pw)
	} else {
		cmd := exec.CommandContext(ctx, "docker", args...)
		cmd.Dir, cmd.Env = s.root, s.environ()
		cmd.Stdout, cmd.Stderr = pw, pw
		err = cmd.Run()
	}
	pw.Close()
	<-done
	return err
}

// watch keeps the containers' states current until ctx ends. Docker says
// when one changes, so nothing polls.
func (s *services) watch(ctx context.Context) {
	if s.plan == nil {
		return
	}
	changed := make(chan struct{}, 1)
	nudge := func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	args := []string{"events", "--filter", "type=container", "--filter", "label=com.docker.compose.project=" + s.project, "--format", "{{.Action}}"}
	for _, e := range []string{"start", "die", "health_status", "pause", "unpause", "destroy"} {
		args = append(args, "--filter", "event="+e)
	}
	for ctx.Err() == nil {
		// Under the shim, as a component is, so it never outlives us.
		p, err := proc.Start(proc.Spec{Path: "docker", Args: args, Dir: s.root, Env: withoutCompose(s.environ()),
			StopSignal: syscall.SIGTERM, Grace: time.Second, Line: func(string) { nudge() }})
		if err != nil {
			return // no docker; Up has said so
		}
		// What changed before it listened.
		late := time.AfterFunc(time.Second, nudge)
		nudge()
		for listening := true; listening; {
			select {
			case <-ctx.Done():
				late.Stop()
				p.Stop()
				return
			case <-p.Done():
				// Docker stopped, say, and the containers with it. If not,
				// the next look says so.
				listening = false
				s.lost()
			case <-changed:
				s.refresh(ctx)
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
}

// refresh puts each container's state in the status.
func (s *services) refresh(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var out bytes.Buffer
	if err := s.output(ctx, []string{"compose", "-p", s.project, "ps", "--all", "--format", "json"}, &out); err != nil {
		return
	}
	states, health := containerStates(out.Bytes())
	down := false
	s.log.update(func(st *event.Status) {
		for i := range st.Services {
			sv := &st.Services[i]
			switch now := states[sv.Service]; {
			case now != "":
				sv.State = now
			case sv.State != "starting":
				sv.State = "stopped" // it is gone
			}
			switch now := health[sv.Service]; {
			case now != "":
				sv.Health = now
			case sv.Health != "":
				sv.Health = "unhealthy" // it has a check, but is not running
			}
			down = down || sv.State == "stopped"
		}
	})
	if down {
		s.startAgain()
	}
}

// lost marks every container stopped.
func (s *services) lost() {
	s.log.update(func(st *event.Status) {
		for i := range st.Services {
			st.Services[i].State = "stopped"
		}
	})
	s.startAgain()
}

// startAgain has the next Up, which every reload calls, start the stack
// rather than take it for running.
func (s *services) startAgain() {
	// While Up or Stop is at work, what it leaves is right.
	if s.mu.TryLock() {
		s.up = false
		s.mu.Unlock()
	}
}

// container is one of `docker compose ps --format json`.
type container struct {
	Service, State, Health string
	ExitCode               int
}

// state is the container's in flashpoint's words.
func (c container) state() string {
	switch {
	case c.State == "running" && (c.Health == "" || c.Health == "healthy"):
		return "ready"
	case c.State == "running" && c.Health == "starting", c.State == "created":
		return "starting"
	case c.State == "running":
		return "unhealthy"
	case c.State == "paused", c.State == "restarting":
		return c.State
	}
	return "stopped" // exited, dead, removing
}

// containers reads compose's list: an object a line, or from older
// versions an array.
func containers(out []byte) (list []container) {
	if out = bytes.TrimSpace(out); bytes.HasPrefix(out, []byte("[")) {
		json.Unmarshal(out, &list)
		return list
	}
	for _, l := range bytes.Split(out, []byte("\n")) {
		var c container
		if json.Unmarshal(l, &c) == nil {
			list = append(list, c)
		}
	}
	return list
}

// containerStates is each service's state; one with several containers has
// that of the worst. health is what the check of each that has one says.
func containerStates(out []byte) (states, health map[string]string) {
	rank := []string{"", "ready", "starting", "paused", "restarting", "unhealthy", "stopped"}
	states, health = map[string]string{}, map[string]string{}
	for _, c := range containers(out) {
		if now := c.state(); slices.Index(rank, now) > slices.Index(rank, states[c.Service]) {
			states[c.Service] = now
		}
		switch {
		case c.Health == "":
		case c.State != "running":
			health[c.Service] = "unhealthy" // Docker keeps what it last was
		case health[c.Service] == "" || health[c.Service] == "healthy":
			health[c.Service] = c.Health
		}
	}
	return states, health
}

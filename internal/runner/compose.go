package runner

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/danielloader/flashpoint/internal/config"
	"github.com/danielloader/flashpoint/internal/event"
)

// services runs the project's compose stacks. Up starts them once; the API
// waits for it before its first start, so a build overlaps the containers
// starting.
type services struct {
	plan  *config.Plan
	log   *logger
	base  []string // the project's environment, with flashpoint's variables
	root  string
	mu    sync.Mutex
	up    bool
	stack []stack
}

type stack struct {
	project string
	args    []string // -p … -f … for every command
	files   []string
	env     []string
	names   []string
}

// base is the start of a compose command: by project and files, or by
// project alone once the files are gone (a deleted worktree), which compose
// can still stop and remove through its labels. byName says which.
func (st stack) base() (args []string, byName bool) {
	for _, f := range st.files {
		if _, err := os.Stat(f); err != nil {
			return []string{"compose", "-p", st.project}, true
		}
	}
	return slices.Clone(st.args), false
}

func newServices(plan *config.Plan, log *logger, base []string) *services {
	s := &services{plan: plan, log: log, base: base, root: plan.Root}
	vars := envMap(base)
	get := func(k string) string { return vars[k] }
	for _, c := range plan.Compose {
		project := expandEnv([]string{"P=" + c.Project}, get)[0][2:]
		if project == "" {
			project = vars["FLASHPOINT_NAME"]
		}
		args := []string{"compose", "-p", project}
		for _, f := range c.Files {
			args = append(args, "-f", f)
		}
		s.stack = append(s.stack, stack{
			project: project,
			args:    args,
			files:   c.Files,
			env:     append(slices.Clone(base), expandEnv(c.Env, get)...),
			names:   c.Services,
		})
	}
	return s
}

// Up starts every stack and waits for its services to be healthy. After
// it succeeds once it returns at once; after a failure the next call tries
// again, so a reload retries.
func (s *services) Up(ctx context.Context) error {
	if s == nil || len(s.stack) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.up {
		return nil
	}
	for _, st := range s.stack {
		what := "every service"
		if len(st.names) > 0 {
			what = strings.Join(st.names, ", ")
		}
		if err := s.upStack(ctx, st, what); err != nil {
			s.log.errorf(event.System, "compose: %s: %v", st.project, err)
			return fmt.Errorf("compose project %s: %w", st.project, err)
		}
	}
	s.up = true
	return nil
}

func (s *services) upStack(ctx context.Context, st stack, what string) error {
	s.log.infof(event.System, "compose: starting %s in project %s", what, st.project)
	t0 := time.Now()
	args := append(slices.Clone(st.args), "up", "-d", "--wait")
	if err := s.run(ctx, st, append(args, st.names...)); err != nil {
		return err
	}
	s.log.infof(event.System, "compose: %s ready in %s", st.project, event.Seconds(time.Since(t0)))
	return nil
}

// Stop stops the stacks, keeping their containers and volumes for next time.
func (s *services) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, st := range s.stack {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		s.log.infof(event.System, "compose: stopping project %s", st.project)
		args, byName := st.base()
		if err := s.runAs(ctx, st, append(append(args, "stop"), st.names...), byName); err != nil {
			s.log.errorf(event.System, "compose: stop %s: %v", st.project, err)
		}
		cancel()
	}
	s.up = false
}

// Purge removes the stacks' containers and volumes.
func (s *services) Purge() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, st := range s.stack {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		s.log.infof(event.System, "compose: removing project %s and its volumes", st.project)
		args, byName := st.base()
		if err := s.runAs(ctx, st, append(args, "down", "--volumes", "--remove-orphans"), byName); err != nil {
			errs = append(errs, fmt.Errorf("compose project %s: %w", st.project, err))
		}
		cancel()
	}
	s.up = false
	return errors.Join(errs...)
}

func (s *services) run(ctx context.Context, st stack, args []string) error {
	return s.runAs(ctx, st, args, false)
}

// runAs runs a compose command. byName (no compose files) runs it from a
// fresh private empty directory with no COMPOSE_* variables: compose looks
// for a compose file and a .env in its working directory, and a file there
// could declare volumes by name, which down --volumes would then delete.
func (s *services) runAs(ctx context.Context, st stack, args []string, byName bool) error {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Dir = s.root
	cmd.Env = st.env
	if byName {
		dir, err := os.MkdirTemp("", "flashpoint-compose-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		cmd.Dir = dir
		cmd.Env = slices.DeleteFunc(slices.Clone(st.env), func(kv string) bool { return strings.HasPrefix(kv, "COMPOSE_") })
	}
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			if l := strings.TrimSpace(sc.Text()); l != "" {
				s.log.line(event.System, event.Output, "compose │ "+l)
			}
		}
	}()
	err := cmd.Run()
	pw.Close()
	<-done
	return err
}

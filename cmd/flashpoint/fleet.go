package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/danielloader/flashpoint/internal/config"
	"github.com/danielloader/flashpoint/internal/daemon"
	"github.com/danielloader/flashpoint/internal/event"
	"github.com/danielloader/flashpoint/internal/runner"
	"github.com/danielloader/flashpoint/internal/tui"
)

// parse runs fs over args and reports an exit code to return, if any.
func parse(fs *flag.FlagSet, args []string) (int, bool) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK, true
		}
		return exitUsage, true
	}
	return 0, false
}

func connect(stderr io.Writer) (*daemon.Client, string, int) {
	state, err := daemon.StateDir()
	if err != nil {
		return nil, "", fail(stderr, exitError, err)
	}
	c, err := daemon.Connect(state)
	if errors.Is(err, daemon.ErrNoDaemon) {
		return nil, "", fail(stderr, exitNotRunning, fmt.Errorf("%w; flashpoint up starts it", err))
	} else if err != nil {
		return nil, "", fail(stderr, exitError, err)
	}
	return c, state, 0
}

// worktreeFor finds the registered worktree whose root holds dir.
func worktreeFor(c *daemon.Client, dir string) (string, error) {
	root, err := config.FindRoot(dir)
	if err != nil {
		return "", err
	}
	list, err := c.List()
	if err != nil {
		return "", err
	}
	for _, in := range list {
		if in.Root == root {
			return in.Name, nil
		}
	}
	return "", fmt.Errorf("%s is not up; run flashpoint up there", root)
}

// daemonCmd runs the daemon in the foreground, or stops it.
func daemonCmd(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "stop" {
		c, state, code := connect(stderr)
		if c == nil {
			return code
		}
		pid := daemon.Pid(state)
		if err := c.Shutdown(); err != nil {
			return fail(stderr, exitError, err)
		}
		// Return once it has stopped every stack, so a daemon started next
		// does not find them still held.
		if !daemon.WaitExit(pid, 2*time.Minute) {
			return fail(stderr, exitTimeout, fmt.Errorf("the daemon (pid %d) is still stopping", pid))
		}
		fmt.Fprintln(stdout, "daemon stopped")
		return exitOK
	}
	fs := flag.NewFlagSet("flashpoint daemon", flag.ContinueOnError)
	fs.SetOutput(stderr)
	builds := fs.Int("builds", envInt("FLASHPOINT_BUILD_SLOTS", 2), "how many builds may run at once across all worktrees ($FLASHPOINT_BUILD_SLOTS)")
	tests := fs.Int("tests", envInt("FLASHPOINT_TEST_SLOTS", 2), "how many flashpoint test runs may run at once across all worktrees ($FLASHPOINT_TEST_SLOTS)")
	routerPort := fs.Int("router-port", envIntOrZero("FLASHPOINT_ROUTER_PORT", 8000), "the gateway's port: <name>.localhost:<port> reaches each worktree; 0 runs no gateway ($FLASHPOINT_ROUTER_PORT)")
	pgPort := fs.Int("postgres-port", envInt("FLASHPOINT_POSTGRES_PORT", 5432), "the port every worktree's Postgres shares on the gateway; if taken, 15432 or 25432 ($FLASHPOINT_POSTGRES_PORT)")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: flashpoint daemon [--builds 2] [--tests 2] [--router-port 8000]   run the daemon in the foreground\n       flashpoint daemon stop                                           stop it and every stack it runs\n\n")
		fs.PrintDefaults()
	}
	if code, done := parse(fs, args); done {
		return code
	}
	state, err := daemon.StateDir()
	if err != nil {
		return fail(stderr, exitError, err)
	}
	// Several agents may start the first daemon at once. The lock is held
	// until this process ends, so only one gets past here.
	unlock, err := daemon.LockState(state, 2*time.Minute)
	if err != nil {
		return fail(stderr, exitError, err)
	}
	defer unlock()
	// A daemon that has closed its socket may still be stopping its stacks.
	if pid := daemon.Pid(state); pid > 0 && pid != os.Getpid() {
		fmt.Fprintf(stderr, "waiting for the previous daemon (pid %d) to stop\n", pid)
		if !daemon.WaitExit(pid, 2*time.Minute) {
			return fail(stderr, exitError, fmt.Errorf("the previous daemon (pid %d) is still running", pid))
		}
	}
	ln, err := daemon.Listen(state)
	if err != nil {
		return fail(stderr, exitError, err)
	}
	sock := ln.Addr().String()
	defer os.Remove(sock)
	if err := daemon.WritePid(state); err != nil {
		return fail(stderr, exitError, err)
	}
	defer daemon.RemovePid(state)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	fmt.Fprintf(stderr, "flashpoint daemon %s listening on %s (pid %d)\n", versionString(), sock, os.Getpid())
	checkEvery, _ := time.ParseDuration(os.Getenv("FLASHPOINT_WORKTREE_CHECK")) // tests shorten it
	d := daemon.New(daemon.Options{StateDir: state, Builds: *builds, Tests: *tests, RouterPort: *routerPort, PostgresPort: *pgPort, GatewayProject: os.Getenv("FLASHPOINT_GATEWAY_PROJECT"), Log: stderr, CheckEvery: checkEvery,
		Build: daemon.BuildInfo{Version: versionString(), Binary: daemon.BinaryID()}})
	if err := d.Serve(ctx, ln); err != nil {
		return fail(stderr, exitError, err)
	}
	return exitOK
}

// up registers this worktree with the daemon, starting the daemon if need
// be, and starts its stack.
func up(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("flashpoint up", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("C", ".", "the project, as for flashpoint")
	name := fs.String("name", "", "the worktree's name in URLs and the dashboard (default: its directory's name)")
	wait := fs.Bool("wait", false, "wait for the first build: exit 0 once the API is ready, 1 if it fails")
	timeout := fs.Duration("timeout", 2*time.Minute, "give up waiting after this long (exit 124)")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: flashpoint up [--name n] [--wait] [--timeout 2m] [-C dir]\n\n")
		fs.PrintDefaults()
	}
	if code, done := parse(fs, args); done {
		return code
	}
	root, err := config.FindRoot(*dir)
	if err != nil {
		return fail(stderr, exitError, err)
	}
	state, err := daemon.StateDir()
	if err != nil {
		return fail(stderr, exitError, err)
	}
	exe, err := os.Executable()
	if err != nil {
		return fail(stderr, exitError, err)
	}
	c, err := daemon.Ensure(state, exe)
	if err != nil {
		return fail(stderr, exitError, err)
	}
	warnStale(c, stderr)
	// Only what tools need passes from this shell (PATH, Go's and Node's
	// settings); the stack's values come from its env files and config.
	in, err := c.Up(daemon.UpRequest{Root: root, Name: *name, Env: config.Passthrough(os.Environ())})
	var ae *daemon.APIError
	switch {
	case errors.As(err, &ae) && ae.Code == "port":
		return fail(stderr, exitPort, err)
	case errors.As(err, &ae) && (ae.Code == "config" || ae.Code == "name"):
		return fail(stderr, exitUsage, err)
	case err != nil:
		return fail(stderr, exitError, err)
	}
	fmt.Fprintf(stdout, "%s ▸ api %s", in.Name, in.Status.API.URL)
	if in.Status.Web != nil {
		fmt.Fprintf(stdout, " · web %s", in.Status.Web.URL)
	}
	fmt.Fprintln(stdout)
	if !*wait {
		return exitOK
	}
	deadline := time.Now().Add(*timeout)
	building := false
	for time.Now().Before(deadline) {
		in, err := c.Get(in.Name)
		if err != nil {
			return fail(stderr, exitError, err)
		}
		switch s := in.Status.API; s.State {
		case "building", "queued", "starting":
			building = true
		case "ready":
			fmt.Fprintf(stdout, "%s ▸ ready\n", in.Name)
			return exitOK
		case "build failed", "crashed":
			return fail(stderr, exitError, fmt.Errorf("%s: %s: %s", in.Name, s.State, s.Detail))
		case "offline":
			if building && s.Detail != "" {
				return fail(stderr, exitError, fmt.Errorf("%s: %s", in.Name, s.Detail))
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fail(stderr, exitTimeout, fmt.Errorf("%s did not become ready within %s", in.Name, *timeout))
}

// down stops worktrees' stacks and unregisters them.
func down(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("flashpoint down", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("C", ".", "the project, as for flashpoint")
	all := fs.Bool("all", false, "every worktree")
	purge := fs.Bool("purge", false, "also remove the worktree's compose containers and volumes (its database's data)")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: flashpoint down [name...] [--all] [--purge] [-C dir]\n\n")
		fs.PrintDefaults()
	}
	if code, done := parse(fs, args); done {
		return code
	}
	c, _, code := connect(stderr)
	if c == nil {
		return code
	}
	names := fs.Args()
	switch {
	case *all:
		list, err := c.List()
		if err != nil {
			return fail(stderr, exitError, err)
		}
		names = names[:0]
		for _, in := range list {
			names = append(names, in.Name)
		}
	case len(names) == 0:
		n, err := worktreeFor(c, *dir)
		if err != nil {
			return fail(stderr, exitNotRunning, err)
		}
		names = []string{n}
	}
	rc := exitOK
	for _, n := range names {
		if err := c.Down(n, *purge); err != nil {
			fmt.Fprintf(stderr, "flashpoint: %s: %v\n", n, err)
			rc = exitError
			continue
		}
		if *purge {
			fmt.Fprintf(stdout, "%s ▸ down, containers and volumes removed\n", n)
		} else {
			fmt.Fprintf(stdout, "%s ▸ down\n", n)
		}
	}
	return rc
}

// ls lists the daemon's worktrees.
func ls(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("flashpoint ls", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print the list as JSON")
	if code, done := parse(fs, args); done {
		return code
	}
	c, _, code := connect(stderr)
	if c == nil {
		return code
	}
	list, err := c.List()
	if err != nil {
		return fail(stderr, exitError, err)
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		enc.Encode(list)
		return exitOK
	}
	defer func() {
		if q, err := c.Tests(); err == nil && len(q.Running)+len(q.Waiting) > 0 {
			fmt.Fprintln(stdout, "\n"+queueLine(q, -1))
		}
	}()
	if len(list) == 0 {
		fmt.Fprintln(stdout, "no worktrees are up")
		return exitOK
	}
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tAPI\tWEB\tHTTP\tLAST BUILD\tAPI URL\tWEB URL\tSERVICES\tROOT")
	for _, in := range list {
		web, webURL := "-", "-"
		if in.Status.Web != nil {
			web, webURL = in.Status.Web.State, in.Status.Web.URL
		}
		build := "-"
		if in.Status.API.BuildMs > 0 {
			build = event.Seconds(time.Duration(in.Status.API.BuildMs) * time.Millisecond)
		}
		capture := in.Status.HTTP
		if capture == "" {
			capture = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", in.Name, in.Status.API.State, web, capture, build, in.Status.API.URL, webURL, serviceNames(in), in.Root)
	}
	tw.Flush()
	return exitOK
}

// followLogs prints events from the daemon: every worktree's, or one's.
func followLogs(stream, dir string, all, follow bool, n int, stdout, stderr io.Writer) int {
	c, _, code := connect(stderr)
	if c == nil {
		return code
	}
	wt := ""
	if !all {
		name, err := worktreeFor(c, dir)
		if err != nil {
			return fail(stderr, exitNotRunning, err)
		}
		wt = name
	}
	var want func(event.Source) bool
	switch stream {
	case "api":
		want = func(s event.Source) bool { return s == event.API }
	case "web":
		want = func(s event.Source) bool { return s == event.Web }
	case "flashpoint":
		want = func(s event.Source) bool { return s == event.System }
	case "all", "":
		want = func(event.Source) bool { return true }
	default:
		return fail(stderr, exitUsage, fmt.Errorf("unknown stream %q; use api, web, flashpoint or all", stream))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	events, err := c.Events(ctx, wt, n, follow)
	if err != nil {
		return fail(stderr, exitError, err)
	}
	color := isTerminal(os.Stdout) && os.Getenv("NO_COLOR") == ""
	width := 0
	for e := range events {
		switch {
		case e.Dropped > 0:
			fmt.Fprintf(stdout, "%s … %d events dropped (this reader fell behind)\n", e.Worktree, e.Dropped)
		case e.Gone && e.Reason != "":
			fmt.Fprintf(stdout, "%s ▸ down: %s\n", e.Worktree, e.Reason)
		case e.Gone:
			fmt.Fprintf(stdout, "%s ▸ down\n", e.Worktree)
		case e.Line != nil && e.Line.Kind != event.Marker && want(e.Line.Source):
			width = max(width, len(e.Worktree))
			sep := "▸"
			if e.Line.Kind == event.Output {
				sep = "│"
			}
			text := e.Line.Text
			if !color {
				text = ansi.Strip(text)
			}
			label := e.Line.Source.String()
			if all {
				label = fmt.Sprintf("%-*s %s", width, e.Worktree, label)
			}
			fmt.Fprintf(stdout, "%s %s %s\n", label, sep, text)
		}
	}
	return exitOK
}

// dash shows the dashboard for every worktree the daemon runs.
func dash(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("flashpoint dash", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: flashpoint dash [name]   (q detaches; stacks keep running)\n")
	}
	if code, done := parse(fs, args); done {
		return code
	}
	if !tui.Supported(os.Stdin, os.Stdout) {
		return fail(stderr, exitUsage, errors.New("dash needs a terminal; use flashpoint ls and flashpoint logs --all -f instead"))
	}
	c, _, code := connect(stderr)
	if c == nil {
		return code
	}
	if err := tui.RunDash(context.Background(), c, versionString(), fs.Arg(0)); err != nil {
		return fail(stderr, exitError, err)
	}
	return exitOK
}

// portList is "postgres:41002 rustfs:41003", or "-".
// serviceNames are the worktree's other servers; flashpoint status in the
// worktree gives their addresses, which are too long for a table.
func serviceNames(in daemon.Info) string {
	var out []string
	for _, s := range in.Status.Services {
		out = append(out, s.Name)
	}
	if len(out) == 0 {
		return "-"
	}
	return strings.Join(out, " ")
}

// envIntOrZero is envInt that also accepts 0, to turn something off.
func envIntOrZero(name string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n >= 0 {
		return n
	}
	return def
}

func envInt(name string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n > 0 {
		return n
	}
	return def
}

func since(t time.Time) string { return time.Since(t).Round(time.Second).String() }

// queueLine describes the test queue; position, when not -1, is the
// caller's place in it.
func queueLine(q daemon.TestQueue, position int) string {
	var run, wait []string
	for _, h := range q.Running {
		run = append(run, h.Worktree+" "+since(h.Since))
	}
	for i, h := range q.Waiting {
		wait = append(wait, fmt.Sprintf("#%d %s %s", i+1, h.Worktree, since(h.Since)))
	}
	s := fmt.Sprintf("tests (%d slots) ▸ running: %s", q.Slots, orNone(run))
	if position > 0 {
		return fmt.Sprintf("test queued: position %d of %d · running: %s", position, len(q.Waiting), orNone(run))
	}
	return s + " · queued: " + orNone(wait)
}

func orNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}

// testCmd runs the project's tests while holding one of the daemon's test
// slots, saying where it is in the queue while it waits.
func testCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("flashpoint test", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("C", ".", "the project, as for flashpoint")
	queue := fs.Bool("queue", false, "show the test queue and exit")
	asJSON := fs.Bool("json", false, "with --queue, print it as JSON")
	noPrepare := fs.Bool("no-prepare", false, "skip [test] prepare, as a command after -- does")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: flashpoint test [--no-prepare] [-C dir] [-- command...]\n       flashpoint test --queue [--json]\n\n"+
			"Runs [test] command (or the command after --) once one of the daemon's test slots is free.\n"+
			"[test] prepare runs first, but not before a command after --, which it was not written for.\n"+
			"Queue updates go to stderr; the exit code is the tests'.\n\n")
		fs.PrintDefaults()
	}
	if code, done := parse(fs, args); done {
		return code
	}
	state, err := daemon.StateDir()
	if err != nil {
		return fail(stderr, exitError, err)
	}
	exe, err := os.Executable()
	if err != nil {
		return fail(stderr, exitError, err)
	}
	c, err := daemon.Ensure(state, exe)
	if err != nil {
		return fail(stderr, exitError, err)
	}
	if *queue {
		q, err := c.Tests()
		if err != nil {
			return fail(stderr, exitError, err)
		}
		if *asJSON {
			json.NewEncoder(stdout).Encode(q)
		} else {
			fmt.Fprintln(stdout, queueLine(q, -1))
		}
		return exitOK
	}

	root, err := config.FindRoot(*dir)
	if err != nil {
		return fail(stderr, exitError, err)
	}
	f, err := config.Load(root)
	if err != nil {
		return fail(stderr, exitUsage, err)
	}
	argv := fs.Args()
	if len(argv) == 0 {
		if strings.TrimSpace(f.Test.Command) == "" {
			return fail(stderr, exitUsage, errors.New("no test command: set [test] command in flashpoint.toml, or pass one after --"))
		}
		argv = []string{"sh", "-c", f.Test.Command}
	} else {
		*noPrepare = true
	}
	name := config.Name(root)
	if n, err := worktreeFor(c, root); err == nil {
		name = n
	}
	env := append(os.Environ(), "FLASHPOINT_NAME="+name)
	keys := slices.Sorted(maps.Keys(f.Test.Env))
	var extra []string
	for _, k := range keys {
		extra = append(extra, k+"="+f.Test.Env[k])
	}
	// Against the environment the tests get, which has FLASHPOINT_NAME.
	vars := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		vars[k] = v
	}
	env = append(env, runner.ExpandEnv(extra, func(k string) string { return vars[k] })...)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	note := func(format string, a ...any) { fmt.Fprintf(stderr, "flashpoint ▸ "+format+"\n", a...) }

	if p := strings.TrimSpace(f.Test.Prepare); p != "" && !*noPrepare {
		note("preparing (no slot needed): %s", p)
		if code := runIn(ctx, root, env, []string{"sh", "-c", p}, stdout, stderr); code != 0 {
			return fail(stderr, code, fmt.Errorf("prepare failed (exit %d); not queueing", code))
		}
	}

	lease, cancel := context.WithCancel(ctx)
	defer cancel()
	updates, err := c.Lease(lease, name)
	if err != nil {
		return fail(stderr, exitError, err)
	}
	queued := time.Now()
	lastPos, lastNote := 0, time.Time{}
	granted := false
	for u := range updates {
		if u.State == "running" {
			granted = true
			break
		}
		if u.Position != lastPos || time.Since(lastNote) >= 30*time.Second {
			note("%s · waited %s", queueLine(u.Queue, u.Position), since(queued))
			lastPos, lastNote = u.Position, time.Now()
		}
	}
	if !granted {
		if ctx.Err() != nil {
			return fail(stderr, 130, errors.New("cancelled while queued"))
		}
		return fail(stderr, exitError, errors.New("lost the daemon while queued"))
	}
	if time.Since(queued) > time.Second {
		note("test slot granted after %s; running %s", since(queued), strings.Join(argv, " "))
	} else {
		note("test slot granted; running %s", strings.Join(argv, " "))
	}
	t0 := time.Now()
	code := runIn(ctx, root, env, argv, stdout, stderr)
	cancel() // frees the slot
	if code == 0 {
		note("tests passed in %s", since(t0))
	} else {
		note("tests failed in %s (exit %d)", since(t0), code)
	}
	return code
}

// runIn runs argv in dir with the terminal's streams, passing ctx's end on
// as SIGTERM, and returns its exit code.
func runIn(ctx context.Context, dir string, env, argv []string, stdout, stderr io.Writer) int {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = dir, env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, stdout, stderr
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(stderr, "flashpoint: %v\n", err)
		return exitError
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			cmd.Process.Signal(syscall.SIGTERM)
		case <-done:
		}
	}()
	err := cmd.Wait()
	close(done)
	if err == nil {
		return 0
	}
	if code := cmd.ProcessState.ExitCode(); code > 0 {
		return code
	}
	return exitError
}

// warnStale says so when the daemon runs another build than this one: it
// keeps its binary until it stops, so an upgrade needs a restart.
func warnStale(c *daemon.Client, stderr io.Writer) {
	b, err := c.Build()
	mine := daemon.BinaryID()
	var ae *daemon.APIError
	if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
		// Older than GET /build, so certainly another build.
		fmt.Fprintf(stderr, "flashpoint ▸ the daemon runs an older build than this one (%s, %s); "+
			"flashpoint daemon stop, then flashpoint up, switches to this one\n", versionString(), mine)
		return
	}
	if err != nil || b.Binary == "" || mine == "" || b.Binary == mine {
		return
	}
	fmt.Fprintf(stderr, "flashpoint ▸ the daemon runs another build (%s, %s) than this one (%s, %s); "+
		"flashpoint daemon stop, then flashpoint up, switches to this one\n", b.Version, b.Binary, versionString(), mine)
}

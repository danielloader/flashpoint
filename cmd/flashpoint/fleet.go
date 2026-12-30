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
	"golang.org/x/sys/unix"

	"github.com/danielloader/flashpoint/internal/config"
	"github.com/danielloader/flashpoint/internal/daemon"
	"github.com/danielloader/flashpoint/internal/event"
	"github.com/danielloader/flashpoint/internal/gitstate"
	"github.com/danielloader/flashpoint/internal/pull"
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

// notRunning reports that root's stack does not run: err, or that it is
// suspended.
func notRunning(stderr io.Writer, err error, root string) int {
	if state, serr := daemon.StateDir(); serr == nil {
		if c, cerr := daemon.Connect(state); cerr == nil {
			list, _ := c.List()
			for _, in := range list {
				if in.Root == root && in.Status.State == "suspended" {
					return fail(stderr, exitNotRunning, fmt.Errorf("%s is suspended; flashpoint up resumes it", in.Name))
				}
			}
		}
	}
	return fail(stderr, exitNotRunning, fmt.Errorf("%w (%s)", err, root))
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
		if !daemon.WaitExit(pid, daemon.LockWait) {
			return fail(stderr, exitTimeout, fmt.Errorf("the daemon (pid %d) is still stopping", pid))
		}
		fmt.Fprintln(stdout, "daemon stopped")
		return exitOK
	}
	fs := flag.NewFlagSet("flashpoint daemon", flag.ContinueOnError)
	fs.SetOutput(stderr)
	builds := fs.Int("builds", envInt("FLASHPOINT_BUILD_SLOTS", 2), "how many builds may run at once across all worktrees ($FLASHPOINT_BUILD_SLOTS)")
	queues, qerr := parseLimits(os.Getenv("FLASHPOINT_QUEUES"))
	fs.Func("queue", "keyword=n: how many commands of a queue may run at once on this machine, whatever its projects say; repeat it for others ($FLASHPOINT_QUEUES, as test=2,e2e=1)", func(s string) error {
		more, err := parseLimits(s)
		maps.Copy(queues, more)
		return err
	})
	routerPort := fs.Int("port", envIntOrZero("FLASHPOINT_PORT", 80), "the port every worktree's addresses are on; 0 gives none, only localhost ports ($FLASHPOINT_PORT)")
	pgPort := fs.Int("postgres-port", envInt("FLASHPOINT_POSTGRES_PORT", 5432), "the port every worktree's Postgres shares ($FLASHPOINT_POSTGRES_PORT)")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: flashpoint daemon [--builds 2] [--queue test=2] [--port 80] [--postgres-port 5432]\n       flashpoint daemon stop\n\nRuns the daemon in the foreground, or stops it and every stack it runs. flashpoint up starts one by itself.\n\n")
		fs.PrintDefaults()
	}
	if code, done := parse(fs, args); done {
		return code
	}
	if qerr != nil {
		return fail(stderr, exitUsage, fmt.Errorf("FLASHPOINT_QUEUES: %w", qerr))
	}
	state, err := daemon.StateDir()
	if err != nil {
		return fail(stderr, exitError, err)
	}
	// Several agents may start the first daemon at once. The lock is held
	// until this process ends, so only one gets past here.
	unlock, err := daemon.LockState(state, daemon.LockWait)
	if err != nil {
		return fail(stderr, exitError, err)
	}
	defer unlock()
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
	d := daemon.New(daemon.Options{StateDir: state, Builds: *builds, Queues: queues, RouterPort: *routerPort, PostgresPort: *pgPort, GatewayProject: os.Getenv("FLASHPOINT_GATEWAY_PROJECT"), Log: stderr, CheckEvery: checkEvery, Ports: envPorts(),
		Build: daemon.BuildInfo{Version: versionString(), Binary: daemon.BinaryID()}})
	if err := d.Serve(ctx, ln); err != nil {
		return fail(stderr, exitError, err)
	}
	return exitOK
}

// up registers this worktree with the daemon, starting the daemon if need
// be, and starts its stack.
func up(args []string, stdout, stderr io.Writer) int { return bring(args, false, stdout, stderr) }

// bring is up; with attach, a stack that runs stays as it is, even if this
// shell's environment differs from the one it was started from.
func bring(args []string, attach bool, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("flashpoint up", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("C", ".", "the project")
	name := fs.String("name", "", "the worktree's name, in every address (default: its directory's name)")
	wait := fs.Bool("wait", false, "wait: exit 0 once every component is ready, 1 if one fails")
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
	type answer struct {
		in  daemon.Info
		err error
	}
	answered := make(chan answer, 1)
	began := time.Now()
	go func() {
		in, err := c.Up(daemon.UpRequest{Root: root, Name: *name, Env: config.Passthrough(os.Environ()), Attach: attach, Wait: *wait})
		answered <- answer{in, err}
	}()
	var limit <-chan time.Time
	if *wait {
		limit = time.After(*timeout)
	}
	var in daemon.Info
	select {
	case a := <-answered:
		in, err = a.in, a.err
	case <-limit:
		return fail(stderr, exitTimeout, fmt.Errorf("the containers did not start within %s; flashpoint logs flashpoint says what they wait for", *timeout))
	}
	var ae *daemon.APIError
	switch {
	case errors.As(err, &ae) && ae.Code == "port":
		return fail(stderr, exitPort, err)
	case errors.As(err, &ae) && (ae.Code == "config" || ae.Code == "name"):
		return fail(stderr, exitUsage, err)
	case err != nil:
		return fail(stderr, exitError, err)
	}
	if len(in.Changed) > 0 {
		fmt.Fprintf(stderr, "%s ▸ restarting it all: this shell's %s differ from what it ran with\n", in.Name, strings.Join(in.Changed, ", "))
	}
	fmt.Fprintf(stdout, "%s ▸ %s\n", in.Name, orElse(in.URL, "up"))
	for _, c := range in.Status.Components {
		if c.URL != "" {
			fmt.Fprintf(stdout, "  %-12s %s\n", c.Name, c.URL)
		}
	}
	if !*wait {
		return exitOK
	}
	for deadline := began.Add(*timeout); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		in, err := c.Get(in.Name)
		if err != nil {
			return fail(stderr, exitError, err)
		}
		if in.Status.State == "ready" && !slices.ContainsFunc(in.Status.Services, func(s event.Service) bool { return s.State != "ready" }) {
			fmt.Fprintf(stdout, "%s ▸ ready\n", in.Name)
			return exitOK
		}
		for _, c := range in.Status.Components {
			if c.State == "build failed" || c.State == "crashed" || c.State == "offline" {
				return fail(stderr, exitError, fmt.Errorf("%s: %s: %s", c.Name, c.State, c.Detail))
			}
		}
	}
	return fail(stderr, exitTimeout, fmt.Errorf("%s did not become ready within %s; flashpoint status says what it waits for", in.Name, *timeout))
}

// gitText is the work a worktree has not committed or pushed.
func gitText(g *gitstate.State) string {
	if g == nil {
		return "-"
	}
	var out []string
	if g.Changed > 0 {
		out = append(out, fmt.Sprintf("%d uncommitted", g.Changed))
	}
	if g.Unpushed > 0 {
		out = append(out, fmt.Sprintf("%d not pushed", g.Unpushed))
	}
	if g.Counted {
		return orElse(strings.Join(out, ", "), "pushed")
	}
	return orElse(strings.Join(out, ", "), "committed") // no remote, or not known
}

// pullText is a branch's pull request, as "#12 open, checks failing".
func pullText(p *pull.Request) string {
	if p == nil {
		return "-"
	}
	s := fmt.Sprintf("#%d %s", p.Number, p.State)
	if p.Checks != "" {
		s += ", checks " + p.Checks
	}
	return s
}

func orElse(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// down stops worktrees' stacks and unregisters them.
func down(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("flashpoint down", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("C", ".", "the project")
	all := fs.Bool("all", false, "every worktree")
	purge := fs.Bool("purge", false, "also remove the worktree's compose containers and volumes (its database's data)")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: flashpoint down [name...] [--all] [--purge] [-C dir]\n\n")
		fs.PrintDefaults()
	}
	names, code, done := words(fs, args)
	if done {
		return code
	}
	c, _, code := connect(stderr)
	if c == nil {
		return code
	}
	names, code = chosen(c, names, *all, *dir, stderr)
	rc := code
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

// suspend stops worktrees' stacks and keeps them registered.
func suspend(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("flashpoint suspend", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("C", ".", "the project")
	all := fs.Bool("all", false, "every worktree")
	fs.Usage = func() {
		fmt.Fprint(stderr, `Usage: flashpoint suspend [name...] [--all] [-C dir]

Stops the worktree's processes and containers until the next flashpoint up. It keeps its
name, addresses, ports and data, and git still refuses to remove it.

`)
		fs.PrintDefaults()
	}
	names, code, done := words(fs, args)
	if done {
		return code
	}
	c, _, code := connect(stderr)
	if c == nil {
		return code
	}
	warnStale(c, stderr)
	names, code = chosen(c, names, *all, *dir, stderr)
	rc := code
	for _, n := range names {
		if err := c.Suspend(n); err != nil {
			fmt.Fprintf(stderr, "flashpoint: %s: %v\n", n, err)
			rc = exitError
			continue
		}
		fmt.Fprintf(stdout, "%s ▸ %s\n", n, daemon.Suspended)
	}
	return rc
}

// chosen is the worktrees a command is for: those named, every one, or the
// one at dir. Without any, code is what to exit with.
func chosen(c *daemon.Client, names []string, all bool, dir string, stderr io.Writer) (_ []string, code int) {
	switch {
	case all:
		list, err := c.List()
		if err != nil {
			return nil, fail(stderr, exitError, err)
		}
		names = nil
		for _, in := range list {
			names = append(names, in.Name)
		}
	case len(names) == 0:
		n, err := worktreeFor(c, dir)
		if err != nil {
			return nil, fail(stderr, exitNotRunning, err)
		}
		names = []string{n}
	}
	return names, exitOK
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
		if all, err := c.Queues(); err == nil && len(all.Queues) > 0 {
			fmt.Fprintln(stdout)
			for _, q := range all.Queues {
				fmt.Fprintln(stdout, queueLine(q, -1))
			}
		}
	}()
	if len(list) == 0 {
		fmt.Fprintln(stdout, "no worktrees are up")
		return exitOK
	}
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSTATE\tCOMPONENTS\tCONTAINERS\tGIT\tPR\tHTTP\tADDRESS\tROOT")
	for _, in := range list {
		var comps, svcs []string
		for _, c := range in.Status.Components {
			if c.State == "ready" {
				comps = append(comps, c.Name)
			} else {
				comps = append(comps, c.Name+" ("+c.State+")")
			}
		}
		for _, s := range in.Status.Services {
			if s.State == "ready" {
				svcs = append(svcs, s.Name)
			} else {
				svcs = append(svcs, s.Name+" ("+s.State+")")
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", in.Name, in.Status.State, orElse(strings.Join(comps, " "), "-"),
			orElse(strings.Join(svcs, " "), "-"), gitText(in.Git), pullText(in.Pull), orElse(in.Status.HTTP, "-"), orElse(in.URL, "-"), in.Root)
	}
	tw.Flush()
	for _, in := range list {
		if in.Problem != "" {
			fmt.Fprintf(stdout, "\n%s is registered but not running: %s\n", in.Name, in.Problem)
		}
	}
	return exitOK
}

// followLogs prints every worktree's lines from the daemon, of one source
// or of all.
func followLogs(stream string, n int, follow bool, stdout, stderr io.Writer) int {
	c, _, code := connect(stderr)
	if c == nil {
		return code
	}
	if stream == "all" {
		stream = ""
	}
	if n == 0 {
		n = -1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	events, err := c.Lines(ctx, stream, n, follow)
	if err != nil {
		return fail(stderr, exitError, err)
	}
	color := isTerminal(os.Stdout) && os.Getenv("NO_COLOR") == ""
	wide, srcWide := 0, 0
	for e := range events {
		switch {
		case e.Dropped > 0:
			fmt.Fprintf(stdout, "%s … %d events dropped (this reader fell behind)\n", e.Worktree, e.Dropped)
		case e.Gone && e.Reason == daemon.Suspended:
			fmt.Fprintf(stdout, "%s ▸ %s\n", e.Worktree, e.Reason)
		case e.Gone && e.Reason != "":
			fmt.Fprintf(stdout, "%s ▸ down: %s\n", e.Worktree, e.Reason)
		case e.Gone:
			fmt.Fprintf(stdout, "%s ▸ down\n", e.Worktree)
		case e.Line != nil && e.Line.Kind != event.Marker && (stream == "" || string(e.Line.Source) == stream):
			wide, srcWide = max(wide, len(e.Worktree)), max(srcWide, len(e.Line.Source))
			sep := "▸"
			if e.Line.Kind == event.Output {
				sep = "│"
			}
			text := e.Line.Text
			if !color {
				text = ansi.Strip(text)
			}
			fmt.Fprintf(stdout, "%-*s %-*s %s %s\n", wide, e.Worktree, srcWide, e.Line.Source, sep, text)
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

// parseLimits reads "test=2,e2e=1".
func parseLimits(s string) (map[string]int, error) {
	out := map[string]int{}
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' }) {
		k, v, _ := strings.Cut(part, "=")
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || !config.QueueKey.MatchString(k) {
			return out, fmt.Errorf("%q is not a queue and how many it may run at once, such as test=2", part)
		}
		out[k] = n
	}
	return out, nil
}

// envPorts is the range that worktrees' own ports come from, which tests set
// so that they take none from a real daemon here; zero is the default one.
func envPorts() (r [2]int) {
	fmt.Sscanf(os.Getenv("FLASHPOINT_PORTS"), "%d-%d", &r[0], &r[1])
	return r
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

// queueLine describes a queue; position, when not -1, is the caller's place
// in it.
func queueLine(q daemon.Queue, position int) string {
	var run, wait []string
	for _, h := range q.Running {
		run = append(run, h.Worktree+" "+since(h.Since))
	}
	for i, h := range q.Waiting {
		wait = append(wait, fmt.Sprintf("#%d %s %s", i+1, h.Worktree, since(h.Since)))
	}
	if position > 0 {
		return fmt.Sprintf("%s queued: position %d of %d · running: %s", q.Key, position, len(q.Waiting), orNone(run))
	}
	return fmt.Sprintf("%s (%d at once) ▸ running: %s · queued: %s", q.Key, q.Max, orNone(run), orNone(wait))
}

// printQueues lists the queues, or the one of key.
func printQueues(c *daemon.Client, key string, asJSON bool, stdout, stderr io.Writer) int {
	all, err := c.Queues()
	if err != nil {
		return fail(stderr, exitError, err)
	}
	if key != "" {
		all.Queues = slices.DeleteFunc(all.Queues, func(q daemon.Queue) bool { return q.Key != key })
		all.Recent = slices.DeleteFunc(all.Recent, func(r daemon.Run) bool { return r.Key != key })
	}
	if asJSON {
		json.NewEncoder(stdout).Encode(all)
		return exitOK
	}
	for _, q := range all.Queues {
		fmt.Fprintln(stdout, queueLine(q, -1))
	}
	if len(all.Queues) == 0 {
		fmt.Fprintln(stdout, "nothing runs or waits in a queue")
	}
	if len(all.Recent) == 0 {
		return exitOK
	}
	const shown = 15
	fmt.Fprintln(stdout)
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "QUEUE\tWORKTREE\tWAITED\tRAN\tRESULT\tENDED")
	for _, r := range all.Recent[max(0, len(all.Recent)-shown):] {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", r.Key, r.Worktree, event.Seconds(r.Waited()), event.Seconds(r.Ran()), r.Result(), event.Ago(time.Since(r.Ended())))
	}
	tw.Flush()
	return exitOK
}

func orNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}

// slotsHeld names, for what runs in a queue's slot, the keywords it has one
// for.
const slotsHeld = "FLASHPOINT_QUEUE_HELD"

// holds reports whether this runs inside a run that has a slot of key:
// waiting for another could wait for itself.
func holds(key string) bool { return slices.Contains(strings.Split(os.Getenv(slotsHeld), ","), key) }

// testCmd runs the project's tests while holding one of the daemon's test
// slots, saying where it is in the queue while it waits.
func testCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("flashpoint test", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("C", ".", "the project")
	queue := fs.Bool("queue", false, "show the test queue and exit")
	asJSON := fs.Bool("json", false, "with --queue, print it as JSON")
	noBuild := fs.Bool("no-build", false, "skip the build under [test], as a command after -- does")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: flashpoint test [--no-build] [-C dir] [-- command...]\n       flashpoint test --queue [--json]\n\n"+
			"Runs run under [test] (or the command after --) once one of the daemon's test slots is free.\n"+
			"Its build runs first, without a slot, but not before a command after --.\n"+
			"Queue updates go to stderr; the exit code is the tests'.\n\n")
		fs.PrintDefaults()
	}
	if code, done := parse(fs, args); done {
		return code
	}
	if holds(daemon.TestKey) && !*queue {
		// As in a task that both people and flashpoint test start.
		if fs.NArg() == 0 {
			return fail(stderr, exitUsage, errors.New("flashpoint test runs the run command of [test], which must not call it without a command of its own"))
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		root, err := config.FindRoot(*dir) // as below
		if err != nil {
			return fail(stderr, exitError, err)
		}
		return runIn(ctx, root, os.Environ(), fs.Args(), stdout, stderr)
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
		return printQueues(c, daemon.TestKey, *asJSON, stdout, stderr)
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
		if strings.TrimSpace(f.Test.Run) == "" {
			return fail(stderr, exitUsage, errors.New("no tests to run: set run under [test] in flashpoint.toml, or pass one after --"))
		}
		argv = []string{"sh", "-c", f.Test.Run}
	} else {
		*noBuild = true
	}
	name := config.Name(root)
	if n, err := worktreeFor(c, root); err == nil {
		name = n
	}
	env := append(os.Environ(), "WORKTREE="+name)
	keys := slices.Sorted(maps.Keys(f.Test.Env))
	var extra []string
	for _, k := range keys {
		extra = append(extra, k+"="+f.Test.Env[k])
	}
	// Against the environment the tests get, which has WORKTREE.
	vars := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		vars[k] = v
	}
	env = append(env, runner.ExpandEnv(extra, nil, func(k string) string { return vars[k] })...)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	note := func(format string, a ...any) { fmt.Fprintf(stderr, "flashpoint ▸ "+format+"\n", a...) }

	if p := strings.TrimSpace(f.Test.Build); p != "" && !*noBuild {
		note("preparing (no slot needed): %s", p)
		if code := runIn(ctx, root, env, []string{"sh", "-c", p}, stdout, stderr); code != 0 {
			return fail(stderr, code, fmt.Errorf("the build failed (exit %d); not queueing", code))
		}
	}

	t0 := time.Time{}
	code, ran := inSlot(ctx, c, daemon.LeaseRequest{Key: daemon.TestKey, Worktree: name, Config: f.Queues[daemon.TestKey]}, func() { t0 = time.Now() }, root, env, argv, stdout, stderr)
	switch {
	case !ran:
	case code == 0:
		note("tests passed in %s", since(t0))
	default:
		note("tests failed in %s (exit %d)", since(t0), code)
	}
	return code
}

// inSlot runs argv once the queue of r has a slot for it, saying where it is
// while it waits. ran is false if it never came to that.
func inSlot(ctx context.Context, c *daemon.Client, r daemon.LeaseRequest, started func(), dir string, env, argv []string, stdout, stderr io.Writer) (code int, ran bool) {
	note := func(format string, a ...any) { fmt.Fprintf(stderr, "flashpoint ▸ "+format+"\n", a...) }
	lease, cancel := context.WithCancel(ctx)
	defer cancel() // frees the slot
	updates, err := c.Lease(lease, r)
	if err != nil {
		var ae *daemon.APIError
		if errors.As(err, &ae) && ae.Code == "key" {
			return fail(stderr, exitUsage, err), false
		}
		return fail(stderr, exitError, err), false
	}
	queued := time.Now()
	lastPos, lastNote := 0, time.Time{}
	granted, id := false, uint64(0)
	for u := range updates {
		if u.State == "running" {
			granted, id = true, u.ID
			break
		}
		if u.Position != lastPos || time.Since(lastNote) >= 30*time.Second {
			note("%s · waited %s", queueLine(u.Queue, u.Position), since(queued))
			lastPos, lastNote = u.Position, time.Now()
		}
	}
	if !granted {
		if ctx.Err() != nil {
			return fail(stderr, 130, errors.New("cancelled while queued")), false
		}
		return fail(stderr, exitError, errors.New("lost the daemon while queued")), false
	}
	after := ""
	if time.Since(queued) > time.Second {
		after = " after " + since(queued)
	}
	note("%s slot granted%s; running %s", r.Key, after, strings.Join(argv, " "))
	started()
	held := strings.Trim(os.Getenv(slotsHeld)+","+r.Key, ",")
	code = runIn(ctx, dir, append(slices.Clone(env), slotsHeld+"="+held), argv, stdout, stderr)
	c.Ended(id, code)
	return code, true
}

// queueCmd runs any command once fewer than so many of its kind run, on the
// whole machine, or lists the queues.
func queueCmd(args []string, stdout, stderr io.Writer) int {
	var argv []string
	split := slices.Index(args, "--")
	if split >= 0 {
		args, argv = args[:split], args[split+1:]
	}
	fs := flag.NewFlagSet("flashpoint queue", flag.ContinueOnError)
	fs.SetOutput(stderr)
	most := fs.Int("max", 0, "how many of this keyword may run at once (default: the daemon's --queue, else [queues] in flashpoint.toml, else 1 for test and 2 for others)")
	asJSON := fs.Bool("json", false, "without a command, print the queues as JSON")
	fs.Usage = func() {
		fmt.Fprint(stderr, `Usage: flashpoint queue [keyword] [--max n] -- command...
       flashpoint queue [keyword] [--json]

Runs a command once fewer than n with the same keyword run, in any worktree: first come,
first served. Without a keyword it is "default"; flashpoint test uses "test". Queue
updates go to stderr; the exit code is the command's. Without a command, lists the queues
and how long the last commands waited and ran.

`)
		fs.PrintDefaults()
	}
	rest, code, done := words(fs, args)
	if done {
		return code
	}
	if len(rest) > 1 {
		return fail(stderr, exitUsage, errors.New("put -- before the command: flashpoint queue [keyword] -- command"))
	}
	key := ""
	if len(rest) == 1 {
		key = rest[0]
	}
	if split < 0 {
		c, _, code := connect(stderr)
		if c == nil {
			return code
		}
		return printQueues(c, key, *asJSON, stdout, stderr)
	}
	if len(argv) == 0 || *most < 0 {
		fs.Usage()
		return exitUsage
	}
	if key == "" {
		key = daemon.DefaultKey
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if holds(key) {
		return runIn(ctx, "", os.Environ(), argv, stdout, stderr)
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
	// Any directory will do; a worktree's runs are shown with it.
	dir, _ := os.Getwd()
	limit := 0
	if root, err := config.FindRoot("."); err == nil {
		dir = root
		f, err := config.Load(root)
		if err != nil {
			return fail(stderr, exitUsage, err)
		}
		limit = f.Queues[key]
	}
	name := config.Name(dir)
	if n, err := worktreeFor(c, dir); err == nil {
		name = n
	}
	joined, t0 := time.Now(), time.Time{}
	code, ran := inSlot(ctx, c, daemon.LeaseRequest{Key: key, Worktree: name, Max: *most, Config: limit}, func() { t0 = time.Now() }, "", os.Environ(), argv, stdout, stderr)
	if ran {
		fmt.Fprintf(stderr, "flashpoint ▸ %s: waited %s, ran %s (exit %d)\n", key, event.Seconds(t0.Sub(joined)), event.Seconds(time.Since(t0)), code)
	}
	return code
}

// runIn runs argv in dir with the terminal's streams, passing ctx's end on
// as SIGTERM, and returns its exit code.
func runIn(ctx context.Context, dir string, env, argv []string, stdout, stderr io.Writer) int {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = dir, env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, stdout, stderr
	// On a terminal Ctrl-C reaches all of them, and only its foreground
	// group may read from it. Elsewhere they get a group of their own, so a
	// signal to flashpoint can be passed on to more than the shell.
	_, err := unix.IoctlGetWinsize(int(os.Stdin.Fd()), unix.TIOCGWINSZ)
	group := err != nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: group}
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(stderr, "flashpoint: %v\n", err)
		return exitError
	}
	pid := cmd.Process.Pid
	if group {
		pid = -pid
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			syscall.Kill(pid, syscall.SIGTERM)
		case <-done:
		}
	}()
	err = cmd.Wait()
	close(done)
	if ctx.Err() != nil && group {
		// The slot is free once all of it has gone, not just the shell.
		for kill := time.Now().Add(20 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(kill) {
				syscall.Kill(pid, syscall.SIGKILL)
				break
			}
		}
	}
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

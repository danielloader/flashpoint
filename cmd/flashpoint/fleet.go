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
	"github.com/danielloader/flashpoint/internal/gitstate"
	"github.com/danielloader/flashpoint/internal/pull"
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
	routerPort := fs.Int("port", envIntOrZero("FLASHPOINT_PORT", 80), "the port every worktree's addresses are on; 0 gives none, only localhost ports ($FLASHPOINT_PORT). Unless you set it, another if something has 80")
	pgPort := fs.Int("postgres-port", envInt("FLASHPOINT_POSTGRES_PORT", 5432), "the port every worktree's Postgres shares ($FLASHPOINT_POSTGRES_PORT). Unless you set it, another if something has 5432")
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
	opts := daemon.Options{StateDir: state, Builds: *builds, Queues: queues, RouterPort: *routerPort, PostgresPort: *pgPort, GatewayProject: os.Getenv("FLASHPOINT_GATEWAY_PROJECT"), Log: stderr, CheckEvery: checkEvery, Ports: envPorts(),
		Build: daemon.BuildInfo{Version: versionString(), Binary: daemon.BinaryID()}}
	// A port that somebody asked for is that port or an error.
	asked := map[string]bool{"port": os.Getenv("FLASHPOINT_PORT") != "", "postgres-port": os.Getenv("FLASHPOINT_POSTGRES_PORT") != ""}
	fs.Visit(func(f *flag.Flag) { asked[f.Name] = true })
	opts.FallBack.Web, opts.FallBack.Postgres = !asked["port"], !asked["postgres-port"]
	d := daemon.New(opts)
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
	for _, n := range in.Notes {
		fmt.Fprintf(stderr, "flashpoint ▸ %s\n", n)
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

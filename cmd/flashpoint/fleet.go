package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/danielloader/flashpoint/internal/config"
	"github.com/danielloader/flashpoint/internal/daemon"
	"github.com/danielloader/flashpoint/internal/event"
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
	builds := fs.Int("builds", 2, "how many builds may run at once across all worktrees")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: flashpoint daemon [--builds 2]   run the daemon in the foreground\n       flashpoint daemon stop            stop it and every stack it runs\n\n")
		fs.PrintDefaults()
	}
	if code, done := parse(fs, args); done {
		return code
	}
	state, err := daemon.StateDir()
	if err != nil {
		return fail(stderr, exitError, err)
	}
	if _, err := daemon.Connect(state); err == nil {
		return fail(stderr, exitError, errors.New("the daemon is already running"))
	} else if !errors.Is(err, daemon.ErrNoDaemon) {
		return fail(stderr, exitError, err)
	}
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
	d := daemon.New(daemon.Options{StateDir: state, Builds: *builds, Log: stderr})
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
	// For now the stack gets this shell's whole environment, as standalone
	// flashpoint would.
	in, err := c.Up(daemon.UpRequest{Root: root, Name: *name, Env: os.Environ()})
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
	if len(list) == 0 {
		fmt.Fprintln(stdout, "no worktrees are up")
		return exitOK
	}
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tAPI\tWEB\tLAST BUILD\tAPI URL\tWEB URL\tPORTS\tROOT")
	for _, in := range list {
		web, webURL := "-", "-"
		if in.Status.Web != nil {
			web, webURL = in.Status.Web.State, in.Status.Web.URL
		}
		build := "-"
		if in.Status.API.BuildMs > 0 {
			build = event.Seconds(time.Duration(in.Status.API.BuildMs) * time.Millisecond)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", in.Name, in.Status.API.State, web, build, in.Status.API.URL, webURL, portList(in.Ports), in.Root)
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
func portList(ports map[string]int) string {
	if len(ports) == 0 {
		return "-"
	}
	out := make([]string, 0, len(ports))
	for _, name := range slices.Sorted(maps.Keys(ports)) {
		out = append(out, fmt.Sprintf("%s:%d", name, ports[name]))
	}
	return strings.Join(out, " ")
}

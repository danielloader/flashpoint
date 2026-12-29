// Command flashpoint runs a Go HTTP server and a Vite app together, rebuilds
// the server on save while the old one keeps serving, then restarts it.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/danielloader/flashpoint/internal/config"
	"github.com/danielloader/flashpoint/internal/event"
	"github.com/danielloader/flashpoint/internal/logfile"
	"github.com/danielloader/flashpoint/internal/plain"
	"github.com/danielloader/flashpoint/internal/proc"
	"github.com/danielloader/flashpoint/internal/runner"
	"github.com/danielloader/flashpoint/internal/tui"
)

// version is set by the release build; go install falls back to build info.
var version = ""

// Exit codes.
const (
	exitOK    = 0
	exitError = 1
	exitUsage = 2
	exitPort  = 3
	// For `flashpoint reload`.
	exitNotRunning = 4
	exitTimeout    = 124
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == proc.ShimArg {
		os.Exit(proc.RunShim(os.Args[2:]))
	}
	if len(os.Args) > 1 {
		if cmd, ok := subcommands[os.Args[1]]; ok {
			os.Exit(cmd(os.Args[2:], os.Stdout, os.Stderr))
		}
	}
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("flashpoint", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		o        config.Overrides
		dir      = fs.String("C", ".", "run in `dir` (the project root is found from there)")
		noTUI    = fs.Bool("no-tui", false, "print labelled lines instead of the TUI (the default when not on a terminal or under CI)")
		showVers = fs.Bool("version", false, "print the version and exit")
	)
	fs.Func("api-port", "the `port` your API server listens on (overrides api.port)", portFlag(&o.APIPort))
	fs.Func("web-port", "the `port` your web dev server listens on (overrides web.port)", portFlag(&o.WebPort))
	fs.BoolVar(&o.NoWeb, "no-web", false, "run the API only")
	fs.StringVar(&o.Logs.Dir, "log-dir", "", "write api.log, web.log, flashpoint.log and all.log in `dir` (agents: .flashpoint/logs)")
	fs.StringVar(&o.Logs.API, "log-api", "", "tee the API's output to `path`")
	fs.StringVar(&o.Logs.Web, "log-web", "", "tee the web server's output to `path`")
	fs.StringVar(&o.Logs.Flashpoint, "log-flashpoint", "", "write flashpoint's build, restart and reload events to `path`")
	fs.StringVar(&o.Logs.All, "log-all", "", "write every stream, interleaved and labelled, to `path`")
	logTimes := fs.Bool("log-timestamps", true, "prefix each log file line with an RFC 3339 timestamp")
	fs.BoolVar(&o.Logs.Truncate, "log-truncate", false, "truncate the log files at start instead of appending")
	fs.Func("log-max-size", "rotate a log file to .1 past `size` (default 10MB)", func(v string) error {
		n, err := config.ParseSize(v)
		o.Logs.MaxSize.Bytes = n
		return err
	})
	watchFiles := fs.Bool("watch", true, "rebuild on file changes; with --watch=false, only on SIGUSR1 or `flashpoint reload`")
	fs.Usage = func() {
		fmt.Fprintf(stderr, `flashpoint: hot reload for an API server and a web dev server.

Usage:
  flashpoint [flags] [-- server args]
  flashpoint reload [--wait] [--timeout 60s]   rebuild the running instance
  flashpoint logs api|web|flashpoint|all [-n 100] [--since-build]
  flashpoint status [--json]
  flashpoint env [NAME]
  flashpoint http [on|off|status|show id] [--failed] [--since-build] [-f]
                                               the API's captured requests, under the daemon

  flashpoint up [--name n] [--wait]            run this worktree under the daemon
  flashpoint down [name...] [--all]            stop worktrees under the daemon
  flashpoint ls [--json]                       list the daemon's worktrees
  flashpoint logs [stream] --all [-f]          every worktree's logs, labelled
  flashpoint dash [name]                       the dashboard (q detaches)
  flashpoint daemon [stop]                     run the daemon, or stop it
  flashpoint test [-- command]                 run the tests once a test slot is free

Flags:
`)
		fs.PrintDefaults()
		fmt.Fprintf(stderr, `
Configuration lives in %s at the project root.
Docs: https://github.com/danielloader/flashpoint
`, config.FileName)
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if *showVers {
		fmt.Fprintln(stdout, "flashpoint", versionString())
		return exitOK
	}
	o.Args = fs.Args()
	// Server arguments must follow "--": a stray word is a mistyped
	// subcommand, and must not start a stack.
	if start := len(args) - len(o.Args); len(o.Args) > 0 && (start == 0 || args[start-1] != "--") {
		msg := fmt.Sprintf("unknown command %q", o.Args[0])
		if s := suggest(o.Args[0]); s != "" {
			msg += fmt.Sprintf(" (did you mean %s?)", s)
		}
		fmt.Fprintf(stderr, "flashpoint: %s\n  server arguments go after --: flashpoint -- %s\n", msg, strings.Join(o.Args, " "))
		return exitUsage
	}
	o.NoWatch = !*watchFiles
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "log-timestamps" {
			o.LogTimes = logTimes
		}
	})
	for _, p := range []*string{&o.Logs.Dir, &o.Logs.API, &o.Logs.Web, &o.Logs.Flashpoint, &o.Logs.All} {
		if *p != "" {
			*p, _ = filepath.Abs(*p)
		}
	}

	root, err := config.FindRoot(*dir)
	if err != nil {
		return fail(stderr, exitError, err)
	}
	file, err := config.Load(root)
	if err != nil {
		return fail(stderr, exitUsage, err)
	}
	plan, err := config.Resolve(root, file, o)
	if err != nil {
		return fail(stderr, exitUsage, err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	go func() {
		<-ctx.Done()
		// A second signal ends flashpoint at once; the shims still stop the
		// children when their pipes close.
		stop()
	}()

	if err := runner.Prepare(ctx, plan, runner.Options{}, nil); err != nil {
		return fail(stderr, exitError, err)
	}
	if !*noTUI && tui.Supported(os.Stdin, os.Stdout) {
		err = tui.Run(ctx, plan, versionString(), func(ctx context.Context, sink event.Sink, ctl <-chan runner.Control) error {
			return runner.Run(ctx, plan, sink, ctl, runner.Options{Color: true})
		})
	} else {
		color := isTerminal(os.Stdout) && os.Getenv("NO_COLOR") == ""
		sink := plain.New(stdout, color)
		sink.Line(event.Line{Source: event.System, Kind: event.Info, Text: describe(plan)})
		err = runner.Run(ctx, plan, sink, nil, runner.Options{Color: color})
		if err == nil {
			sink.Line(event.Line{Source: event.System, Kind: event.Info, Text: "stopped"})
		}
	}
	var pe *runner.PortError
	switch {
	case errors.As(err, &pe):
		return fail(stderr, exitPort, err)
	case err != nil:
		return fail(stderr, exitError, err)
	}
	return exitOK
}

func describe(p *config.Plan) string {
	s := "api " + p.APIDisplayURL()
	if p.Web != nil {
		s += " · web " + p.WebURL()
	}
	return s
}

func portFlag(dst **int) func(string) error {
	return func(s string) error {
		n, err := strconv.Atoi(s)
		if err != nil {
			return fmt.Errorf("%q is not a port", s)
		}
		*dst = &n
		return nil
	}
}

func fail(w io.Writer, code int, err error) int {
	fmt.Fprintf(w, "flashpoint: %v\n", err)
	return code
}

func versionString() string {
	if version != "" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "dev"
}

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// reload asks the flashpoint running for this project to rebuild, over its
// control socket.
func reload(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("flashpoint reload", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("C", ".", "the project, as for flashpoint")
	wait := fs.Bool("wait", false, "wait for the rebuild: exit 0 once the API is ready, 1 if the build fails")
	timeout := fs.Duration("timeout", 60*time.Second, "give up waiting after this long (exit 124)")
	web := fs.Bool("web", false, "restart the web dev server instead")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: flashpoint reload [--wait] [--timeout 60s] [--web] [-C dir]\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	root, err := config.FindRoot(*dir)
	if err != nil {
		return fail(stderr, exitNotRunning, err)
	}
	path := "/reload"
	if *web {
		path = "/restart-web"
	}
	res, err := runner.Request(root, path, *wait, *timeout)
	switch {
	case errors.Is(err, runner.ErrNotRunning):
		return fail(stderr, exitNotRunning, fmt.Errorf("%w (%s)", err, root))
	case errors.Is(err, runner.ErrTimeout):
		return fail(stderr, exitTimeout, fmt.Errorf("%w after %s", err, *timeout))
	case err != nil:
		return fail(stderr, exitError, err)
	}
	if !res.OK {
		for _, l := range res.Errors {
			fmt.Fprintln(stderr, l)
		}
		return fail(stderr, exitError, fmt.Errorf("%s: %s", strings.ReplaceAll(res.State, "_", " "), res.Detail))
	}
	if res.Detail != "" {
		fmt.Fprintln(stdout, res.Detail)
	} else {
		fmt.Fprintln(stdout, res.State)
	}
	return exitOK
}

// logs prints the tail of one stream from the running instance.
func logs(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("flashpoint logs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("C", ".", "the project, as for flashpoint")
	n := fs.Int("n", 100, "lines to print; 0 prints all that are kept")
	since := fs.Bool("since-build", false, "only lines since the last build started")
	all := fs.Bool("all", false, "every worktree the daemon runs, labelled (needs flashpoint up)")
	follow := fs.Bool("f", false, "keep printing new lines (needs flashpoint up)")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: flashpoint logs api|web|flashpoint|all [-n 100] [--since-build] [-C dir]\n       flashpoint logs <compose service> [-n 100] [--since-build] [-f]\n       flashpoint logs [api|web|flashpoint|all] [--all] [-f] [-n 100]\n\nall is the API, the web server and flashpoint; each compose service has a log of its own.\n\n")
		fs.PrintDefaults()
	}
	// The stream may come before or after the flags.
	var stream string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		stream, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if stream == "" && fs.NArg() > 0 {
		stream = fs.Arg(0)
	}
	service := stream != "" && !slices.Contains(logfile.Streams, stream)
	if *all && service {
		return fail(stderr, exitUsage, fmt.Errorf("--all shows api, web, flashpoint or all, not %s", stream))
	}
	if *all || *follow && !service {
		if *since {
			return fail(stderr, exitUsage, errors.New("--since-build does not combine with --all or -f"))
		}
		n := *n
		if n == 0 {
			n = -1
		}
		return followLogs(stream, *dir, *all, *follow, n, stdout, stderr)
	}
	if stream == "" {
		fs.Usage()
		return exitUsage
	}
	root, err := config.FindRoot(*dir)
	if err != nil {
		return fail(stderr, exitNotRunning, err)
	}
	c, err := runner.Client(root)
	if err != nil {
		return fail(stderr, exitNotRunning, fmt.Errorf("%w (%s)", err, root))
	}
	c.Timeout = 10 * time.Second
	url := fmt.Sprintf("http://flashpoint/logs/%s?n=%d", stream, *n)
	if *since {
		url += "&since_build=1"
	}
	if *follow {
		url += "&follow=1"
		c.Timeout = 0
	}
	resp, err := c.Get(url)
	if err != nil {
		return fail(stderr, exitError, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		return fail(stderr, exitUsage, errors.New(strings.TrimSpace(string(b))))
	}
	io.Copy(stdout, resp.Body)
	return exitOK
}

type command func(args []string, stdout, stderr io.Writer) int

var subcommands map[string]command

func init() {
	subcommands = map[string]command{
		"reload": reload, "logs": logs, "status": status, "env": env,
		"up": up, "down": down, "ls": ls, "dash": dash, "daemon": daemonCmd, "test": testCmd, "http": httpCmd,
	}
}

// commands are the subcommands, for "did you mean".
var commands = []string{"reload", "logs", "status", "env", "http", "up", "down", "ls", "dash", "daemon", "test"}

// suggest returns the subcommand within two edits of word, if any.
func suggest(word string) string {
	best, bestD := "", 3
	for _, c := range commands {
		if d := distance(word, c); d < bestD {
			best, bestD = c, d
		}
	}
	return best
}

// distance is the Levenshtein distance between a and b.
func distance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

// env prints the variables flashpoint gives the running stack, for a script
// or an agent that needs an address: psql "postgres://…@$(flashpoint env
// FLASHPOINT_ADDR_POSTGRES)/app".
func env(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("flashpoint env", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("C", ".", "the project, as for flashpoint")
	fs.Usage = func() {
		fmt.Fprint(stderr, "Usage: flashpoint env [-C dir] [NAME]\n\nPrints the running stack's FLASHPOINT_* variables: its ports, addresses and URLs.\nWith a NAME, prints only that one's value.\n\n")
		fs.PrintDefaults()
	}
	if code, done := parse(fs, args); done {
		return code
	}
	if fs.NArg() > 1 {
		return fail(stderr, exitUsage, fmt.Errorf("unexpected %q", fs.Arg(1)))
	}
	root, err := config.FindRoot(*dir)
	if err != nil {
		return fail(stderr, exitNotRunning, err)
	}
	c, err := runner.Client(root)
	if err != nil {
		return fail(stderr, exitNotRunning, fmt.Errorf("%w (%s)", err, root))
	}
	c.Timeout = 5 * time.Second
	resp, err := c.Get("http://flashpoint/env")
	body, code := readOK(resp, err, stderr)
	if body == nil {
		return code
	}
	if fs.NArg() == 0 {
		stdout.Write(body)
		return exitOK
	}
	for line := range strings.Lines(string(body)) {
		if k, v, _ := strings.Cut(strings.TrimSpace(line), "="); k == fs.Arg(0) {
			fmt.Fprintln(stdout, v)
			return exitOK
		}
	}
	return fail(stderr, exitError, fmt.Errorf("this stack has no %s; flashpoint env lists what it has", fs.Arg(0)))
}

// status prints the running instance's state: readable, or as JSON.
func status(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("flashpoint status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("C", ".", "the project, as for flashpoint")
	asJSON := fs.Bool("json", false, "print GET /status as JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	root, err := config.FindRoot(*dir)
	if err != nil {
		return fail(stderr, exitNotRunning, err)
	}
	c, err := runner.Client(root)
	if err != nil {
		return fail(stderr, exitNotRunning, fmt.Errorf("%w (%s)", err, root))
	}
	c.Timeout = 5 * time.Second
	resp, err := c.Get("http://flashpoint/status")
	if err != nil {
		return fail(stderr, exitError, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fail(stderr, exitError, err)
	}
	if *asJSON {
		stdout.Write(body)
		return exitOK
	}
	var d runner.StatusDoc
	if err := json.Unmarshal(body, &d); err != nil {
		return fail(stderr, exitError, err)
	}
	fmt.Fprint(stdout, d.Text())
	return exitOK
}

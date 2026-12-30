// Command flashpoint runs a project's components in every worktree at once,
// rebuilds each on save while the old one keeps running, and gives
// everything a hostname.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"github.com/danielloader/flashpoint/internal/config"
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

	// What flashpoint test and queue say for themselves. The command they run
	// has all the other codes, so these are ones that nothing else is known to
	// use: not a shell (126 up), nor timeout, nor sysexits (64-78).
	exitWrapper      = 84 // flashpoint failed, not the command
	exitWrapperUsage = 85 // a mistake in the flags or the config
	exitCancelled    = 86 // the run was cancelled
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

const usage = `flashpoint: runs your project in every worktree at once, and rebuilds it on save.

Usage:
  flashpoint                                   run this worktree, and show the dashboard on it
  flashpoint up [--name n] [--wait]            run this worktree
  flashpoint down [name...] [--all] [--purge]  stop it, or others
  flashpoint suspend [name...] [--all]         stop it until the next up; its place and data are kept
  flashpoint reload [component...] [--wait]    rebuild it now
  flashpoint status [--json]                   its components, containers and their addresses
  flashpoint logs <name> [-n 100] [--since-build] [-f]
                                               the log of a component or a container; all, or flashpoint
  flashpoint http [on|off|status|show id] [--failed] [--since-build] [-f]
                                               its requests and responses, bodies included
  flashpoint env [NAME]                        the variables flashpoint gives it
  flashpoint test [-- command]                 run the tests once a test slot is free
  flashpoint queue [keyword] [--max n] -- command
                                               run any command once few enough of its kind run

  flashpoint ls [--json]                       every worktree
  flashpoint logs [name] --all [-f]            every worktree's logs, labelled
  flashpoint queue [keyword]                   what runs and waits in the queues
  flashpoint dash [name]                       the dashboard (q detaches)
  flashpoint daemon [stop]                     run the daemon, or stop it and every stack
  flashpoint --version

flashpoint.toml at the project root says what there is to run.
Docs: https://github.com/danielloader/flashpoint
`

// run is flashpoint with no command: this worktree up, and the dashboard on
// it.
func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("flashpoint", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("C", ".", "the project")
	showVers := fs.Bool("version", false, "print the version and exit")
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	if code, done := parse(fs, args); done {
		return code
	}
	if *showVers {
		fmt.Fprintln(stdout, "flashpoint", versionString())
		return exitOK
	}
	if fs.NArg() > 0 {
		msg := fmt.Sprintf("unknown command %q", fs.Arg(0))
		if s := suggest(fs.Arg(0)); s != "" {
			msg += fmt.Sprintf(" (did you mean %s?)", s)
		}
		return fail(stderr, exitUsage, errors.New(msg))
	}
	if !tui.Supported(os.Stdin, os.Stdout) {
		return bring([]string{"-C", *dir, "--wait"}, true, stdout, stderr)
	}
	if code := bring([]string{"-C", *dir}, true, stdout, stderr); code != exitOK {
		return code
	}
	c, _, code := connect(stderr)
	if c == nil {
		return code
	}
	name, err := worktreeFor(c, *dir)
	if err != nil {
		return fail(stderr, exitError, err)
	}
	return dash([]string{name}, stdout, stderr)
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

// words splits args into flags, which fs parses, and words, in any order.
func words(fs *flag.FlagSet, args []string) (rest []string, code int, done bool) {
	for {
		if code, done := parse(fs, args); done {
			return nil, code, true
		}
		if args = fs.Args(); len(args) == 0 {
			return rest, 0, false
		}
		rest, args = append(rest, args[0]), args[1:]
	}
}

// reload rebuilds the worktree's components, over its control socket.
func reload(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("flashpoint reload", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("C", ".", "the project")
	wait := fs.Bool("wait", false, "wait: exit 0 once they are ready, 1 if a build fails")
	timeout := fs.Duration("timeout", 60*time.Second, "give up waiting after this long (exit 124)")
	fs.Usage = func() {
		fmt.Fprint(stderr, "Usage: flashpoint reload [component...] [--wait] [--timeout 60s] [-C dir]\n\nRebuilds and restarts the components named, or every one flashpoint rebuilds.\n\n")
		fs.PrintDefaults()
	}
	names, code, done := words(fs, args)
	if done {
		return code
	}
	root, err := config.FindRoot(*dir)
	if err != nil {
		return fail(stderr, exitNotRunning, err)
	}
	res, err := runner.Reload(root, names, *wait, *timeout)
	switch {
	case errors.Is(err, runner.ErrNotRunning):
		return notRunning(stderr, err, root)
	case errors.Is(err, runner.ErrTimeout):
		return fail(stderr, exitTimeout, err)
	case err != nil:
		return fail(stderr, exitError, err)
	}
	if !res.OK {
		for _, l := range res.Errors {
			fmt.Fprintln(stderr, l)
		}
		code := exitError
		if res.State == "unknown" {
			code = exitUsage
		}
		return fail(stderr, code, errors.New(res.Detail))
	}
	if res.Detail != "" {
		fmt.Fprintln(stdout, res.Detail)
	} else {
		fmt.Fprintln(stdout, res.State)
	}
	return exitOK
}

// logs prints the tail of one log, or follows it.
func logs(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("flashpoint logs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("C", ".", "the project")
	n := fs.Int("n", 100, "lines to print; 0 prints all that are kept")
	since := fs.Bool("since-build", false, "only lines since the last build started")
	all := fs.Bool("all", false, "every worktree's, labelled")
	follow := fs.Bool("f", false, "keep printing new lines")
	fs.Usage = func() {
		fmt.Fprint(stderr, "Usage: flashpoint logs <name> [-n 100] [--since-build] [-f] [-C dir]\n       flashpoint logs [name] --all [-n 100] [-f]\n\n"+
			"The name is a component's or a container's; or flashpoint, for what flashpoint did; or all,\nfor those and every component. flashpoint status lists the names.\n\n")
		fs.PrintDefaults()
	}
	names, code, done := words(fs, args)
	if done {
		return code
	}
	if len(names) > 1 {
		return fail(stderr, exitUsage, errors.New("one log at a time; all has every component's"))
	}
	stream := ""
	if len(names) == 1 {
		stream = names[0]
	}
	if *all {
		if *since {
			return fail(stderr, exitUsage, errors.New("--since-build does not combine with --all"))
		}
		return followLogs(stream, *n, *follow, stdout, stderr)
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
		return notRunning(stderr, err, root)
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
		"up": up, "down": down, "suspend": suspend, "ls": ls, "dash": dash, "daemon": daemonCmd, "test": testCmd, "queue": queueCmd, "http": httpCmd,
	}
}

// commands are the subcommands, for "did you mean".
var commands = []string{"reload", "logs", "status", "env", "http", "up", "down", "suspend", "ls", "dash", "daemon", "test", "queue"}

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
		return notRunning(stderr, err, root)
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
		return notRunning(stderr, err, root)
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

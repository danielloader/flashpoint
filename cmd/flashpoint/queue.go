package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"golang.org/x/sys/unix"

	"github.com/danielloader/flashpoint/internal/config"
	"github.com/danielloader/flashpoint/internal/daemon"
	"github.com/danielloader/flashpoint/internal/event"
	"github.com/danielloader/flashpoint/internal/runner"
	procs "github.com/danielloader/flashpoint/internal/usage"
)

// queueLine describes a queue; position, when not -1, is the caller's place
// in it.
func queueLine(q daemon.Queue, position int) string {
	var run, wait []string
	id := func(h daemon.Holder) string {
		if position > 0 {
			return "" // not a list to pick one from
		}
		return fmt.Sprintf(" (id %d)", h.ID)
	}
	for _, h := range q.Running {
		run = append(run, h.Worktree+" "+since(h.Since)+id(h))
	}
	for i, h := range q.Waiting {
		wait = append(wait, fmt.Sprintf("#%d %s %s%s", i+1, h.Worktree, since(h.Since), id(h)))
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

// What runs in a queue's slot has, in its environment, the keywords it has a
// slot for in slotsHeld; and what [test] itself runs, inTest.
const (
	slotsHeld = "FLASHPOINT_QUEUE_HELD"
	inTest    = "FLASHPOINT_IN_TEST"
)

// holds reports whether this runs inside a run that has a slot of key:
// waiting for another could wait for itself.
func holds(key string) bool { return slices.Contains(strings.Split(os.Getenv(slotsHeld), ","), key) }

// ensureDaemon connects to the daemon, starting it if need be.
func ensureDaemon(stderr io.Writer) (*daemon.Client, error) {
	state, err := daemon.StateDir()
	if err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	c, err := daemon.Ensure(state, exe)
	if err == nil {
		warnStale(c, stderr)
	}
	return c, err
}

// wrapped is code, of a mistake in the flags, as a command that runs another
// says it.
func wrapped(code int) int {
	if code == exitUsage {
		return exitWrapperUsage
	}
	return code
}

// testCmd runs the project's tests while holding a slot of the queue "test",
// saying where it is in the queue while it waits.
func testCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("flashpoint test", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("C", ".", "the project")
	queue := fs.Bool("queue", false, "show the test queue and exit")
	asJSON := fs.Bool("json", false, "with --queue, print it as JSON")
	noBuild := fs.Bool("no-build", false, "skip the build under [test], as a command after -- does")
	fs.Usage = func() {
		fmt.Fprint(stderr, `Usage: flashpoint test [--no-build] [-C dir] [-- command...]
       flashpoint test --queue [--json]

Runs run under [test] (or the command after --) once the queue "test" has a slot free.
Its build runs first, without a slot, but not before a command after --.
Queue updates go to stderr; the exit code is the tests' own, or 84 if flashpoint failed,
85 for a mistake in the flags or the config, and 86 if someone cancels the run.

`)
		fs.PrintDefaults()
	}
	if code, done := parse(fs, args); done {
		return wrapped(code)
	}
	if *queue {
		c, err := ensureDaemon(stderr)
		if err != nil {
			return fail(stderr, exitError, err)
		}
		return printQueues(c, daemon.TestKey, *asJSON, stdout, stderr)
	}

	root, err := config.FindRoot(*dir)
	if err != nil {
		return fail(stderr, exitWrapper, err)
	}
	f, err := config.Load(root)
	if err != nil {
		return fail(stderr, exitWrapperUsage, err)
	}
	argv, own := fs.Args(), fs.NArg() == 0
	switch {
	case !own:
	case os.Getenv(inTest) != "":
		return fail(stderr, exitWrapperUsage, errors.New("flashpoint test runs the run command of [test], which must not call it without a command of its own"))
	case strings.TrimSpace(f.Test.Run) == "":
		return fail(stderr, exitWrapperUsage, errors.New("no tests to run: set run under [test] in flashpoint.toml, or pass one after --"))
	default:
		argv = []string{"sh", "-c", f.Test.Run}
	}
	held := holds(daemon.TestKey)
	name := config.Name(root)
	var c *daemon.Client
	if !held {
		if c, err = ensureDaemon(stderr); err != nil {
			return fail(stderr, exitWrapper, err)
		}
		if n, err := worktreeFor(c, root); err == nil {
			name = n
		}
	}
	env := testEnv(f, name)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	note := func(format string, a ...any) { fmt.Fprintf(stderr, "flashpoint ▸ "+format+"\n", a...) }

	if p := strings.TrimSpace(f.Test.Build); p != "" && own && !*noBuild {
		note("preparing (no slot needed): %s", p)
		if code := runIn(ctx, root, env, []string{"sh", "-c", p}, stdout, stderr); code != 0 {
			return fail(stderr, code, fmt.Errorf("the build failed (exit %d); not queueing", code))
		}
	}
	if own {
		env = append(env, inTest+"=1")
	}
	if held {
		return runIn(ctx, root, env, argv, stdout, stderr)
	}
	var t0 time.Time
	code, ran := inSlot(ctx, c, daemon.LeaseRequest{Key: daemon.TestKey, Worktree: name, Config: f.Queues[daemon.TestKey]}, func() { t0 = time.Now() }, root, env, argv, stdout, stderr)
	switch {
	case !ran:
	case code == 0:
		note("tests passed in %s", since(t0))
	case code == exitCancelled:
	default:
		note("tests failed in %s (exit %d)", since(t0), code)
	}
	return code
}

// testEnv is this shell's environment, WORKTREE, and [test.env].
func testEnv(f config.File, name string) []string {
	env := append(os.Environ(), "WORKTREE="+name)
	var own []string
	for _, k := range slices.Sorted(maps.Keys(f.Test.Env)) {
		own = append(own, k+"="+f.Test.Env[k])
	}
	return append(env, runner.ExpandEnv(own, nil, func(k string) string {
		if k == "WORKTREE" {
			return name
		}
		return os.Getenv(k)
	})...)
}

// errCancelled is why a run ends that somebody else has cancelled.
var errCancelled = errors.New("cancelled")

// inSlot runs argv once the queue of r has a slot for it, saying where it is
// while it waits. ran is false if it never came to that. The code is argv's
// own, or exitCancelled if somebody cancels the run, whatever argv makes of
// that.
func inSlot(ctx context.Context, c *daemon.Client, r daemon.LeaseRequest, started func(), dir string, env, argv []string, stdout, stderr io.Writer) (code int, ran bool) {
	note := func(format string, a ...any) { fmt.Fprintf(stderr, "flashpoint ▸ "+format+"\n", a...) }
	// Not ctx itself: the slot is held until what runs in it has gone, which
	// is some time after it was told to.
	lease, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel() // frees the slot
	r.Nested = os.Getenv(slotsHeld) != ""
	updates, err := c.Lease(lease, r)
	if err != nil {
		var ae *daemon.APIError
		if errors.As(err, &ae) && ae.Code == "key" {
			return fail(stderr, exitWrapperUsage, err), false
		}
		return fail(stderr, exitWrapper, err), false
	}
	queued := time.Now()
	lastPos, lastNote := 0, time.Time{}
	var id uint64
	for id == 0 {
		select {
		case <-ctx.Done():
			return fail(stderr, exitCancelled, errors.New("cancelled while queued; it never ran")), false
		case u, ok := <-updates:
			switch {
			case !ok:
				return fail(stderr, exitWrapper, errors.New("lost the daemon while queued")), false
			case u.State == "cancelled":
				note("%s: cancelled while queued, after %s, by someone else; it never ran (exit %d)", r.Key, since(queued), exitCancelled)
				return exitCancelled, false
			case u.State == "running":
				id = u.ID
			case u.Position != lastPos || time.Since(lastNote) >= 30*time.Second:
				note("%s · waited %s", queueLine(u.Queue, u.Position), since(queued))
				lastPos, lastNote = u.Position, time.Now()
			}
		}
	}
	after := ""
	if time.Since(queued) > time.Second {
		after = " after " + since(queued)
	}
	note("%s slot granted%s; running %s", r.Key, after, strings.Join(argv, " "))
	started()
	t0 := time.Now()
	running, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(nil)
	go func() {
		for u := range updates { // until the lease ends
			if u.State == "cancelled" {
				note("%s: cancelled by someone else; stopping it", r.Key)
				cancelRun(errCancelled)
			}
		}
	}()
	held := strings.Trim(os.Getenv(slotsHeld)+","+r.Key, ",")
	code = runIn(running, dir, append(slices.Clone(env), slotsHeld+"="+held), argv, stdout, stderr)
	if context.Cause(running) == errCancelled {
		code = exitCancelled
		note("%s: stopped after %s; this is no result of the command's own (exit %d)", r.Key, since(t0), code)
	}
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
	cancel := fs.Uint64("cancel", 0, "cancel the command with this `id`, which waits or runs in a queue")
	fs.Usage = func() {
		fmt.Fprint(stderr, `Usage: flashpoint queue [keyword] [--max n] -- command...
       flashpoint queue [keyword] [--json]
       flashpoint queue --cancel id

Runs a command once fewer than n with the same keyword run, in any worktree: first come,
first served. Without a keyword it is "default"; flashpoint test uses "test". Queue
updates go to stderr; the exit code is the command's own, or 84 if flashpoint
failed, 85 for a mistake in the flags or the config, and 86 if someone cancels it.
Without a command, lists the queues, with the id of each command in them, and how long the
last ones waited and ran.

`)
		fs.PrintDefaults()
	}
	usageCode := exitUsage
	if split >= 0 {
		usageCode = exitWrapperUsage
	}
	rest, code, done := words(fs, args)
	if done {
		if split >= 0 {
			code = wrapped(code)
		}
		return code
	}
	if len(rest) > 1 {
		return fail(stderr, usageCode, errors.New("put -- before the command: flashpoint queue [keyword] -- command"))
	}
	key := ""
	if len(rest) == 1 {
		key = rest[0]
	}
	if *cancel > 0 && (split >= 0 || key != "" || *asJSON) {
		return fail(stderr, usageCode, errors.New("--cancel takes an id and nothing else: flashpoint queue --cancel 12"))
	}
	if split < 0 {
		c, _, code := connect(stderr)
		if c == nil {
			return code
		}
		warnStale(c, stderr)
		if *cancel > 0 {
			if err := c.Cancel(*cancel); err != nil {
				var ae *daemon.APIError
				if errors.As(err, &ae) && ae.Code == "not_found" {
					return fail(stderr, exitNotRunning, err)
				}
				return fail(stderr, exitError, err)
			}
			fmt.Fprintf(stdout, "cancelled %d\n", *cancel)
			return exitOK
		}
		return printQueues(c, key, *asJSON, stdout, stderr)
	}
	if len(argv) == 0 || *most < 0 {
		fs.Usage()
		return exitWrapperUsage
	}
	if key == "" {
		key = daemon.DefaultKey
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if holds(key) {
		return runIn(ctx, "", os.Environ(), argv, stdout, stderr)
	}
	c, err := ensureDaemon(stderr)
	if err != nil {
		return fail(stderr, exitWrapper, err)
	}
	// Any directory will do; a worktree's runs are shown with it.
	dir, _ := os.Getwd()
	limit := 0
	if root, err := config.FindRoot("."); err == nil {
		dir = root
		f, err := config.Load(root)
		if err != nil {
			return fail(stderr, exitWrapperUsage, err)
		}
		limit = f.Queues[key]
	}
	name := config.Name(dir)
	if n, err := worktreeFor(c, dir); err == nil {
		name = n
	}
	joined, t0 := time.Now(), time.Time{}
	code, ran := inSlot(ctx, c, daemon.LeaseRequest{Key: key, Worktree: name, Max: *most, Config: limit}, func() { t0 = time.Now() }, "", os.Environ(), argv, stdout, stderr)
	if ran && code != exitCancelled {
		fmt.Fprintf(stderr, "flashpoint ▸ %s: waited %s, ran %s (exit %d)\n", key, event.Seconds(t0.Sub(joined)), event.Seconds(time.Since(t0)), code)
	}
	return code
}

// runIn runs argv in dir with the terminal's streams, and stops it when ctx
// ends. It returns argv's exit code, or what a shell would: 128 and the
// signal's number for one that a signal ended, 127 for no such command, 126
// for one that cannot run.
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
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
			return 127
		}
		return 126
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
	case <-ctx.Done():
		err = stopRun(ctx, cmd.Process.Pid, group, done)
	}
	if err == nil {
		return 0
	}
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	if code := cmd.ProcessState.ExitCode(); code > 0 {
		return code
	}
	return exitWrapper
}

// stopGrace is how long what runs in a queue has to stop.
var stopGrace = 20 * time.Second

// stopRun asks the command pid to stop, and returns how it ended.
func stopRun(ctx context.Context, pid int, group bool, done <-chan error) error {
	all := []int{pid}
	if group {
		all = []int{-pid}
	}
	if context.Cause(ctx) == errCancelled {
		// Nobody pressed Ctrl-C, so none of it knows yet, also what has a
		// group of its own. Once each: many take a second signal for an
		// order to quit without cleaning up. And only what the command has
		// started: the daemon may be this process's child too.
		for _, p := range procs.Under(pid) {
			if g, err := syscall.Getpgid(p); err == nil && !(group && g == pid) {
				all = append(all, p)
			}
		}
	} else if !group {
		// The terminal has told the others, who take the time they need.
		syscall.Kill(pid, syscall.SIGTERM)
		return <-done
	}
	for _, p := range all {
		syscall.Kill(p, syscall.SIGTERM)
	}
	// The slot is free once all of it has gone, not just the shell.
	kill := time.Now().Add(stopGrace)
	for slices.ContainsFunc(all, func(p int) bool { return syscall.Kill(p, 0) == nil }) {
		if time.Now().After(kill) {
			for _, p := range all {
				syscall.Kill(p, syscall.SIGKILL)
			}
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	return <-done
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

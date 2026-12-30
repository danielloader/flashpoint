//go:build unix

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/danielloader/flashpoint/internal/daemon"
)

func TestDaemonUpLsLogsDown(t *testing.T) {
	state, _ := filepath.EvalSymlinks(t.TempDir())
	src, _ := filepath.EvalSymlinks(t.TempDir())
	t.Cleanup(func() { fp(t, state, src, "daemon", "stop") })

	if code, out := fp(t, state, src, "ls"); code != exitNotRunning {
		t.Fatalf("ls with no daemon: exit %d: %s", code, out)
	}
	a := project(t, src, "alpha")
	b := project(t, src, "beta")
	for _, root := range []string{a, b} {
		code, out := fp(t, state, root, "up", "--wait")
		if code != 0 || !strings.Contains(out, "▸ ready") {
			t.Fatalf("up %s: exit %d: %s", root, code, out)
		}
	}

	code, out := fp(t, state, src, "ls", "--json")
	var list []daemon.Info
	if code != 0 || json.Unmarshal([]byte(out), &list) != nil || len(list) != 2 {
		t.Fatalf("ls: exit %d: %s", code, out)
	}
	ports := map[string]bool{}
	for _, in := range list {
		api, web := in.Status.Component("api"), in.Status.Component("web")
		ports[api.Local], ports[web.Local] = true, true
		// Without a gateway its URL is its own port.
		if in.Status.State != "ready" || api.URL != "http://"+api.Local {
			t.Errorf("%s: %+v", in.Name, in.Status)
		}
		if body, err := get(api.URL + "/api/hello"); err != nil || !strings.Contains(body, "Hello") {
			t.Errorf("%s: %q %v", in.Name, body, err)
		}
	}
	if len(ports) != 4 {
		t.Fatalf("ports clash: %+v", list)
	}

	// Every worktree's logs, labelled; and, from inside a worktree, its own
	// through its control socket.
	_, out = fp(t, state, src, "logs", "api", "--all", "-n", "50")
	if !strings.Contains(out, "alpha api ▸ ready in") || !strings.Contains(out, "beta  api ▸ ready in") {
		t.Fatalf("logs --all:\n%s", out)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, out = fp(t, state, b, "logs", "web", "-n", "50")
		if strings.Contains(out, "stub web ready") || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !strings.Contains(out, "stub web ready") || strings.Contains(out, "alpha") {
		t.Fatalf("beta's web log:\n%s", out)
	}

	if code, out := fp(t, state, a, "down"); code != 0 || !strings.Contains(out, "alpha ▸ down") {
		t.Fatalf("down: exit %d: %s", code, out)
	}
	if code, out := fp(t, state, src, "down", "--all"); code != 0 || !strings.Contains(out, "beta ▸ down") {
		t.Fatalf("down --all: exit %d: %s", code, out)
	}
	for p := range ports {
		if portOpen(p) {
			t.Errorf("%s still open after down", p)
		}
	}
	if code, out := fp(t, state, src, "daemon", "stop"); code != 0 {
		t.Fatalf("daemon stop: exit %d: %s", code, out)
	}
}

func TestTestCommandQueues(t *testing.T) {
	src, _ := filepath.EvalSymlinks(t.TempDir())
	// One slot, so the runs queue.
	state := startDaemon(t, src).state

	type result struct {
		code int
		out  string
	}
	results := make(chan result, 3)
	for _, name := range []string{"one", "two", "three"} {
		root := project(t, src, name)
		os.WriteFile(filepath.Join(root, "flashpoint.toml"), []byte("[test]\nbuild = \"echo prepared-$WHO\"\nrun = \"sleep 1; echo tested-$WHO\"\nenv = { WHO = \"$WORKTREE\" }\n"), 0o644)
		go func() {
			code, out := fp(t, state, root, "test")
			results <- result{code, out}
		}()
	}
	var all string
	for range 3 {
		r := <-results
		if r.code != 0 {
			t.Fatalf("exit %d:\n%s", r.code, r.out)
		}
		all += r.out
	}
	for _, want := range []string{"prepared-one", "tested-one", "tested-two", "tested-three", "test queued: position 1 of", "test queued: position 2 of 2", "test slot granted after", "tests passed in"} {
		if !strings.Contains(all, want) {
			t.Errorf("no %q in:\n%s", want, all)
		}
	}

	// The tests' exit code is flashpoint test's.
	root := filepath.Join(src, "one")
	if code, out := fp(t, state, root, "test", "--", "sh", "-c", "exit 3"); code != 3 || !strings.Contains(out, "tests failed") || strings.Contains(out, "prepared") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

// A command that asks for a slot inside a run that has one gets on with it:
// with one slot, it would wait for itself for ever.
func TestTestCommandInsideATestSlot(t *testing.T) {
	src, _ := filepath.EvalSymlinks(t.TempDir())
	state := startDaemon(t, src).state
	root := project(t, src, "nested")
	nested := flashpointBin + " test -- sh -c 'echo inner; exit 5'"
	os.WriteFile(filepath.Join(root, "flashpoint.toml"), []byte("[test]\nrun = \"\"\""+nested+"\"\"\"\n"), 0o644)
	if code, out := fp(t, state, root, "test"); code != 5 || !strings.Contains(out, "inner") || strings.Count(out, "test slot granted") != 1 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	// On its own it queues as any other.
	if code, out := fp(t, state, root, "test", "--", "sh", "-c", "exit 5"); code != 5 || !strings.Contains(out, "test slot granted") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	// One that would run itself is refused.
	os.WriteFile(filepath.Join(root, "flashpoint.toml"), []byte("[test]\nrun = \"\"\""+flashpointBin+" test\"\"\"\n"), 0o644)
	if code, out := fp(t, state, root, "test"); code != exitUsage || !strings.Contains(out, "without a command of its own") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

// flashpoint test in a slot that flashpoint queue test holds runs [test] in
// that slot: it is not [test] calling itself.
func TestTestCommandInsideAQueuedCommand(t *testing.T) {
	src, _ := filepath.EvalSymlinks(t.TempDir())
	state := startDaemon(t, src).state
	root := project(t, src, "wrapped")
	os.WriteFile(filepath.Join(root, "flashpoint.toml"), []byte("[test]\nbuild = \"echo prepared\"\nrun = \"echo tested; exit 4\"\n"), 0o644)
	code, out := fp(t, state, root, "queue", "test", "--", "sh", "-c", flashpointBin+" test")
	if code != 4 || !strings.Contains(out, "prepared") || !strings.Contains(out, "tested") || strings.Count(out, "slot granted") != 1 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

// The slot of a run that is told to stop is free once it has, not before.
func TestSlotIsHeldUntilTheRunHasGone(t *testing.T) {
	src, _ := filepath.EvalSymlinks(t.TempDir())
	state := startDaemon(t, src).state
	dir := t.TempDir()
	cmd := exec.Command(flashpointBin, "queue", "test", "--", "sh", "-c", "trap 'sleep 1.5; exit 9' TERM; touch up; while :; do sleep 0.05; done")
	cmd.Dir, cmd.Env = dir, append(os.Environ(), "FLASHPOINT_STATE_DIR="+state)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(dir, "up")); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatal("it did not start")
		}
	}
	t0 := time.Now()
	cmd.Process.Signal(syscall.SIGTERM)
	if code, out := fp(t, state, dir, "queue", "test", "--", "true"); code != 0 {
		t.Fatalf("the next: %d %s", code, out)
	}
	if took := time.Since(t0); took < 1300*time.Millisecond {
		t.Errorf("the next started %v after the first was told to stop", took)
	}
	cmd.Wait()
	_, out := fp(t, state, dir, "queue", "--json")
	var list daemon.QueueList
	if err := json.Unmarshal([]byte(out), &list); err != nil || len(list.Recent) != 2 || list.Recent[0].Exit == nil || *list.Recent[0].Exit != 9 {
		t.Errorf("recorded: %v %s", err, out)
	}
}

// Told to stop, the tests stop, not just their shell.
func TestTestCommandStopsAllOfIt(t *testing.T) {
	src, _ := filepath.EvalSymlinks(t.TempDir())
	s := startDaemon(t, src)
	root := project(t, src, "stopped")
	pidfile := filepath.Join(root, "pid")
	writeConfig(t, root, "[test]\nrun = \"sh -c 'echo $$ > pid; exec sleep 300' && true\"\n")
	cmd := exec.Command(flashpointBin, "test")
	cmd.Dir, cmd.Env = root, append(os.Environ(), "FLASHPOINT_STATE_DIR="+s.state)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := 0
	for deadline := time.Now().Add(10 * time.Second); pid == 0 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		b, _ := os.ReadFile(pidfile)
		pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	cmd.Process.Signal(syscall.SIGTERM)
	cmd.Wait()
	if pid == 0 || syscall.Kill(pid, 0) == nil {
		t.Errorf("process %d of the tests is still running", pid)
	}
}

// Any command can queue, by keyword, from any directory.
func TestQueueCommand(t *testing.T) {
	src, _ := filepath.EvalSymlinks(t.TempDir())
	state := startDaemon(t, src).state
	dir := t.TempDir() // no project
	type result struct {
		code int
		out  string
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			code, out := fp(t, state, dir, "queue", "e2e", "--max", "1", "--", "sh", "-c", "mkdir busy && until [ -f go ]; do sleep 0.05; done && rmdir busy")
			results <- result{code, out}
		}()
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if code, out := fp(t, state, dir, "queue"); code == 0 && strings.Contains(out, "e2e (1 at once) ▸ running: ") && strings.Contains(out, "queued: #1") {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("queues: %d %s", code, out)
		}
	}
	// Another keyword does not wait, nor does the same one inside its slot:
	// nothing has let the first go yet.
	if code, out := fp(t, state, dir, "queue", "--", "sh", "-c", flashpointBin+" queue -- sh -c 'exit 6'"); code != 6 || strings.Count(out, "default slot granted") != 1 {
		t.Fatalf("default: %d %s", code, out)
	}
	time.Sleep(500 * time.Millisecond)
	os.WriteFile(filepath.Join(dir, "go"), nil, 0o644)
	all := ""
	for range 2 {
		r := <-results
		if r.code != 0 { // mkdir fails if both run at once
			t.Fatalf("exit %d: %s", r.code, r.out)
		}
		all += r.out
	}
	if !strings.Contains(all, "e2e queued: position 1 of 1") || strings.Count(all, "e2e slot granted") != 2 {
		t.Fatalf("output:\n%s", all)
	}
	if !strings.Contains(all, "e2e: waited ") || !strings.Contains(all, ", ran ") {
		t.Errorf("times:\n%s", all)
	}
	_, out := fp(t, state, dir, "queue", "--json")
	var list daemon.QueueList
	if err := json.Unmarshal([]byte(out), &list); err != nil || len(list.Recent) != 3 {
		t.Fatalf("recent: %v %s", err, out)
	}
	var waited time.Duration // the longest of an e2e run; they end in any order
	for _, r := range list.Recent {
		if r.Key == "e2e" {
			waited = max(waited, r.Waited())
		}
		if r.Exit == nil || (r.Key == "e2e") != (*r.Exit == 0) {
			t.Errorf("run %+v", r)
		}
	}
	if waited < 500*time.Millisecond {
		t.Errorf("the second e2e run waited %v", waited)
	}
	for _, args := range [][]string{{"queue", "npm", "test"}, {"queue", "E2E", "--", "true"}, {"queue", "e2e", "--"}} {
		if code, out := fp(t, state, dir, args...); code != exitUsage {
			t.Errorf("%v: %d %s", args, code, out)
		}
	}
}

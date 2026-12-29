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
	state := startDaemon(t, src, "--tests", "1").state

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

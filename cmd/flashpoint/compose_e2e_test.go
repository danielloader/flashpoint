//go:build unix

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/danielloader/flashpoint/internal/daemon"
	"github.com/danielloader/flashpoint/internal/runner"
)

// dockerReady skips the test without a Docker engine (CI's macOS runners).
func dockerReady(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("starts containers")
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("no Docker engine")
	}
}

// containers lists the project's containers as "name state".
func containers(t *testing.T, project string) string {
	t.Helper()
	out, _ := exec.Command("docker", "ps", "-a", "--filter", "label=com.docker.compose.project="+project,
		"--format", "{{.Label \"com.docker.compose.service\"}} {{.State}}").Output()
	return strings.TrimSpace(string(out))
}

// TestComposeLifecycle: the API waits for its containers; a stop keeps
// them; up brings them back; down --purge removes them.
func TestComposeLifecycle(t *testing.T) {
	dockerReady(t)
	state, _ := filepath.EvalSymlinks(t.TempDir())
	src, _ := filepath.EvalSymlinks(t.TempDir())
	name := fmt.Sprintf("fp-e2e-%d", os.Getpid())
	root, stack := project(t, src, name), runner.Project(name)
	t.Cleanup(func() {
		fp(t, state, src, "daemon", "stop")
		exec.Command("docker", "compose", "-p", stack, "down", "-v").Run()
	})

	os.WriteFile(filepath.Join(root, "compose.yaml"), []byte(`services:
  svc:
    image: busybox:1.37
    command: ["sh", "-c", "mkdir -p /www && echo hello-from-svc ${WHO:-nobody} > /www/index.html && exec httpd -f -p 80 -h /www"]
    ports: ["127.0.0.1:8080:80"]
    healthcheck:
      test: ["CMD", "wget", "-qO-", "http://localhost/"]
      interval: 30s
      start_period: 30s
      start_interval: 1s
  migrate: # done once it has run
    image: busybox:1.37
    command: ["true"]
`), 0o644)
	writeConfig(t, root, "compose = \"compose.yaml\"\nenv_files = [\".env.local\"]\n\n"+apiConfig+webConfig())

	url := ""
	up := func() {
		t.Helper()
		if code, out := fp(t, state, root, "up", "--wait"); code != 0 {
			t.Fatalf("up: exit %d: %s", code, out)
		}
		// This daemon runs no gateway, so the port the file publishes is
		// replaced with one of the worktree's own.
		_, js := fp(t, state, root, "ls", "--json")
		var ls []daemon.Info
		if err := json.Unmarshal([]byte(js), &ls); err != nil || len(ls) != 1 || len(ls[0].Status.Services) != 1 {
			t.Fatalf("ls: %v %s", err, js)
		}
		now := ls[0].Status.Services[0].Address
		if strings.HasSuffix(now, ":8080") || url != "" && now != url {
			t.Fatalf("the service is at %s, was at %q", now, url)
		}
		url = now
		if body, err := get(url); err != nil || !strings.Contains(body, "hello-from-svc") {
			t.Fatalf("svc: %q %v", body, err)
		}
		if got := containers(t, stack); sorted(got) != "migrate exited, svc running" {
			t.Fatalf("containers: %q", got)
		}
	}
	up()
	// The components started only once the containers were healthy.
	_, logs := fp(t, state, root, "logs", "all", "--all", "-n", "200")
	ready, api := strings.Index(logs, "compose: "+stack+" ready"), strings.Index(logs, "▸ ready in ")
	if ready < 0 || api < 0 || ready > api {
		t.Fatalf("compose ready at %d, a component ready at %d:\n%s", ready, api, logs)
	}

	// A stop keeps the containers (and volumes) for next time.
	if code, out := fp(t, state, src, "daemon", "stop"); code != 0 {
		t.Fatalf("daemon stop: %d %s", code, out)
	}
	if got := containers(t, stack); sorted(got) != "migrate exited, svc exited" {
		t.Fatalf("after stop: %q", got)
	}
	up()

	// So does a suspend, which keeps the worktree listed too.
	if code, out := fp(t, state, root, "suspend"); code != 0 || !strings.Contains(out, name+" ▸ suspended") {
		t.Fatalf("suspend: %d %s", code, out)
	}
	if got := containers(t, stack); sorted(got) != "migrate exited, svc exited" {
		t.Fatalf("after suspend: %q", got)
	}
	if _, out := fp(t, state, root, "ls"); !strings.Contains(out, "suspended") {
		t.Fatalf("ls: %s", out)
	}
	for _, args := range [][]string{{"status"}, {"reload"}, {"logs", "api"}, {"env"}, {"http"}} {
		if code, out := fp(t, state, root, args...); code != exitNotRunning || !strings.Contains(out, name+" is suspended; flashpoint up resumes it") {
			t.Fatalf("%s of a suspended worktree: %d %s", args[0], code, out)
		}
	}
	up()

	// up --wait has started what stopped behind flashpoint's back, and given
	// the containers what changed in the env files.
	exec.Command("docker", "stop", "-t", "0", stack+"-svc-1").Run()
	up()
	os.WriteFile(filepath.Join(root, ".env.local"), []byte("WHO=somebody\n"), 0o644)
	up()
	if body, err := get(url); err != nil || !strings.Contains(body, "somebody") {
		t.Fatalf("svc after an env file changed: %q %v", body, err)
	}

	// A daemon that is killed leaves the containers. The next stops them,
	// even if it cannot bring the worktree back.
	conf, _ := os.ReadFile(filepath.Join(root, "flashpoint.toml"))
	syscall.Kill(daemon.Pid(state), syscall.SIGKILL)
	os.WriteFile(filepath.Join(root, "flashpoint.toml"), []byte("[api]\nrnu = 1\n"), 0o644)
	other := project(t, src, "other")
	for i := 0; ; i++ { // starts the daemon
		if code, out := fp(t, state, other, "up"); code == 0 {
			break
		} else if i > 5 {
			t.Fatalf("up: %d %s", code, out)
		}
	}
	if code, out := fp(t, state, src, "suspend", name); code != 0 {
		t.Fatalf("suspend of one that does not run: %d %s", code, out)
	}
	if got := containers(t, stack); sorted(got) != "migrate exited, svc exited" {
		t.Fatalf("after the daemon was killed, and suspend: %q", got)
	}
	if code, out := fp(t, state, src, "down", "other"); code != 0 {
		t.Fatalf("down: %d %s", code, out)
	}
	os.WriteFile(filepath.Join(root, "flashpoint.toml"), conf, 0o644)
	up()

	// --purge removes them, from a suspended worktree, and when the config no
	// longer names them.
	if code, out := fp(t, state, root, "suspend", "--all"); code != 0 {
		t.Fatalf("suspend --all: %d %s", code, out)
	}
	writeConfig(t, root, apiConfig)
	if code, out := fp(t, state, root, "up", "--wait"); code != 0 {
		t.Fatalf("up without compose: %d %s", code, out)
	}
	if code, out := fp(t, state, root, "down", "--purge"); code != 0 || !strings.Contains(out, "containers and volumes removed") {
		t.Fatalf("down --purge: %d %s", code, out)
	}
	if got := containers(t, stack); got != "" {
		t.Fatalf("after purge: %q", got)
	}
	fp(t, state, src, "daemon", "stop")
}

// A worktree whose folder is removed loses its containers and volumes: the
// daemon notices and removes the compose project by name, with no file.
func TestRemovedWorktreeLosesItsContainers(t *testing.T) {
	dockerReady(t)
	t.Setenv("FLASHPOINT_WORKTREE_CHECK", "200ms")
	state, _ := filepath.EvalSymlinks(t.TempDir())
	src, _ := filepath.EvalSymlinks(t.TempDir())
	name := fmt.Sprintf("fp-e2e-gone-%d", os.Getpid())
	root, stack := project(t, src, name), runner.Project(name)
	t.Cleanup(func() {
		fp(t, state, src, "daemon", "stop")
		exec.Command("docker", "compose", "-p", stack, "down", "-v").Run()
	})
	os.WriteFile(filepath.Join(root, "compose.yaml"), []byte(`services:
  svc:
    image: busybox:1.37
    command: ["sh", "-c", "exec sleep 3600"]
    volumes: [data:/data]
volumes:
  data:
`), 0o644)
	writeConfig(t, root, "compose = \"compose.yaml\"\n\n"+apiConfig)
	if code, out := fp(t, state, root, "up", "--wait"); code != 0 {
		t.Fatalf("up: exit %d: %s", code, out)
	}
	volumes := func() string {
		out, _ := exec.Command("docker", "volume", "ls", "-q", "--filter", "label=com.docker.compose.project="+stack).Output()
		return strings.TrimSpace(string(out))
	}
	if containers(t, stack) != "svc running" || volumes() == "" {
		t.Fatalf("before: %q, volumes %q", containers(t, stack), volumes())
	}

	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for containers(t, stack) != "" || volumes() != "" {
		if time.Now().After(deadline) {
			t.Fatalf("left behind: containers %q, volumes %q", containers(t, stack), volumes())
		}
		time.Sleep(250 * time.Millisecond)
	}
	for { // it is listed as stopping until the last of it has gone
		_, out := fp(t, state, src, "ls")
		if !strings.Contains(out, name) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still listed:\n%s", out)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// sorted joins what containers lists, in order.
func sorted(lines string) string {
	l := strings.Split(lines, "\n")
	slices.Sort(l)
	return strings.Join(l, ", ")
}

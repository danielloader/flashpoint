//go:build unix

package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	root := autoProject(t, src, "boxed")
	project := fmt.Sprintf("fp-e2e-%d", os.Getpid())
	t.Cleanup(func() { exec.Command("docker", "compose", "-p", project, "down", "-v").Run() })

	os.WriteFile(filepath.Join(root, "compose.yaml"), []byte(`services:
  svc:
    image: busybox:1.37
    command: ["sh", "-c", "mkdir -p /www && echo hello-from-svc > /www/index.html && exec httpd -f -p 80 -h /www"]
    ports: ["127.0.0.1:8080:80"]
    healthcheck:
      test: ["CMD", "wget", "-qO-", "http://localhost/"]
      interval: 30s
      start_period: 30s
      start_interval: 1s
`), 0o644)
	cfg, _ := os.ReadFile(filepath.Join(root, "flashpoint.toml"))
	os.WriteFile(filepath.Join(root, "flashpoint.toml"), append(cfg, []byte(fmt.Sprintf(`
[[compose]]
files = ["compose.yaml"]
project = "%s"
`, project))...), 0o644)

	url := ""
	up := func() {
		t.Helper()
		if code, out := fp(t, state, root, "up", "--wait"); code != 0 {
			t.Fatalf("up: exit %d: %s", code, out)
		}
		// This daemon runs no gateway, so the port the file publishes is
		// replaced with one of the worktree's own.
		_, js := fp(t, state, root, "ls", "--json")
		var ls []struct{ URLs map[string]string }
		if err := json.Unmarshal([]byte(js), &ls); err != nil || len(ls) != 1 || strings.HasSuffix(ls[0].URLs["svc"], ":8080") {
			t.Fatalf("ls: %v %s", err, js)
		}
		if url != "" && ls[0].URLs["svc"] != url {
			t.Fatalf("the service moved from %s to %s", url, ls[0].URLs["svc"])
		}
		url = ls[0].URLs["svc"]
		if body, err := get(url); err != nil || !strings.Contains(body, "hello-from-svc") {
			t.Fatalf("svc: %q %v", body, err)
		}
		if got := containers(t, project); got != "svc running" {
			t.Fatalf("containers: %q", got)
		}
	}
	up()
	// The API started only once the containers were healthy.
	_, logs := fp(t, state, root, "logs", "all", "--all", "-n", "200")
	ready, api := strings.Index(logs, "compose: "+project+" ready"), strings.Index(logs, "api ▸ ready in")
	if ready < 0 || api < 0 || ready > api {
		t.Fatalf("compose ready at %d, API ready at %d:\n%s", ready, api, logs)
	}

	// A stop keeps the containers (and volumes) for next time.
	if code, out := fp(t, state, src, "daemon", "stop"); code != 0 {
		t.Fatalf("daemon stop: %d %s", code, out)
	}
	if got := containers(t, project); got != "svc exited" {
		t.Fatalf("after stop: %q", got)
	}
	up()

	// --purge removes them.
	if code, out := fp(t, state, root, "down", "--purge"); code != 0 || !strings.Contains(out, "containers and volumes removed") {
		t.Fatalf("down --purge: %d %s", code, out)
	}
	if got := containers(t, project); got != "" {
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
	root := autoProject(t, src, "doomed")
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	svcPort := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	project := fmt.Sprintf("fp-e2e-gone-%d", svcPort)
	t.Cleanup(func() {
		exec.Command("docker", "compose", "-p", project, "down", "-v").Run()
		fp(t, state, src, "daemon", "stop")
	})
	os.WriteFile(filepath.Join(root, "compose.yaml"), []byte(`services:
  svc:
    image: busybox:1.37
    command: ["sh", "-c", "exec sleep 3600"]
    volumes: [data:/data]
volumes:
  data:
`), 0o644)
	cfg, _ := os.ReadFile(filepath.Join(root, "flashpoint.toml"))
	os.WriteFile(filepath.Join(root, "flashpoint.toml"), append(cfg, []byte(fmt.Sprintf("\n[[compose]]\nfiles = [\"compose.yaml\"]\nproject = %q\n", project))...), 0o644)
	if code, out := fp(t, state, root, "up", "--wait"); code != 0 {
		t.Fatalf("up: exit %d: %s", code, out)
	}
	volumes := func() string {
		out, _ := exec.Command("docker", "volume", "ls", "-q", "--filter", "label=com.docker.compose.project="+project).Output()
		return strings.TrimSpace(string(out))
	}
	if containers(t, project) != "svc running" || volumes() == "" {
		t.Fatalf("before: %q, volumes %q", containers(t, project), volumes())
	}

	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for containers(t, project) != "" || volumes() != "" {
		if time.Now().After(deadline) {
			t.Fatalf("left behind: containers %q, volumes %q", containers(t, project), volumes())
		}
		time.Sleep(250 * time.Millisecond)
	}
	if _, out := fp(t, state, src, "ls"); strings.Contains(out, "doomed") {
		t.Fatalf("still listed:\n%s", out)
	}
}

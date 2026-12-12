//go:build unix

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fp runs a flashpoint subcommand in dir against the test's daemon.
func fp(t *testing.T, state, dir string, args ...string) (int, string) {
	t.Helper()
	cmd := exec.Command(flashpointBin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "FLASHPOINT_STATE_DIR="+state)
	out, _ := cmd.CombinedOutput()
	return cmd.ProcessState.ExitCode(), string(out)
}

// autoProject is examples/basic's server and the stub web server, both on
// "auto" ports that the config passes on.
func autoProject(t *testing.T, parent, name string) string {
	t.Helper()
	repo, _ := filepath.Abs("../..")
	main, err := os.ReadFile(filepath.Join(repo, "examples", "basic", "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(parent, name)
	os.MkdirAll(root, 0o755)
	files := map[string]string{
		".git":    "gitdir: /elsewhere\n",
		"main.go": string(main),
		"go.mod":  "module example.com/" + name + "\n\ngo 1.26.0\n",
		"flashpoint.toml": "[api]\n" + apiCmds + "port = \"auto\"\nenv = { PORT = \"${FLASHPOINT_API_PORT}\" }\n\n" +
			"[web]\nport = \"auto\"\ncommand = \"exec " + stubWebBin + " $FLASHPOINT_WEB_PORT\"\n",
	}
	for f, body := range files {
		if err := os.WriteFile(filepath.Join(root, f), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestDaemonUpLsLogsDown(t *testing.T) {
	state, _ := filepath.EvalSymlinks(t.TempDir())
	src, _ := filepath.EvalSymlinks(t.TempDir())
	t.Cleanup(func() { fp(t, state, src, "daemon", "stop") })

	if code, out := fp(t, state, src, "ls"); code != exitNotRunning {
		t.Fatalf("ls with no daemon: exit %d: %s", code, out)
	}
	a := autoProject(t, src, "alpha")
	b := autoProject(t, src, "beta")
	for _, root := range []string{a, b} {
		code, out := fp(t, state, root, "up", "--wait")
		if code != 0 || !strings.Contains(out, "▸ ready") {
			t.Fatalf("up %s: exit %d: %s", root, code, out)
		}
	}

	code, out := fp(t, state, src, "ls", "--json")
	var list []struct {
		Name    string
		APIPort int
		WebPort int
		Status  struct {
			API struct{ State, URL string }
			Web *struct{ State string }
		}
	}
	if code != 0 || json.Unmarshal([]byte(out), &list) != nil || len(list) != 2 {
		t.Fatalf("ls: exit %d: %s", code, out)
	}
	ports := map[int]bool{}
	for _, in := range list {
		ports[in.APIPort], ports[in.WebPort] = true, true
		if in.Status.API.State != "ready" {
			t.Errorf("%s api %s", in.Name, in.Status.API.State)
		}
		if body, err := get(in.Status.API.URL + "/api/hello"); err != nil || !strings.Contains(body, "Hello") {
			t.Errorf("%s: %q %v", in.Name, body, err)
		}
	}
	if len(ports) != 4 {
		t.Fatalf("ports clash: %+v", list)
	}

	// Every worktree's logs, labelled; and, from inside a worktree, its own
	// through its control socket, as standalone flashpoint gives them.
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
			t.Errorf("port %d still open after down", p)
		}
	}
	if code, out := fp(t, state, src, "daemon", "stop"); code != 0 {
		t.Fatalf("daemon stop: exit %d: %s", code, out)
	}
}

//go:build unix

package main

import (
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danielloader/flashpoint/internal/daemon"
	"github.com/danielloader/flashpoint/internal/event"
	"github.com/danielloader/flashpoint/internal/runner"
)

func TestHTTPWithoutAGateway(t *testing.T) {
	root := start(t, project(t, t.TempDir(), "bare")).root
	if code, out := httpCLI(t, root, "status"); code != exitError || !strings.Contains(out, "flashpoint up") {
		t.Fatalf("status without the gateway: %d %s", code, out)
	}
}

func httpCLI(t *testing.T, root string, args ...string) (int, string) {
	t.Helper()
	cmd := exec.Command(flashpointBin, append([]string{"http"}, args...)...)
	cmd.Dir = root
	out, _ := cmd.CombinedOutput()
	return cmd.ProcessState.ExitCode(), string(out)
}

func freeTCP(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// pgHasDatabase connects to addr as a Postgres client that asks for TLS and
// reports whether db exists there: how the test tells two servers apart.
func pgHasDatabase(addr, db string) (bool, error) {
	host, port, _ := net.SplitHostPort(addr)
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", port), 5*time.Second)
	if err != nil {
		return false, err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	c.Write([]byte{0, 0, 0, 8, 4, 210, 22, 47}) // SSLRequest
	var yes [1]byte
	if _, err := io.ReadFull(c, yes[:]); err != nil || yes[0] != 'S' {
		return false, fmt.Errorf("no TLS: %q %v", yes, err)
	}
	tc := tls.Client(c, &tls.Config{ServerName: host, InsecureSkipVerify: true, NextProtos: []string{"postgresql"}})
	params := "user\x00postgres\x00database\x00" + db + "\x00\x00"
	msg := binary.BigEndian.AppendUint32(nil, uint32(8+len(params)))
	msg = append(binary.BigEndian.AppendUint32(msg, 3<<16), params...)
	if _, err := tc.Write(msg); err != nil {
		return false, err
	}
	for {
		var head [5]byte
		if _, err := io.ReadFull(tc, head[:]); err != nil {
			return false, err
		}
		body := make([]byte, binary.BigEndian.Uint32(head[1:])-4)
		if _, err := io.ReadFull(tc, body); err != nil {
			return false, err
		}
		switch head[0] {
		case 'Z':
			return true, nil
		case 'E':
			if strings.Contains(string(body), "does not exist") {
				return false, nil
			}
			return false, fmt.Errorf("%q", body)
		}
	}
}

// TestGateway runs two worktrees behind a real Traefik: the same compose
// file, unedited, in both; each server at its own hostname on shared ports;
// HTTP capture; and requests that wait out an API restart.
func TestGateway(t *testing.T) {
	dockerReady(t)
	state, _ := filepath.EvalSymlinks(t.TempDir())
	src, _ := filepath.EvalSymlinks(t.TempDir())
	port, pg := freeTCP(t), freeTCP(t)
	gw := fmt.Sprintf("fp-e2e-gw-%d", os.Getpid())
	t.Setenv("FLASHPOINT_PORT", strconv.Itoa(port))
	t.Setenv("FLASHPOINT_POSTGRES_PORT", strconv.Itoa(pg))
	t.Setenv("FLASHPOINT_GATEWAY_PROJECT", gw)
	names := []string{"gw-alpha", "gw-beta"}
	t.Cleanup(func() {
		if t.Failed() {
			logs, _ := exec.Command("docker", "logs", "--tail", "30", gw+"-traefik-1").CombinedOutput()
			t.Logf("traefik:\n%s", logs)
		}
		fp(t, state, src, "daemon", "stop")
		for _, p := range []string{runner.Project(names[0]), runner.Project(names[1]), gw} {
			exec.Command("docker", "compose", "-p", p, "down", "-v").Run()
		}
	})
	// The volume the compose file names belongs to a run without flashpoint,
	// and must survive every purge.
	plain := fmt.Sprintf("fp-e2e-plain-%d", os.Getpid())
	if out, err := exec.Command("docker", "volume", "create", plain).CombinedOutput(); err != nil {
		t.Fatalf("%s", out)
	}
	t.Cleanup(func() { exec.Command("docker", "volume", "rm", plain).Run() })
	roots := map[string]string{}
	for _, n := range names {
		root := project(t, src, n)
		roots[n] = root
		os.WriteFile(filepath.Join(root, "compose.yaml"), []byte(`services:
  postgres:
    image: postgres:18-alpine
    container_name: shop-postgres
    ports: ["5432:5432"]
    environment: { POSTGRES_HOST_AUTH_METHOD: trust, POSTGRES_DB: "${WHO}" }
    volumes: [data:/var/lib/postgresql]
    healthcheck: { test: ["CMD", "pg_isready", "-h", "127.0.0.1"], interval: 1s, retries: 60 }
  files:
    image: busybox:1.37
    command: ["sh", "-c", "mkdir -p /www && echo files of ${WHO} at ${FILES_URL:-nowhere} > /www/index.html && exec httpd -f -p 80 -h /www"]
    ports: ["8080:80"]
  echo:
    image: busybox:1.37
    command: ["sh", "-c", "mkdir -p /www/cgi-bin && printf '#!/bin/sh\\necho; env' > /www/cgi-bin/env && chmod +x /www/cgi-bin/env && exec httpd -f -p 80 -h /www"]
    ports: ["8081:80", "8443:443", "8443:443/udp"]
  cache:
    image: busybox:1.37
    command: ["nc", "-lk", "-p", "6379", "-e", "echo", "cache of ${WHO}"]
    ports: ["6379:6379"]
volumes:
  data: { name: `+plain+` }
`), 0o644)
		writeConfig(t, root, fmt.Sprintf("compose = \"compose.yaml\"\n\n[env]\nWHO = \"$WORKTREE\"\nFILES_URL = \"http://files.$WORKTREE.localhost:%d\"\n\n", port)+apiConfig+webConfig())
	}
	var wg sync.WaitGroup
	for _, n := range names {
		wg.Go(func() {
			if code, out := fp(t, state, roots[n], "up", "--wait"); code != 0 {
				t.Errorf("up %s: exit %d: %s", n, code, out)
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		_, logs := fp(t, state, src, "logs", "all", "--all", "-n", "100")
		t.Fatal(logs)
	}

	_, js := fp(t, state, src, "ls", "--json")
	var ls []daemon.Info
	if err := json.Unmarshal([]byte(js), &ls); err != nil || len(ls) != 2 {
		t.Fatalf("ls: %v %s", err, js)
	}
	for i, w := range ls {
		other := ls[1-i].Name
		url := func(sub string) string { return fmt.Sprintf("http://%s%s.localhost:%d", sub, w.Name, port) }
		at := map[string]event.Service{}
		for _, s := range w.Status.Services {
			at[s.Name] = s
		}
		// Its name, and any name in front of it, which the server may read.
		for _, u := range []string{url("api."), url("tenant.api."), "http://" + w.Status.Component("api").Local} {
			if body, err := get(u + "/api/hello"); err != nil || !strings.Contains(body, "Hello from Go") {
				t.Errorf("%s: %q %v", u, body, err)
			}
		}
		if got := w.Status.Component("api").URL; got != url("api.") {
			t.Errorf("%s says the API is at %s", w.Name, got)
		}
		// The stub web server answers 404 with Go's own page.
		if body, _ := get(url("web.")); body != "404 page not found\n" {
			t.Errorf("%s web: %q", w.Name, body)
		}
		if body, err := get(url("")); err != nil || !strings.Contains(body, url("api.")) || !strings.Contains(body, url("files.")) || strings.Contains(body, other) {
			t.Errorf("%s page: %q %v", w.Name, body, err)
		}
		if body, err := get(url("files.")); err != nil || !strings.Contains(body, "files of "+w.Name+" at "+url("files.")) {
			t.Errorf("%s files: %q %v", w.Name, body, err)
		}
		if at["files"].Address != url("files.") || at["postgres"].Address != fmt.Sprintf("postgres://postgres@postgres.%s.localhost:%d/%s?sslmode=require", w.Name, pg, w.Name) {
			t.Errorf("%s addresses: %+v", w.Name, w.Status.Services)
		}
		pgAt := fmt.Sprintf("postgres.%s.localhost:%d", w.Name, pg)
		own, err := pgHasDatabase(pgAt, w.Name)
		theirs, err2 := pgHasDatabase(pgAt, other)
		if !own || theirs || err != nil || err2 != nil {
			t.Errorf("%s postgres: own database %v (%v), the other's %v (%v)", w.Name, own, err, theirs, err2)
		}
		if body, err := get("http://" + at["files"].Local); err != nil || !strings.Contains(body, "files of "+w.Name) {
			t.Errorf("%s files at %s: %q %v", w.Name, at["files"].Local, body, err)
		}
		// A server sees the request as sent: nothing says it came through
		// Docker, and what a tunnel says of its client is kept.
		if body, err := get(url("echo.") + "/cgi-bin/env"); err != nil || !strings.Contains(body, "HTTP_HOST=echo."+w.Name) || strings.Contains(body, "REAL_IP") || strings.Contains(body, "FORWARDED_FOR") {
			t.Errorf("%s: %v, and the server sees\n%s", w.Name, err, body)
		}
		req, _ := http.NewRequest("GET", url("echo.")+"/cgi-bin/env", nil)
		req.Header.Set("X-Forwarded-For", "203.0.113.7")
		if resp, err := client.Do(req); err != nil {
			t.Error(err)
		} else {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if !strings.Contains(string(b), "FORWARDED_FOR=203.0.113.7\n") {
				t.Errorf("%s: a tunnel's client became\n%s", w.Name, b)
			}
		}
		// Redis cannot name a host, so it has a port of its own.
		if c, err := net.DialTimeout("tcp", at["cache"].Address, 5*time.Second); err != nil {
			t.Errorf("%s cache: %v", w.Name, err)
		} else {
			b, _ := io.ReadAll(c)
			c.Close()
			if string(b) != "cache of "+w.Name+"\n" {
				t.Errorf("%s cache at %s: %q", w.Name, at["cache"].Address, b)
			}
		}
	}
	if body, err := get(fmt.Sprintf("http://api.nope.localhost:%d/", port)); err == nil || !strings.Contains(body, "Is <code>nope</code> up?") {
		t.Errorf("a worktree that is not up: %q %v", body, err)
	}

	// A container's state, which follows it down and up again.
	cache := runner.Project("gw-alpha") + "-cache-1"
	for _, step := range []struct{ do, want string }{{"", "ready"}, {"stop", "stopped"}, {"start", "ready"}} {
		if step.do != "" {
			if out, err := exec.Command("docker", step.do, cache).CombinedOutput(); err != nil {
				t.Fatalf("%s", out)
			}
		}
		now := ""
		for deadline := time.Now().Add(15 * time.Second); now != step.want && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			_, js := fp(t, state, roots["gw-alpha"], "status", "--json")
			var d runner.StatusDoc
			json.Unmarshal([]byte(js), &d)
			for _, s := range d.Services {
				if s.Name == "cache" {
					now = s.State
				}
			}
		}
		if now != step.want {
			t.Errorf("cache after %q is %q, want %q", step.do, now, step.want)
		}
	}

	// A container's log, by its service's name.
	if code, out := fp(t, state, roots["gw-alpha"], "logs", "postgres", "-n", "50"); code != 0 || !strings.Contains(out, "ready to accept connections") {
		t.Errorf("logs postgres: %d %s", code, out)
	}
	if code, out := fp(t, state, roots["gw-alpha"], "logs", "nope"); code == 0 || !strings.Contains(out, "cache, echo, files, postgres") {
		t.Errorf("logs nope: %d %s", code, out)
	}

	if code, out := fp(t, state, roots["gw-beta"], "env", "WORKTREE"); code != 0 || out != "gw-beta\n" {
		t.Errorf("env: %d %q", code, out)
	}
	if code, out := fp(t, state, roots["gw-beta"], "env"); code != 0 || !strings.Contains(out, "FLASHPOINT_ADDR_CACHE=localhost:") || strings.Contains(out, "PATH=") {
		t.Errorf("env: %d %q", code, out)
	}
	if code, _ := fp(t, state, roots["gw-beta"], "env", "NOPE"); code != exitError {
		t.Errorf("env NOPE: exit %d", code)
	}

	// Capture, in one worktree only, from the moment "on" returns.
	root, base := roots["gw-alpha"], fmt.Sprintf("http://api.gw-alpha.localhost:%d", port)
	if code, out := httpCLI(t, root, "on"); code != 0 || !strings.Contains(out, "http capture on for api") {
		t.Fatalf("on: %d %s", code, out)
	}
	req, _ := http.NewRequest("GET", base+"/api/hello?token=s3cret", nil)
	req.Header.Set("Authorization", "Bearer s3cret")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	get(base + "/nope")
	get(fmt.Sprintf("http://web.gw-alpha.localhost:%d/", port)) // not asked for
	get(fmt.Sprintf("http://api.gw-beta.localhost:%d/api/hello", port))
	code, out := httpCLI(t, root, "--json")
	if lines := strings.Split(strings.TrimSpace(out), "\n"); code != 0 || len(lines) != 2 || !strings.Contains(lines[0], "Hello from Go") {
		t.Fatalf("list: %d %s", code, out)
	}
	if strings.Contains(out, "s3cret") {
		t.Fatalf("a secret reached the record: %s", out)
	}
	if code, out := httpCLI(t, root, "--failed"); code != 0 || !strings.Contains(out, "/nope  404") || strings.Contains(out, "/api/hello") {
		t.Fatalf("failed: %s", out)
	}
	if code, out := httpCLI(t, root, "show", "1"); code != 0 || !strings.Contains(out, "GET /api/hello?token=%5Bredacted%5D") || !strings.Contains(out, "HTTP 200 OK") {
		t.Fatalf("show: %s", out)
	}
	if code, out := httpCLI(t, roots["gw-beta"]); code != 0 || strings.TrimSpace(out) != "" {
		t.Fatalf("beta recorded with capture off: %s", out)
	}

	if code, out := httpCLI(t, root, "on", "web", "files"); code != 0 || !strings.Contains(out, "on for web, files") {
		t.Fatalf("on web files: %d %s", code, out)
	}
	get(fmt.Sprintf("http://files.gw-alpha.localhost:%d/", port))
	if code, out := httpCLI(t, root, "files"); code != 0 || strings.Count(out, "\n") != 1 || !strings.Contains(out, "files of gw-alpha") && !strings.Contains(out, "200") {
		t.Fatalf("a container's requests: %d %s", code, out)
	}
	if code, out := httpCLI(t, root, "on", "cache"); code == 0 || !strings.Contains(out, "api, web, echo, echo-443, files") {
		t.Fatalf("on cache: %d %s", code, out)
	}
	if code, out := httpCLI(t, root, "on"); code != 0 {
		t.Fatalf("on: %d %s", code, out)
	}

	// An API restart: the gateway tries again until the new server answers.
	var failures, ok atomic.Int64
	stop := make(chan struct{})
	const clients = 4
	for range clients {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := get(base + "/api/hello"); err != nil {
					failures.Add(1)
					t.Log(err)
				} else {
					ok.Add(1)
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
	edit(t, root, `"Hello from Go"`, `"Hello again"`)
	deadline := time.Now().Add(60 * time.Second)
	for {
		if body, _ := get(base + "/api/hello"); strings.Contains(body, "Hello again") || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	close(stop)
	wg.Wait()
	t.Logf("across the restart: %d ok, %d failed", ok.Load(), failures.Load())
	// A request that reaches the old server just as it stops listening is
	// lost, and cannot be sent again safely; without the gateway's retries
	// every request in the gap would be. On a busy machine that can be the
	// one that each client has under way, but no more.
	if failures.Load() > clients || ok.Load() < 50 {
		t.Errorf("too many requests failed across the restart")
	}
	if code, out := httpCLI(t, root, "--since-build", "-n", "0", "--json"); code != 0 || !strings.Contains(out, "Hello again") {
		t.Errorf("since build: %.300s", out)
	}

	// Without containers too, up --wait returns only once the name works.
	bare := project(t, src, "gw-bare")
	if code, out := fp(t, state, bare, "up", "--wait"); code != 0 {
		t.Fatalf("up gw-bare: exit %d: %s", code, out)
	}
	if body, err := get(fmt.Sprintf("http://api.gw-bare.localhost:%d/api/hello", port)); err != nil || !strings.Contains(body, "Hello from Go") {
		t.Errorf("gw-bare right after up --wait: %q %v", body, err)
	}

	// Docker restarted: the gateway and the containers are down, and up has
	// them all back.
	if out, err := exec.Command("docker", "stop", "-t", "1", gw+"-traefik-1", runner.Project("gw-alpha")+"-files-1").CombinedOutput(); err != nil {
		t.Fatalf("%s", out)
	}
	files := fmt.Sprintf("http://files.gw-alpha.localhost:%d/", port)
	if _, err := get(files); err == nil {
		t.Fatal("the gateway still answers")
	}
	time.Sleep(500 * time.Millisecond) // for the event
	if code, out := fp(t, state, root, "up", "--wait"); code != 0 {
		t.Fatalf("up after a restart: %d %s", code, out)
	}
	body, err := get(files)
	for deadline := time.Now().Add(20 * time.Second); err != nil && time.Now().Before(deadline); body, err = get(files) {
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil || !strings.Contains(body, "files of gw-alpha") {
		t.Errorf("files after a restart: %q %v", body, err)
	}

	// Down with --purge takes everything, networks included, though the
	// gateway was on them.
	if code, out := fp(t, state, roots["gw-beta"], "down", "--purge"); code != 0 {
		t.Fatalf("down --purge: %d %s", code, out)
	}
	left, _ := exec.Command("docker", "network", "ls", "-q", "--filter", "label=com.docker.compose.project="+runner.Project("gw-beta")).Output()
	if err := exec.Command("docker", "volume", "inspect", plain).Run(); err != nil {
		t.Fatalf("the purge removed %s, which is not this worktree's", plain)
	}
	if err := exec.Command("docker", "volume", "inspect", runner.Project("gw-beta")+"_data").Run(); err == nil {
		t.Error("the purge left the worktree's own volume")
	}
	if got := containers(t, runner.Project("gw-beta")) + string(left); got != "" {
		t.Errorf("left behind: %q", got)
	}
	if _, err := get(fmt.Sprintf("http://api.gw-beta.localhost:%d/api/hello", port)); err == nil {
		t.Error("beta still answers")
	}
	if code, out := fp(t, state, src, "daemon", "stop"); code != 0 {
		t.Fatalf("daemon stop: %d %s", code, out)
	}
	if got := containers(t, gw); got != "" {
		t.Errorf("the gateway outlived the daemon: %q", got)
	}
}

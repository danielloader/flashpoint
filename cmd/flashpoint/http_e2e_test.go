//go:build unix

package main

import (
	"context"
	"encoding/json"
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
)

// proxied is project with the HTTP proxy on: the app listens on
// $FLASHPOINT_API_LISTEN, the proxy on the API port.
func proxied(t *testing.T, apiPort, webPort int) string {
	t.Helper()
	root := project(t, apiPort, webPort)
	cfg := "[api]\n" + apiCmds + "port = " + strconv.Itoa(apiPort) + "\nenv = { PORT = \"${FLASHPOINT_API_LISTEN}\" }\n\n" +
		"[web]\nport = " + strconv.Itoa(webPort) + "\ncommand = \"exec " + stubWebBin + " " + strconv.Itoa(webPort) + "\"\n\n" +
		"[watch]\ndebounce = \"50ms\"\n\n[http]\nproxy = true\nredact_fields = [\"token\"]\n"
	if err := os.WriteFile(filepath.Join(root, "flashpoint.toml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func httpCLI(t *testing.T, root string, args ...string) (int, string) {
	t.Helper()
	cmd := exec.Command(flashpointBin, append([]string{"http"}, args...)...)
	cmd.Dir = root
	out, _ := cmd.CombinedOutput()
	return cmd.ProcessState.ExitCode(), string(out)
}

func TestHTTPCapture(t *testing.T) {
	const apiPort, webPort = 8522, 5522
	root := proxied(t, apiPort, webPort)
	r := start(t, root)
	r.wait(t, "api ▸ ready in")
	base := "http://127.0.0.1:" + strconv.Itoa(apiPort)

	// Capture is off by default: the proxy only forwards.
	if body, err := get(base + "/api/hello"); err != nil || !strings.Contains(body, "Hello from Go") {
		t.Fatalf("through the proxy: %q %v", body, err)
	}
	if code, out := httpCLI(t, root, "status"); code != 0 || !strings.Contains(out, "http capture off") || !strings.Contains(out, ":"+strconv.Itoa(apiPort)+" → app :") {
		t.Fatalf("status: %d %s", code, out)
	}
	if code, out := httpCLI(t, root); code != 0 || strings.TrimSpace(out) != "" {
		t.Fatalf("recorded with capture off: %s", out)
	}

	if code, out := httpCLI(t, root, "on"); code != 0 || !strings.Contains(out, "http capture on") {
		t.Fatalf("on: %d %s", code, out)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(r.output(), "api ▸ http capture on") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(r.output(), "api ▸ http capture on") {
		t.Fatal("no log line for the toggle")
	}

	req, _ := http.NewRequest("GET", base+"/api/hello?token=s3cret", nil)
	req.Header.Set("Authorization", "Bearer s3cret")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if _, err := get(base + "/nope"); err == nil {
		t.Fatal("want a 404")
	}

	code, out := httpCLI(t, root, "--json")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != 0 || len(lines) != 2 {
		t.Fatalf("list: %d %s", code, out)
	}
	var first struct {
		ID       int64  `json:"id"`
		URL      string `json:"url"`
		Status   int    `json:"status"`
		Response struct {
			Body string `json:"body"`
		} `json:"response"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil || first.Status != 200 || !strings.Contains(first.Response.Body, "Hello from Go") {
		t.Fatalf("first: %+v %v", first, err)
	}
	if strings.Contains(out, "s3cret") {
		t.Fatalf("a secret reached the record: %s", out)
	}
	if code, out := httpCLI(t, root, "--failed"); code != 0 || !strings.Contains(out, "/nope  404") || strings.Contains(out, "/api/hello") {
		t.Fatalf("failed: %s", out)
	}
	code, out = httpCLI(t, root, "show", strconv.FormatInt(first.ID, 10))
	if code != 0 || !strings.Contains(out, "GET /api/hello?token=%5Bredacted%5D") || !strings.Contains(out, "Authorization: [redacted]") || !strings.Contains(out, "HTTP 200 OK") {
		t.Fatalf("show: %s", out)
	}
	if code, out := httpCLI(t, root, "--har"); code != 0 || !strings.Contains(out, `"version": "1.2"`) {
		t.Fatalf("har: %s", out)
	}

	// A restart behind the proxy: requests wait for the new server rather
	// than fail.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var failures, ok atomic.Int64
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for ctx.Err() == nil {
				if _, err := get(base + "/api/hello"); err != nil {
					failures.Add(1)
				} else {
					ok.Add(1)
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
	time.Sleep(100 * time.Millisecond)
	edit(t, root, `"Hello from Go"`, `"Hello via proxy"`)
	r.wait(t, "api ▸ ready in")
	time.Sleep(200 * time.Millisecond)
	cancel()
	wg.Wait()
	t.Logf("restart behind the proxy: %d ok, %d failed", ok.Load(), failures.Load())
	if n := failures.Load(); n > 0 {
		t.Fatalf("%d of %d requests failed across the restart; the proxy should hold them", n, n+ok.Load())
	}

	code, out = httpCLI(t, root, "--since-build", "-n", "0")
	if code != 0 || !strings.Contains(out, "/api/hello") || strings.Contains(out, "/nope") {
		t.Fatalf("since build: %s", out)
	}
	t.Logf("flashpoint http --since-build:\n%s", out)
	b, err := os.ReadFile(filepath.Join(root, ".flashpoint", "logs", "http.jsonl"))
	if err != nil || !strings.Contains(string(b), "Hello via proxy") {
		t.Fatalf("http.jsonl: %v", err)
	}

	if code, out := httpCLI(t, root, "off"); code != 0 || !strings.Contains(out, "http capture off") {
		t.Fatalf("off: %s", out)
	}
}

func TestHTTPWithoutProxy(t *testing.T) {
	const apiPort, webPort = 8523, 5523
	root := project(t, apiPort, webPort)
	r := start(t, root)
	r.wait(t, "api ▸ ready in")
	if code, out := httpCLI(t, root, "status"); code != exitError || !strings.Contains(out, "proxy = true") {
		t.Fatalf("status without the proxy: %d %s", code, out)
	}
	if code, out := httpCLI(t, root, "bogus"); code != exitUsage {
		t.Fatalf("bogus: %d %s", code, out)
	}
}

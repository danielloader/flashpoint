package daemon

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danielloader/flashpoint/internal/config"
)

// backend answers with its name and the Host it was asked for.
func backend(t *testing.T, name string) int {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "websocket" {
			conn, buf, _ := w.(http.Hijacker).Hijack()
			buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
			buf.Flush()
			line, _ := buf.ReadString('\n')
			conn.Write([]byte("echo " + line))
			conn.Close()
			return
		}
		fmt.Fprintf(w, "%s host=%s fwd=%s", name, r.Host, r.Header.Get("X-Forwarded-Host"))
	}))
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().(*net.TCPAddr).Port
}

func routed(t *testing.T) *httptest.Server {
	t.Helper()
	d := New(Options{})
	d.routerPort = 8000
	d.wts["demo"] = &worktree{Name: "demo", Root: "/src/demo", plan: &config.Plan{
		APIPort: backend(t, "api"),
		Web:     &config.WebPlan{Port: backend(t, "web")},
		Ports:   map[string]int{"portal_web": backend(t, "portal")},
	}}
	d.wts["apionly"] = &worktree{Name: "apionly", plan: &config.Plan{APIPort: backend(t, "apionly-api")}}
	srv := httptest.NewServer(d.router())
	t.Cleanup(srv.Close)
	return srv
}

func get(t *testing.T, srv *httptest.Server, host string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", srv.URL+"/x", nil)
	req.Host = host
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestRouterRoutesByHostname(t *testing.T) {
	srv := routed(t)
	for host, want := range map[string]string{
		"demo.localhost:8000":            "web host=demo.localhost:8000",
		"api.demo.localhost:8000":        "api host=api.demo.localhost:8000",
		"portal-web.demo.localhost:8000": "portal host=portal-web.demo.localhost:8000",
		"DEMO.localhost.:8000":           "web ",
		"apionly.localhost:8000":         "apionly-api ",
	} {
		code, body := get(t, srv, host)
		if code != 200 || !strings.HasPrefix(body, want) {
			t.Errorf("%s: %d %q, want %q", host, code, body, want)
		}
	}
	if _, body := get(t, srv, "api.demo.localhost:8000"); !strings.Contains(body, "fwd=api.demo.localhost:8000") {
		t.Errorf("X-Forwarded-Host missing: %q", body)
	}
}

func TestRouterListsWorktreesAndExplainsMisses(t *testing.T) {
	srv := routed(t)
	code, body := get(t, srv, "localhost:8000")
	if code != 200 || !strings.Contains(body, "http://demo.localhost:8000") || !strings.Contains(body, "http://portal-web.demo.localhost:8000") {
		t.Fatalf("index: %d\n%s", code, body)
	}
	code, body = get(t, srv, "nope.localhost:8000")
	if code != 404 || !strings.Contains(body, "Is <code>nope</code> up?") || !strings.Contains(body, "demo") {
		t.Fatalf("miss: %d\n%s", code, body)
	}
	if code, _ := get(t, srv, "missing.demo.localhost:8000"); code != 404 {
		t.Fatalf("unknown server: %d", code)
	}
}

func TestRouterPassesWebSockets(t *testing.T) {
	srv := routed(t)
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET /hmr HTTP/1.1\r\nHost: demo.localhost:8000\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
	r := bufio.NewReader(conn)
	status, _ := r.ReadString('\n')
	if !strings.Contains(status, "101") {
		t.Fatalf("status %q", status)
	}
	for {
		l, _ := r.ReadString('\n')
		if l == "\r\n" || l == "" {
			break
		}
	}
	fmt.Fprintf(conn, "ping\n")
	if l, _ := r.ReadString('\n'); l != "echo ping\n" {
		t.Fatalf("after upgrade: %q", l)
	}
}

func TestRouterBadGatewayWhenTheServerIsDown(t *testing.T) {
	d := New(Options{})
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	d.wts["down"] = &worktree{Name: "down", plan: &config.Plan{APIPort: dead}}
	srv := httptest.NewServer(d.router())
	defer srv.Close()
	if code, body := get(t, srv, "down.localhost"); code != 502 || !strings.Contains(body, "nothing answers") {
		t.Fatalf("%d %q", code, body)
	}
}

// Vite binds ::1 only, as Node resolves localhost there.
func TestRouterReachesIPv6OnlyServers(t *testing.T) {
	ln, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 loopback")
	}
	srv6 := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "v6") })}
	go srv6.Serve(ln)
	defer srv6.Close()
	d := New(Options{})
	d.wts["six"] = &worktree{Name: "six", plan: &config.Plan{APIPort: ln.Addr().(*net.TCPAddr).Port}}
	srv := httptest.NewServer(d.router())
	defer srv.Close()
	if code, body := get(t, srv, "six.localhost"); code != 200 || body != "v6" {
		t.Fatalf("%d %q", code, body)
	}
}

// A page whose domain rebinds to 127.0.0.1 sends its own Host: it gets
// neither the listing nor a worktree.
func TestRouterRefusesOtherHostnames(t *testing.T) {
	srv := routed(t)
	for _, host := range []string{"evil.example:8000", "demo.localhost.evil.example", "10.0.0.1:8000"} {
		code, body := get(t, srv, host)
		if code != http.StatusMisdirectedRequest || strings.Contains(body, "demo") {
			t.Errorf("%q: %d %q", host, code, body)
		}
	}
	for _, host := range []string{"localhost:8000", "127.0.0.1:8000", "[::1]:8000"} {
		if code, _ := get(t, srv, host); code != 200 {
			t.Errorf("%q: %d", host, code)
		}
	}
}

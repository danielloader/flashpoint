package daemon

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danielloader/flashpoint/internal/capture"
	"github.com/danielloader/flashpoint/internal/config"
	"github.com/danielloader/flashpoint/internal/event"
)

func testGateway(t *testing.T) (*gateway, *capture.Recorder) {
	t.Helper()
	d := New(Options{})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	g := &gateway{d: d, token: "secret", ln: ln, host: "host.docker.internal", either: "host.docker.internal", ports: config.Gateway{Web: 80, Postgres: 5432}}
	d.gw.Store(g)
	rec := capture.New(capture.Options{})
	plan := &config.Plan{
		Components: []config.ComponentPlan{
			{Name: "api", Build: "x", Run: "x", Port: 41000},
			{Name: "web", Run: "x", Port: 41001},
			{Name: "worker", Run: "x"},
		},
		Compose: &config.ComposePlan{Services: []config.Service{
			{Name: "postgres", Target: 5432, Kind: config.PostgresPort, Main: true, Port: 41004},
			{Name: "dex", Target: 5556, Kind: config.HTTPPort, Main: true, Port: 41005},
			{Name: "redis", Target: 6379, Kind: config.TCPPort, Main: true, Port: 41003},
		}},
	}
	d.wts["demo"] = &worktree{Name: "demo", Root: "/src/demo", rec: rec, plan: plan}
	d.wts["other"] = &worktree{Name: "other", plan: &config.Plan{Components: []config.ComponentPlan{{Name: "api", Run: "x", Port: 41010}}}}
	d.hub.sinkFor("demo").Status(event.Status{
		Components: []event.Component{{Name: "api", State: event.Ready, URL: "http://api.demo.localhost"}},
		Services:   []event.Service{{Name: "postgres", State: "unhealthy", Address: "postgres://app:pw@postgres.demo.localhost/app?sslmode=require"}},
	})
	return g, rec
}

func TestBuildInfo(t *testing.T) {
	const at = "https://github.com/danielloader/flashpoint/releases/tag/"
	for v, want := range map[string][2]string{
		"0.6.0-rc.5":        {"v0.6.0-rc.5", at + "v0.6.0-rc.5"}, // a release's binary
		"v0.6.0-rc.5":       {"v0.6.0-rc.5", at + "v0.6.0-rc.5"}, // go install
		"v1.2.3":            {"v1.2.3", at + "v1.2.3"},
		"v0.6.0-rc.5+dirty": {"v0.6.0-rc.5+dirty", ""},
		"v0.6.0-rc.3.0.20261229210000-aa10d1925555": {"v0.6.0-rc.3.0.20261229210000-aa10d1925555", ""},
		"dev": {"dev", ""},
		"":    {"", ""},
	} {
		if b := (BuildInfo{Version: v}); b.Shown() != want[0] || b.Release() != want[1] {
			t.Errorf("%q: %q %q, want %q", v, b.Shown(), b.Release(), want)
		}
	}
}

func ask(g *gateway, method, host, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = host
	w := httptest.NewRecorder()
	g.handler().ServeHTTP(w, r)
	return w
}

func TestRoutes(t *testing.T) {
	g, rec := testGateway(t)
	var c struct {
		HTTP struct {
			Routers map[string]struct {
				Rule, Service string
				Middlewares   []string
			}
			Services map[string]struct {
				LoadBalancer struct{ Servers []struct{ URL string } }
			}
		}
		TCP struct {
			Routers  map[string]struct{ Rule, Service string }
			Services map[string]struct {
				LoadBalancer struct{ Servers []struct{ Address string } }
			}
		}
	}
	load := func() {
		t.Helper()
		if err := json.Unmarshal(ask(g, "GET", "x", "/secret/rules", "").Body.Bytes(), &c); err != nil {
			t.Fatal(err)
		}
	}
	load()
	got := map[string]string{}
	for id, r := range c.HTTP.Routers {
		got[r.Rule] = c.HTTP.Services[r.Service].LoadBalancer.Servers[0].URL
		if strings.Contains(strings.Join(r.Middlewares, " "), "tap") {
			t.Errorf("%s is recorded with capture off", id)
		}
	}
	// Each name, and any in front of it.
	rule := func(host string) string {
		return "Host(`" + host + "`) || HostRegexp(`^.+\\." + strings.ReplaceAll(host, ".", "\\.") + "$`)"
	}
	for host, want := range map[string]string{
		"api.demo.localhost":  "http://host.docker.internal:41000",
		"web.demo.localhost":  "http://host.docker.internal:41001",
		"dex.demo.localhost":  "http://host.docker.internal:41005",
		"api.other.localhost": "http://host.docker.internal:41010",
	} {
		if got[rule(host)] != want {
			t.Errorf("%s goes to %q, want %q", host, got[rule(host)], want)
		}
	}
	if len(got) != 6 { // those, the listing and the version
		t.Errorf("routes %v", got)
	}
	pg := c.TCP.Routers["demo--postgres"]
	if pg.Rule != "HostSNI(`postgres.demo.localhost`)" || c.TCP.Services[pg.Service].LoadBalancer.Servers[0].Address != "host.docker.internal:41004" || len(c.TCP.Routers) != 1 {
		t.Errorf("tcp: %+v", c.TCP)
	}

	rec.SetCapture([]string{"api"})
	load()
	if mw := c.HTTP.Routers["demo--api"].Middlewares; len(mw) != 3 || mw[0] != "demo--api--tap" {
		t.Errorf("capture on: %q", mw)
	}
	if mw := c.HTTP.Routers["demo--web"].Middlewares; len(mw) != 1 {
		t.Errorf("web would be recorded too: %q", mw)
	}
}

func TestTapReachesTheWorktreesRecorder(t *testing.T) {
	g, rec := testGateway(t)
	rec.SetCapture([]string{"api"})
	for _, b := range []string{`{"id":"1","kind":"request","request":{"method":"GET","url":"/x"}}`, `{"id":"1","kind":"response","response":{"status":200}}`} {
		if w := ask(g, "POST", "x", "/secret/tap/demo/api", b); w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	}
	if rec.Store().Len() != 1 {
		t.Fatal("not recorded")
	}
	if w := ask(g, "POST", "x", "/secret/tap/nope/api", "{}"); w.Code != 404 {
		t.Errorf("unknown worktree: %d", w.Code)
	}
}

// Without the token nothing but the pages answer, and a page whose domain
// rebinds to 127.0.0.1 gets not even those.
func TestGatewayListener(t *testing.T) {
	g, _ := testGateway(t)
	w := ask(g, "GET", "localhost", "/", "")
	if b := w.Body.String(); w.Code != 200 || !strings.Contains(b, "http://api.demo.localhost") || !strings.Contains(b, `href="postgres://app:pw@postgres.demo.localhost/app?sslmode=require"`) || !strings.Contains(b, `bad">unhealthy`) || !strings.Contains(b, ">other<") {
		t.Errorf("every worktree: %d\n%s", w.Code, b)
	}
	w = ask(g, "GET", "demo.localhost", "/", "")
	if b := w.Body.String(); w.Code != 200 || !strings.Contains(b, "http://api.demo.localhost") || strings.Contains(b, ">other<") {
		t.Errorf("one worktree: %d\n%s", w.Code, b)
	}
	if w := ask(g, "GET", "api.nope.localhost", "/x", ""); w.Code != 404 || !strings.Contains(w.Body.String(), "Is <code>nope</code> up?") {
		t.Errorf("miss: %d\n%s", w.Code, w.Body)
	}
	if w := ask(g, "GET", "localhost", "/wrong/rules", ""); strings.Contains(w.Body.String(), "routers") {
		t.Error("routes served without the token")
	}
	for _, host := range []string{"evil.example:8000", "demo.localhost.evil.example", "10.0.0.1:8000"} {
		if w := ask(g, "GET", host, "/", ""); w.Code != http.StatusMisdirectedRequest || strings.Contains(w.Body.String(), "demo.localhost\"") {
			t.Errorf("%q: %d %q", host, w.Code, w.Body)
		}
	}
	// The catch-all brings a version's hostname here too, without the
	// header, and must not pass for that version's own route.
	if w := ask(g, "GET", genHost(0), "/secret/ping", ""); w.Body.String() != "" {
		t.Errorf("ping answered %q without the version's route", w.Body)
	}
}

// On Linux Traefik shares this machine's network: it must listen on
// loopback alone, and publish nothing.
func TestGatewayPerPlatform(t *testing.T) {
	g, _ := testGateway(t)
	g.reach("linux")
	g.ipv6 = true
	file := string(g.compose())
	for _, want := range []string{`"network_mode": "host"`, `WEB_ADDRESS": "127.0.0.1:80"`, `WEB6_ADDRESS": "[::1]:80"`, `POSTGRES_ADDRESS": "127.0.0.1:5432"`, `ENDPOINT": "http://127.0.0.1:`} {
		if !strings.Contains(file, want) {
			t.Errorf("linux lacks %s:\n%s", want, file)
		}
	}
	if strings.Contains(file, `"ports"`) || strings.Contains(file, `ADDRESS": ":`) {
		t.Errorf("linux listens beyond loopback:\n%s", file)
	}
	if strings.Contains(file, `"command"`) {
		t.Error("the token would show in the machine's process list")
	}
	routes, _ := json.Marshal(g.routes())
	for _, want := range []string{"http://localhost:41000", "http://localhost:41001", "http://127.0.0.1:41005", "127.0.0.1:41004"} {
		if !strings.Contains(string(routes), want) {
			t.Errorf("linux routes lack %s: %s", want, routes)
		}
	}
	g.reach("darwin")
	file = string(g.compose())
	for _, want := range []string{`"127.0.0.1:80:8000"`, `WEB_ADDRESS": ":8000"`, `ENDPOINT": "http://host.docker.internal:`, "host.docker.internal:host-gateway"} {
		if !strings.Contains(file, want) {
			t.Errorf("darwin lacks %s:\n%s", want, file)
		}
	}
}

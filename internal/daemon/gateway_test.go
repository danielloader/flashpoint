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
	d.gw = &gateway{d: d, token: "secret", ln: ln, host: "host.docker.internal", either: "host.docker.internal", ports: config.Gateway{Web: 8000, Postgres: 5432}}
	rec := capture.New(capture.Options{})
	d.wts["demo"] = &worktree{Name: "demo", Root: "/src/demo", rec: rec, plan: &config.Plan{
		APIPort: 41000, Web: &config.WebPlan{Port: 41001}, Ports: map[string]int{"portal_web": 41002},
		Services: []config.Service{
			{Name: "postgres", Target: 5432, Kind: config.PostgresPort, Main: true, Port: 41004},
			{Name: "dex", Target: 5556, Kind: config.HTTPPort, Main: true, Port: 41005},
			{Name: "redis", Target: 6379, Kind: config.TCPPort, Main: true, Port: 41003},
		},
	}}
	d.wts["apionly"] = &worktree{Name: "apionly", plan: &config.Plan{APIPort: 41010}}
	d.hub.sinkFor("demo").Status(event.Status{APIURL: "http://api.demo.localhost:8000", WebURL: "http://demo.localhost:8000", Web: event.WebReady})
	return d.gw, rec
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
		if tapped := strings.Contains(strings.Join(r.Middlewares, " "), "tap"); tapped {
			t.Errorf("%s is recorded with capture off", id)
		}
	}
	for rule, want := range map[string]string{
		"Host(`demo.localhost`)":                                "http://host.docker.internal:41001",
		"Host(`api.demo.localhost`)":                            "http://host.docker.internal:41000",
		"Host(`portal-web.demo.localhost`)":                     "http://host.docker.internal:41002",
		"Host(`dex.demo.localhost`)":                            "http://host.docker.internal:41005",
		"Host(`apionly.localhost`)":                             "http://host.docker.internal:41010",
		"Host(`127.0.0.1`) && PathPrefix(`/_flashpoint/demo/`)": "http://host.docker.internal:41000",
	} {
		if got[rule] != want {
			t.Errorf("%s goes to %q, want %q", rule, got[rule], want)
		}
	}
	pg := c.TCP.Routers["demo--postgres"]
	if pg.Rule != "HostSNI(`postgres.demo.localhost`)" || c.TCP.Services[pg.Service].LoadBalancer.Servers[0].Address != "host.docker.internal:41004" {
		t.Errorf("postgres: %+v", c.TCP)
	}
	if len(c.TCP.Routers) != 1 {
		t.Errorf("redis cannot be routed by name: %+v", c.TCP.Routers)
	}

	rec.SetCapture(true)
	load()
	if mw := c.HTTP.Routers["demo--api"].Middlewares; len(mw) != 2 || mw[0] != "demo--tap" {
		t.Errorf("capture on: %q", mw)
	}
	if mw := c.HTTP.Routers["demo--"].Middlewares; len(mw) != 0 {
		t.Errorf("the web server's requests would be recorded: %q", mw)
	}
}

func TestTapReachesTheWorktreesRecorder(t *testing.T) {
	g, rec := testGateway(t)
	rec.SetCapture(true)
	for _, b := range []string{`{"id":"1","kind":"request","request":{"method":"GET","url":"/x"}}`, `{"id":"1","kind":"response","response":{"status":200}}`} {
		if w := ask(g, "POST", "x", "/secret/tap/demo", b); w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	}
	if rec.Store().Len() != 1 {
		t.Fatal("not recorded")
	}
	if w := ask(g, "POST", "x", "/secret/tap/nope", "{}"); w.Code != 404 {
		t.Errorf("unknown worktree: %d", w.Code)
	}
}

// Without the token nothing but the listing answers, and a page whose
// domain rebinds to 127.0.0.1 gets not even that.
func TestGatewayListener(t *testing.T) {
	g, _ := testGateway(t)
	if w := ask(g, "GET", "localhost:8000", "/", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "http://portal-web.demo.localhost:8000") || !strings.Contains(w.Body.String(), "postgres.demo.localhost:5432") {
		t.Errorf("listing: %d\n%s", w.Code, w.Body)
	}
	if w := ask(g, "GET", "api.nope.localhost:8000", "/x", ""); w.Code != 404 || !strings.Contains(w.Body.String(), "Is <code>nope</code> up?") {
		t.Errorf("miss: %d\n%s", w.Code, w.Body)
	}
	if w := ask(g, "GET", "localhost", "/wrong/rules", ""); strings.Contains(w.Body.String(), "routers") {
		t.Error("routes served without the token")
	}
	for _, host := range []string{"evil.example:8000", "demo.localhost.evil.example", "10.0.0.1:8000"} {
		if w := ask(g, "GET", host, "/", ""); w.Code != http.StatusMisdirectedRequest || strings.Contains(w.Body.String(), "demo.localhost:") {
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
	for _, want := range []string{`"network_mode": "host"`, `WEB_ADDRESS": "127.0.0.1:8000"`, `WEB6_ADDRESS": "[::1]:8000"`, `POSTGRES_ADDRESS": "127.0.0.1:5432"`, `ENDPOINT": "http://127.0.0.1:`} {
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
	for _, want := range []string{`"127.0.0.1:8000:8000"`, `WEB_ADDRESS": ":8000"`, `ENDPOINT": "http://host.docker.internal:`, "host.docker.internal:host-gateway"} {
		if !strings.Contains(file, want) {
			t.Errorf("darwin lacks %s:\n%s", want, file)
		}
	}
}

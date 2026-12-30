package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/danielloader/flashpoint/internal/capture"
	"github.com/danielloader/flashpoint/internal/config"
	"github.com/danielloader/flashpoint/internal/event"
	"github.com/danielloader/flashpoint/internal/gitstate"
	"github.com/danielloader/flashpoint/internal/pull"
	"github.com/danielloader/flashpoint/internal/runner"
	"github.com/danielloader/flashpoint/internal/usage"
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
	if b := w.Body.String(); w.Code != 200 || !strings.Contains(b, "http://api.demo.localhost") || !strings.Contains(b, `href="postgres://app:pw@postgres.demo.localhost/app?sslmode=require"`) || !strings.Contains(b, `bg-danger"></span>unhealthy`) || !strings.Contains(b, ">other<") {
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

func TestPageSaysAWorktreeIsSuspended(t *testing.T) {
	g, _ := testGateway(t)
	g.d.kept = []keptWorktree{{UpRequest: UpRequest{Name: "idle", Root: t.TempDir(), Suspended: true}}}
	for host, want := range map[string]string{
		"localhost":          `bg-secondary"></span>suspended`,
		"idle.localhost":     `bg-secondary"></span>suspended`,
		"api.idle.localhost": "<code>idle</code> is suspended: <code>flashpoint up</code> in it resumes it",
		"api.none.localhost": "Is <code>none</code> up?",
	} {
		if body := ask(g, "GET", host, "/", "").Body.String(); !strings.Contains(body, want) {
			t.Errorf("%s: no %q in:\n%s", host, want, body)
		}
	}
}

// Only a click on flashpoint's own page suspends and resumes.
func TestPageButton(t *testing.T) {
	g, _ := testGateway(t)
	d := g.d
	close(d.ready)
	d.kept = []keptWorktree{{UpRequest: UpRequest{Name: "idle", Root: t.TempDir()}, why: "no Docker"}}
	d.opts.StateDir = t.TempDir()
	post := func(host, origin, token, path string) int {
		r := httptest.NewRequest("POST", path, nil)
		r.Host = host
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		r.Header.Set(tokenHeader, token)
		w := httptest.NewRecorder()
		g.handler().ServeHTTP(w, r)
		return w.Code
	}
	const suspend = "/worktrees/idle/suspend"
	for _, c := range []struct{ what, host, origin, token string }{
		{"another site", "localhost", "https://evil.example", d.pageToken},
		{"a component's page", "localhost", "http://api.demo.localhost", d.pageToken},
		{"another port", "localhost", "http://localhost:3000", d.pageToken},
		{"no origin", "localhost", "", d.pageToken},
		{"a component's name", "api.idle.localhost", "http://api.idle.localhost", d.pageToken},
		{"a rebound name", "evil.example", "http://evil.example", d.pageToken},
		{"no token", "localhost", "http://localhost", ""},
		{"the wrong token", "localhost", "http://localhost", "x"},
	} {
		if code := post(c.host, c.origin, c.token, suspend); code != http.StatusForbidden || d.kept[0].Suspended {
			t.Errorf("%s: %d, suspended %v", c.what, code, d.kept[0].Suspended)
		}
	}
	run := d.queues.join(LeaseRequest{Key: TestKey, Worktree: "idle"}, 0)
	cancel := fmt.Sprintf("/queues/%d/cancel", run.id)
	if !strings.Contains(ask(g, "GET", "localhost", "/", "").Body.String(), fmt.Sprintf(`data-do="cancel" data-name="%d"`, run.id)) {
		t.Error("no button to cancel a run")
	}
	if code := post("localhost", "http://api.demo.localhost", d.pageToken, cancel); code != http.StatusForbidden || run.cancelled {
		t.Errorf("a component's page cancels: %d", code)
	}
	if code := post("localhost", "http://localhost", d.pageToken, cancel); code != http.StatusNoContent || !run.cancelled {
		t.Errorf("cancel: %d", code)
	}
	d.queues.leave(run)
	if code := post("localhost", "http://localhost", d.pageToken, cancel); code != http.StatusConflict {
		t.Errorf("cancel what has ended: %d", code)
	}
	if code := post("localhost", "http://localhost", d.pageToken, "/worktrees/idle/down"); code != http.StatusNotFound {
		t.Errorf("down: %d", code)
	}
	if code := post("idle.localhost", "http://idle.localhost", d.pageToken, suspend); code != http.StatusNoContent || !d.kept[0].Suspended {
		t.Errorf("its own page: %d, suspended %v", code, d.kept[0].Suspended)
	}

	// The token is on the pages with buttons, and on no component's name.
	for host, want := range map[string]bool{"localhost": true, "idle.localhost": true, "api.idle.localhost": false, "127.0.0.1": false} {
		w := ask(g, "GET", host, "/", "")
		if got := strings.Contains(w.Body.String(), d.pageToken); got != want || strings.Contains(w.Body.String(), "<button") != want {
			t.Errorf("%s: token on the page %v, want %v", host, got, want)
		}
		if !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
			t.Errorf("%s can be framed", host)
		}
	}
}

func TestPageStyle(t *testing.T) {
	g, _ := testGateway(t)
	page := ask(g, "GET", "localhost", "/", "").Body.String()
	if !strings.Contains(page, `href="`+stylePath+`"`) || strings.Contains(page, "//cdn") {
		t.Errorf("the page's style is not its own:\n%s", page)
	}
	w := ask(g, "GET", "localhost", stylePath, "")
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/css") || !strings.Contains(w.Header().Get("Cache-Control"), "immutable") || !strings.Contains(w.Body.String(), "Bootstrap") {
		t.Errorf("style: %d %v", w.Code, w.Header())
	}
}

func TestChart(t *testing.T) {
	now := time.Now()
	at := func(ago time.Duration, cpu float64, mb uint64) usage.Sample {
		return usage.Sample{At: now.Add(-ago), CPU: cpu, Mem: mb << 20}
	}
	u := Usage{CPU: 9.96, Mem: 1500 << 20, samples: []usage.Sample{
		at(5*time.Minute, 0, 1000), at(5*time.Minute-3*time.Second, 200, 1000), // then nobody looked
		at(3*time.Second, 100, 1000), at(0, 9.96, 1500),
	}}
	cpu, mem := string(u.CPUChart()), string(u.MemChart())
	_, line, _ := strings.Cut(cpu, `stroke-linecap="round" d="`)
	// Left edge at zero, the peak at the top, a gap, and now at the right.
	if !strings.HasPrefix(line, "M1.5 22.5L2.4 1.5M93.6 12.0L94.5 ") || strings.Count(line, "M") != 2 {
		t.Errorf("line %s", line)
	}
	if !strings.Contains(cpu, "now 10% of a core, at most 200%") || !strings.Contains(mem, "now 1.5 GB, at most 1.5 GB") {
		t.Errorf("titles:\n%s\n%s", cpu, mem)
	}
	if u := (Usage{CPU: 0.04, Mem: 48<<20 + 1<<19}); u.CPUText() != "0.0%" || u.MemText() != "49 MB" {
		t.Errorf("%s %s", u.CPUText(), u.MemText())
	}
}

func TestPageShowsAStacksTotal(t *testing.T) {
	in := Info{Name: "a", Usage: map[string]Usage{"api": {CPU: 0.2, Mem: 49 << 20}, "db": {CPU: 2.3, Mem: 1000 << 20}},
		Status: runner.StatusDoc{Components: []runner.ComponentStatus{{Name: "api", State: "ready"}}}}
	var page bytes.Buffer
	if err := indexPage.Execute(&page, obj{"Rows": []Info{in}}); err != nil {
		t.Fatal(err)
	}
	head, _, _ := strings.Cut(page.String(), "<ul")
	if !strings.Contains(head, ">2.5%<") || !strings.Contains(head, ">1.0 GB<") {
		t.Errorf("no total in:\n%s", head)
	}
	// Nothing to add up in one that is suspended.
	page.Reset()
	in.Status, in.Usage = runner.StatusDoc{State: "suspended"}, nil
	if err := indexPage.Execute(&page, obj{"Rows": []Info{in}}); err != nil || strings.Contains(page.String(), "Memory") {
		t.Errorf("a suspended one: %v\n%s", err, page.String())
	}
}

func TestTargets(t *testing.T) {
	d := New(Options{})
	d.hub.sinkFor("a").Status(event.Status{
		Components: []event.Component{{Name: "api", Pids: []int{7, 8}, Spent: time.Second, State: event.Building}, {Name: "crashed"}},
		Services:   []event.Service{{Name: "s3", Service: "s3"}, {Name: "s3-9001", Service: "s3"}},
	})
	l := d.queues.join(LeaseRequest{Key: TestKey, Worktree: "a"}, 99)
	defer d.queues.leave(l)
	want := []usage.Target{{Worktree: "a", Name: "[1]", Pids: []int{99}, Busy: true, Tests: true},
		{Worktree: "a", Name: "api", Pids: []int{7, 8}, Spent: time.Second, Busy: true}, {Worktree: "a", Name: "s3", Project: "fp-a"}}
	if got := d.targets(); len(got) != 4 || !reflect.DeepEqual(got[:3], want) {
		t.Errorf("targets %+v", got)
	}
}

func TestPageShowsQueues(t *testing.T) {
	g, _ := testGateway(t)
	for _, key := range []string{TestKey, "e2e"} {
		for _, wt := range []string{"demo", "x", "other"} {
			l := g.d.queues.join(LeaseRequest{Key: key, Worktree: wt, Max: 2}, 0)
			defer g.d.queues.leave(l)
		}
	}
	for host, want := range map[string]string{"demo.localhost": "bg-primary\"></span>running<", "other.localhost": "bg-secondary\"></span>queued #1<"} {
		if b := ask(g, "GET", host, "/", "").Body.String(); strings.Count(b, want) != 2 || !strings.Contains(b, ">e2e</span>") || strings.Index(b, ">e2e</span>") > strings.Index(b, ">test</span>") || strings.Index(b, ">e2e</span>") < strings.LastIndex(b, "</li>") {
			t.Errorf("%s: queues are not on the page:\n%s", host, b)
		}
	}
}

func TestPageShowsSlots(t *testing.T) {
	g, _ := testGateway(t)
	g.d.opts.Queues = map[string]int{"lint": 4}
	g.d.queues.limits = g.d.opts.Queues
	g.d.wts["demo"].plan.Queues = map[string]int{"e2e": 1, "lint": 9}
	for _, wt := range []string{"demo", "other", "x"} {
		l := g.d.queues.join(LeaseRequest{Key: "e2e", Worktree: wt, Config: 1}, 0)
		defer g.d.queues.leave(l)
	}
	got := map[string][4]int{}
	for _, r := range g.d.queueTable() {
		got[r.Key] = [4]int{r.Used, r.Max, r.Free, len(r.Waiting)}
	}
	if want := map[string][4]int{"default": {0, 2, 2, 0}, "e2e": {1, 1, 0, 2}, "lint": {0, 4, 4, 0}, "test": {0, 1, 1, 0}}; !maps.Equal(got, want) {
		t.Errorf("queues %v, want %v", got, want)
	}
	lines := func(q QueueRow) string {
		var out []string
		for _, l := range q.Lines() {
			out = append(out, strings.TrimSpace(l.Place+" "+l.State+" "+l.Worktree))
		}
		return strings.Join(append(out, q.More()), "; ")
	}
	for _, r := range g.d.queueTable() {
		if want := "1 running demo; #1 waiting other; #2 waiting x; "; r.Key == "e2e" && lines(r) != want {
			t.Errorf("e2e: %q, want %q", lines(r), want)
		}
	}
	long := QueueRow{Queue: Queue{Max: 9, Running: make([]Holder, 1), Waiting: make([]Holder, 7)}, Used: 1, Free: 8}
	if got := lines(long); strings.Count(got, "available") != 6 || !strings.HasSuffix(got, "3 more available, 2 more waiting") {
		t.Errorf("a long one: %q", got)
	}
	// A run inside another's is measured, but not added up twice.
	inner := g.d.queues.join(LeaseRequest{Key: "inner", Worktree: "demo", Nested: true}, 5)
	defer g.d.queues.leave(inner)
	if q := g.d.queues.snapshot(); !slices.ContainsFunc(q, func(q Queue) bool { return q.Key == "inner" && q.Running[0].nested }) {
		t.Errorf("not nested: %+v", q)
	}
	g.d.queues.leave(inner)
	home := ask(g, "GET", "localhost", "/", "").Body.String()
	if strings.Count(home, "<table") != 4 || !strings.Contains(home, "1 of 1 used") || !strings.Contains(home, "2 waiting") || strings.Contains(home, "card-footer") {
		t.Errorf("every worktree's page:\n%s", home)
	}
	if one := ask(g, "GET", "demo.localhost", "/", "").Body.String(); strings.Contains(one, "<table") || !strings.Contains(one, "card-footer") {
		t.Errorf("one worktree's page:\n%s", one)
	}
}

// TestDemoPage renders the page for a made-up project. With FLASHPOINT_PAGE
// set it writes the page there, which is how docs/worktrees.png is made.
func TestDemoPage(t *testing.T) {
	const pg = "postgres://shop:shop@postgres.%s.localhost/shop?sslmode=require"
	row := func(name, api, detail string, ago time.Duration, git gitstate.State, pr *pull.Request) Info {
		since := time.Now().Add(-ago)
		at := func(c string) string { return "http://" + c + "." + name + ".localhost" }
		use := func(cpu, mem, busy, disk float64) Usage {
			var l []usage.Sample
			for i := range 100 {
				x := float64(i) + float64(len(name))*7
				s := usage.Sample{At: time.Now().Add(-time.Duration(99-i) * usage.Every)}
				s.CPU = cpu * (1 + 0.5*math.Sin(x/3) + 0.4*math.Sin(x*1.7))
				if i%41 > 36 {
					s.CPU += busy
					s.Disk = disk * 1e6
				}
				s.Disk += 1e4 * disk * (1 + math.Sin(x*2.3))
				s.Mem = uint64(mem * (1 + 0.12*math.Sin(x/17) + 0.02*math.Sin(x)) * (1 << 20))
				l = append(l, s)
			}
			last := l[len(l)-1]
			return Usage{CPU: last.CPU, Mem: last.Mem, Disk: last.Disk, samples: l}
		}
		return Info{Usage: map[string]Usage{"api": use(3, 48, 210, 38), "web": use(1, 145, 25, 2), "dex": use(0.2, 14, 0, 0), "postgres": use(4, 80, 12, 6), "[1]": use(160, 620, 90, 14)},
			Name: name, Root: "/src/shop.wt/" + name, URL: "http://" + name + ".localhost", Git: &git, Pull: pr,
			Status: runner.StatusDoc{
				Components: []runner.ComponentStatus{
					{Name: "api", State: api, Detail: detail, URL: at("api"), BuildMs: 1130, ReloadMs: 42, Since: since},
					{Name: "web", State: "ready", URL: at("web"), Since: time.Now().Add(-2 * time.Hour)},
				},
				Services: []event.Service{
					{Name: "dex", State: "ready", Address: at("dex")},
					{Name: "postgres", State: "ready", Health: "healthy", Address: fmt.Sprintf(pg, name)},
				},
			}}
	}
	pr := func(n int, title, state, checks string) *pull.Request {
		return &pull.Request{Number: n, Title: title, URL: fmt.Sprintf("https://github.com/example/shop/pull/%d", n), State: state, Checks: checks}
	}
	var page bytes.Buffer
	rows := []Info{
		row("feat-auth", "ready", "", 12*time.Second, gitstate.State{Branch: "feat/auth", Changed: 3, Unpushed: 2, Counted: true}, pr(42, "Sign in with a passkey", "draft", "passing")),
		row("fix-cart", "ready", "", 25*time.Minute, gitstate.State{Branch: "fix/cart", Counted: true}, pr(47, "Keep the cart after sign-in", "open", "pending")),
		row("spike-search", "build failed", "./search/index.go:41:2: undefined: tokenizer", 40*time.Second, gitstate.State{Branch: "spike/search", Changed: 8, Counted: true}, nil),
	}
	rows[1].Queues = []QueueRun{{Key: "e2e", State: "done", Since: time.Now().Add(-6 * time.Minute), Times: "waited 310ms · ran 52.4s", tone: "success"},
		{Key: TestKey, State: "running", Since: time.Now().Add(-48 * time.Second), Times: "waited 1m12s", tone: "primary"}}
	suite, browser := rows[1].Usage["[1]"], rows[2].Usage["[1]"]
	delete(rows[0].Usage, "[1]")
	if err := indexPage.Execute(&page, obj{"Token": "x", "Style": stylePath, "Queues": []QueueRow{
		{Queue: Queue{Key: DefaultKey, Max: 2}, Free: 2},
		{Queue: Queue{Key: "e2e", Max: 1, Running: []Holder{{ID: 1, Worktree: "spike-search", Since: time.Now().Add(-21 * time.Second)}}, Waiting: []Holder{{ID: 3, Worktree: "feat-auth", Since: time.Now().Add(-14 * time.Second)}, {ID: 4, Worktree: "fix-cart", Since: time.Now().Add(-3 * time.Second)}}}, Used: 1, usage: map[uint64]Usage{1: browser}},
		{Queue: Queue{Key: TestKey, Max: 2, Running: []Holder{{ID: 2, Worktree: "fix-cart", Since: time.Now().Add(-48 * time.Second), WaitedMs: 72000}}}, Used: 1, Free: 1, usage: map[uint64]Usage{2: suite}},
	}, "Build": BuildInfo{Version: "0.6.0"}, "Rows": rows}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"3 uncommitted", "2 not pushed", "committed and pushed", "undefined: tokenizer", "#42", "releases/tag/v0.6.0", "CPU over the last 5 minutes", "Health check: healthy"} {
		if !strings.Contains(page.String(), want) {
			t.Errorf("no %q in the page", want)
		}
	}
	if path := os.Getenv("FLASHPOINT_PAGE"); path != "" {
		// With its style inside, it can be opened as a file.
		whole := strings.Replace(page.String(), `<link rel="stylesheet" href="`+stylePath+`">`, "<style>"+string(pageStyle)+"</style>", 1)
		if err := os.WriteFile(path, []byte(whole), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// With the usual port taken the gateway is on another, and on the same one
// the next time; not if the port was asked for.
func TestGatewayTakesAnotherPort(t *testing.T) {
	hold := func() (net.Listener, int) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		return ln, ln.Addr().(*net.TCPAddr).Port
	}
	_, web := hold()
	pg, postgres := hold()
	state := t.TempDir()
	open := func(fallBack bool) (*gateway, error) {
		o := Options{StateDir: state, RouterPort: web, PostgresPort: postgres}
		o.FallBack.Web, o.FallBack.Postgres = fallBack, fallBack
		g := &gateway{d: New(o)}
		return g, g.takePorts()
	}
	var pe *runner.PortError
	if _, err := open(false); !errors.As(err, &pe) || pe.Port != web {
		t.Errorf("a port that was asked for: %v", err)
	}
	g, err := open(true)
	if err != nil || g.ports.Web < otherWeb || g.ports.Postgres < otherPostgres || len(g.moved) != 2 {
		t.Fatalf("ports %+v %v, %q", g.ports, err, g.moved)
	}
	if want := fmt.Sprintf("has port %d, so every worktree's address is on %d instead", web, g.ports.Web); !strings.Contains(g.moved[0], want) {
		t.Errorf("says %q, want %q", g.moved[0], want)
	}
	if got := g.ports.URL("web.alpha.localhost"); got != fmt.Sprintf("http://web.alpha.localhost:%d", g.ports.Web) {
		t.Errorf("address %s", got)
	}
	again, err := open(true)
	if err != nil || again.ports != g.ports {
		t.Errorf("then %+v %v, not %+v", again.ports, err, g.ports)
	}
	// Remembered, but in use now: yet another.
	busy, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", g.ports.Web))
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	pg.Close()
	third, err := open(true)
	if err != nil || third.ports.Web == g.ports.Web || third.ports.Postgres != postgres || len(third.moved) != 1 {
		t.Errorf("third: %+v %v, %q", third.ports, err, third.moved)
	}
}

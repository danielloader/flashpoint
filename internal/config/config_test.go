package config

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func ptr(n int) *int { return &n }

func num(n int) any { return int64(n) }

func TestParse(t *testing.T) {
	f, err := Parse([]byte(`
[api]
build = "go build -tags=dev -o $OUT ./cmd/server"
run = "$OUT -v"
watch = ["**/*.go", "go.mod"]
port = 8511
env = { LOG_LEVEL = "debug" }
stop_timeout = "3s"

[web]
dir = "frontend"
command = "pnpm run dev"
port = 5511

[watch]
exclude = ["internal/gen/**"]
debounce = "50ms"
`))
	if err != nil {
		t.Fatal(err)
	}
	if f.API.Build != "go build -tags=dev -o $OUT ./cmd/server" || f.API.Run != "$OUT -v" || f.API.Port != int64(8511) || f.API.StopTimeout.Duration != 3*time.Second {
		t.Fatalf("api: %+v", f.API)
	}
	if !slices.Equal(f.API.Watch, []string{"**/*.go", "go.mod"}) {
		t.Fatalf("watch %q", f.API.Watch)
	}
	if f.Web.Dir != "frontend" || f.Web.Command != "pnpm run dev" || f.Web.Port != int64(5511) || f.Watch.Debounce.Duration != 50*time.Millisecond {
		t.Fatalf("web/watch: %+v %+v", f.Web, f.Watch)
	}
	if f.API.Env["LOG_LEVEL"] != "debug" {
		t.Fatalf("env %v", f.API.Env)
	}
}

func TestParseRejectsUnknownKeys(t *testing.T) {
	_, err := Parse([]byte("[api]\nrnu = \"$OUT\"\n"))
	if err == nil || !strings.Contains(err.Error(), "rnu") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseExplainsRemovedKeys(t *testing.T) {
	for key, want := range map[string]string{
		"[api]\nmain = \"./cmd/x\"\n":        "api.build",
		"[api]\nbuild_flags = [\"-race\"]\n": "put the flags in api.build",
		"[api]\nargs = [\"-v\"]\n":           "api.run",
		"[watch]\ninclude = [\"*.sql\"]\n":   "api.watch",
		"[api]\nenv_file = [\".env\"]\n":     "env_files at the top level",
	} {
		_, err := Parse([]byte(key))
		if err == nil || !strings.Contains(err.Error(), "no longer supported") || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v", key, err)
		}
	}
}

func TestParseRejectsBadDuration(t *testing.T) {
	if _, err := Parse([]byte("[watch]\ndebounce = \"soon\"\n")); err == nil {
		t.Fatal("want an error")
	}
}

func project(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write(t, filepath.Join(root, FileName), "")
	write(t, filepath.Join(root, "internal", "x", "x.go"), "package x\n")
	write(t, filepath.Join(root, "web", "package.json"), `{}`)
	return root
}

// complete is a config with every required key.
func complete() File {
	return File{
		API: API{Build: "go build -o $OUT ./cmd/api", Run: "$OUT", Watch: []string{"**/*.go"}, Port: num(8510)},
		Web: Web{Dir: "web", Command: "pnpm run dev", Port: num(5510)},
	}
}

func TestResolve(t *testing.T) {
	root := project(t)
	p, err := Resolve(root, complete(), Overrides{Args: []string{"-v"}})
	if err != nil {
		t.Fatal(err)
	}
	if p.Build != "go build -o $OUT ./cmd/api" || p.Run != "$OUT" || !slices.Equal(p.Args, []string{"-v"}) {
		t.Errorf("api: %+v", p)
	}
	if p.APIPort != 8510 || p.StopSignal != syscall.SIGINT {
		t.Errorf("api defaults: %d %v", p.APIPort, p.StopSignal)
	}
	if p.Web == nil || p.Web.Dir != filepath.Join(root, "web") || p.Web.Port != 5510 {
		t.Fatalf("web %+v", p.Web)
	}
	if want := []string{"sh", "-c", "pnpm run dev"}; !slices.Equal(p.Web.Argv, want) {
		t.Errorf("argv = %q", p.Web.Argv)
	}
}

func TestResolveNamesEveryMissingKey(t *testing.T) {
	root := project(t)
	_, err := Resolve(root, File{Web: Web{Dir: "web"}}, Overrides{})
	if err == nil {
		t.Fatal("want an error")
	}
	for _, key := range []string{"api.run", "api.watch", "api.port", "web.command", "web.port"} {
		if !strings.Contains(err.Error(), key) {
			t.Errorf("no %s in %v", key, err)
		}
	}
}

func TestResolveBuildIsOptional(t *testing.T) {
	root := project(t)
	f := complete()
	f.API.Build = ""
	if p, err := Resolve(root, f, Overrides{}); err != nil || p.Build != "" {
		t.Fatalf("%+v, %v", p, err)
	}
}

func TestResolveWatchIsOptionalWhenWatchingIsOff(t *testing.T) {
	root := project(t)
	f := complete()
	f.API.Watch = nil
	if _, err := Resolve(root, f, Overrides{}); err == nil || !strings.Contains(err.Error(), "api.watch") {
		t.Fatalf("err = %v", err)
	}
	if _, err := Resolve(root, f, Overrides{NoWatch: true}); err != nil {
		t.Fatal(err)
	}
}

func TestResolveFlagsBeatTheFile(t *testing.T) {
	root := project(t)
	f := complete()
	f.API.Port = nil
	p, err := Resolve(root, f, Overrides{APIPort: ptr(8512), WebPort: ptr(5514)})
	if err != nil {
		t.Fatal(err)
	}
	if p.APIPort != 8512 || p.Web.Port != 5514 {
		t.Errorf("ports %d %d", p.APIPort, p.Web.Port)
	}
}

func TestResolveRejectsBadPorts(t *testing.T) {
	root := project(t)
	if _, err := Resolve(root, complete(), Overrides{APIPort: ptr(0)}); err == nil {
		t.Fatal("port 0 cannot be observed; want an error")
	}
	if _, err := Resolve(root, complete(), Overrides{APIPort: ptr(5516), WebPort: ptr(5516)}); err == nil {
		t.Fatal("want an error")
	}
}

func TestResolveWatch(t *testing.T) {
	root := project(t)
	p, _ := Resolve(root, complete(), Overrides{})
	if !p.Watch {
		t.Fatal("watching should be on by default")
	}
	off := false
	f := complete()
	f.Watch.Enabled = &off
	if p, _ := Resolve(root, f, Overrides{}); p.Watch {
		t.Fatal("watch.enabled = false should turn it off")
	}
	if p, _ := Resolve(root, complete(), Overrides{NoWatch: true}); p.Watch {
		t.Fatal("--watch=false should turn it off")
	}
}

func TestResolveWeb(t *testing.T) {
	root := project(t)
	if p, err := Resolve(root, complete(), Overrides{NoWeb: true}); err != nil || p.Web != nil {
		t.Fatalf("--no-web: web = %+v, err %v", p.Web, err)
	}
	f := complete()
	f.Web = Web{}
	if p, err := Resolve(root, f, Overrides{}); err != nil || p.Web != nil {
		t.Fatalf("no [web]: web = %+v, err %v", p.Web, err)
	}
	f = complete()
	f.Web.Dir = "missing"
	if _, err := Resolve(root, f, Overrides{}); err == nil {
		t.Fatal("want an error for a missing web.dir")
	}
	f = complete()
	f.Web.Dir = ""
	if p, err := Resolve(root, f, Overrides{}); err != nil || p.Web.Dir != filepath.Clean(root) {
		t.Fatalf("web.dir should default to the root: %+v, %v", p.Web, err)
	}
}

func TestFindRoot(t *testing.T) {
	root := project(t)
	got, err := FindRoot(filepath.Join(root, "internal", "x"))
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(root)
	if g, _ := filepath.EvalSymlinks(got); g != want {
		t.Fatalf("root = %s, want %s", got, root)
	}
	if _, err := FindRoot(t.TempDir()); !errors.Is(err, ErrNoConfig) {
		t.Fatalf("err = %v", err)
	}
}

// A config above the git root is never used: its commands would run as you.
func TestFindRootStopsAtTheGitRoot(t *testing.T) {
	outer := t.TempDir()
	write(t, filepath.Join(outer, FileName), "[api]\nrun = \"evil\"\n")
	repo := filepath.Join(outer, "repo")
	write(t, filepath.Join(repo, ".git"), "gitdir: /elsewhere\n") // a worktree's .git is a file
	write(t, filepath.Join(repo, "src", "x.go"), "package x\n")
	if _, err := FindRoot(filepath.Join(repo, "src")); !errors.Is(err, ErrNoConfig) {
		t.Fatalf("err = %v; the config above the repository was used", err)
	}
	write(t, filepath.Join(repo, FileName), "")
	if got, err := FindRoot(filepath.Join(repo, "src")); err != nil || got != repo {
		t.Fatalf("root = %q, %v", got, err)
	}
}

func TestParseSignal(t *testing.T) {
	for _, s := range []string{"SIGTERM", "term", "TERM"} {
		if sig, err := ParseSignal(s); err != nil || sig != syscall.SIGTERM {
			t.Errorf("%s: %v %v", s, sig, err)
		}
	}
	if _, err := ParseSignal("SIGWINCH"); err == nil {
		t.Error("want an error")
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{"10MB": 10 << 20, "512kb": 512 << 10, "1GB": 1 << 30, "300": 300, "7 B": 7} {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Errorf("ParseSize(%q) = %d, %v", in, got, err)
		}
	}
	if _, err := ParseSize("lots"); err == nil {
		t.Error("want an error")
	}
}

func TestResolveLogs(t *testing.T) {
	root := project(t)
	off := false
	f := File{Logs: Logs{Dir: ".flashpoint/logs", Web: "web.txt", Timestamps: &off, MaxSize: Size{1 << 20}}}
	c := complete()
	c.Logs = f.Logs
	p, err := Resolve(root, c, Overrides{Logs: Logs{API: "/tmp/api.log"}})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"api":        "/tmp/api.log",
		"web":        filepath.Join(root, "web.txt"),
		"flashpoint": filepath.Join(root, ".flashpoint", "logs", "flashpoint.log"),
		"all":        filepath.Join(root, ".flashpoint", "logs", "all.log"),
	}
	for k, v := range want {
		if p.Logs.Paths[k] != v {
			t.Errorf("%s = %q, want %q", k, p.Logs.Paths[k], v)
		}
	}
	if p.Logs.Timestamps || p.Logs.MaxSize != 1<<20 {
		t.Errorf("logs %+v", p.Logs)
	}
	if p, _ := Resolve(root, complete(), Overrides{}); len(p.Logs.Paths) != 0 || !p.Logs.Timestamps {
		t.Errorf("default logs %+v", p.Logs)
	}
}

func TestParseDottedPorts(t *testing.T) {
	// The two-line form the README shows.
	f, err := Parse([]byte("api.port = 9000\nweb.port = 3000\n"))
	if err != nil || f.API.Port != int64(9000) || f.Web.Port != int64(3000) {
		t.Fatalf("%+v, %v", f, err)
	}
}

func TestResolveEnvFiles(t *testing.T) {
	root := project(t)
	f := complete()
	f.EnvFiles = []string{".env", "/etc/app.env"}
	p, err := Resolve(root, f, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{filepath.Join(root, ".env"), "/etc/app.env"}; !slices.Equal(p.EnvFiles, want) {
		t.Fatalf("env files %q", p.EnvFiles)
	}
}

// A symlink someone else planted is judged by the link: here, one in a
// directory anyone may write to, pointing at a config you own.
func TestFindRootRefusesAWorldWritableDirectory(t *testing.T) {
	mine := t.TempDir()
	write(t, filepath.Join(mine, FileName), "")
	shared := t.TempDir()
	if err := os.Chmod(shared, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(mine, FileName), filepath.Join(shared, FileName)); err != nil {
		t.Fatal(err)
	}
	if _, err := FindRoot(shared); err == nil || !strings.Contains(err.Error(), "anyone can write to") {
		t.Fatalf("err = %v", err)
	}
	// The sticky bit (as on /tmp) stops others replacing your file.
	if err := os.Chmod(shared, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	if _, err := FindRoot(shared); err != nil {
		t.Fatalf("sticky dir: %v", err)
	}
}

func TestLoadReadsTheFileItChecked(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, FileName), "[api]\nrun = \"$OUT\"\n")
	f, err := Load(root)
	if err != nil || f.API.Run != "$OUT" {
		t.Fatalf("%+v, %v", f.API, err)
	}
}

func TestResolveAutoPorts(t *testing.T) {
	root := project(t)
	f := complete()
	f.API.Port, f.Web.Port = "auto", "auto"
	next := 41000
	p, err := Resolve(root, f, Overrides{Allocate: func(string) (int, error) { next++; return next, nil }})
	if err != nil {
		t.Fatal(err)
	}
	if p.APIPort != 41001 || p.Web.Port != 41002 {
		t.Fatalf("ports %d %d", p.APIPort, p.Web.Port)
	}
	if p, err := Resolve(root, f, Overrides{}); err != nil || p.APIPort == 0 || p.APIPort == p.Web.Port {
		t.Fatalf("free ports: %+v, %v", p, err)
	}
	f.API.Port = "soon"
	if _, err := Resolve(root, f, Overrides{}); err == nil || !strings.Contains(err.Error(), `"auto"`) {
		t.Fatalf("err = %v", err)
	}
}

func TestResolvePortsAndCompose(t *testing.T) {
	root := project(t)
	write(t, filepath.Join(root, "compose.yaml"), "services: {}\n")
	f := complete()
	f.Ports = map[string]any{"postgres": "auto", "rustfs": num(9100)}
	f.Compose = []Compose{
		{Files: []string{"compose.yaml"}, Services: []string{"postgres"}, Env: map[string]string{"PG_PORT": "${FLASHPOINT_PORT_POSTGRES}"}},
		{Files: []string{"compose.yaml"}, Services: []string{"dex"}, Project: "shop"},
	}
	p, err := Resolve(root, f, Overrides{Allocate: func(string) (int, error) { return 41500, nil }})
	if err != nil {
		t.Fatal(err)
	}
	if p.Ports["postgres"] != 41500 || p.Ports["rustfs"] != 9100 || PortVar("postgres") != "FLASHPOINT_PORT_POSTGRES" {
		t.Fatalf("ports %v", p.Ports)
	}
	if len(p.Compose) != 2 || p.Compose[0].Files[0] != filepath.Join(root, "compose.yaml") || p.Compose[1].Project != "shop" {
		t.Fatalf("compose %+v", p.Compose)
	}
	for _, bad := range []File{
		{Ports: map[string]any{"Bad-Name": num(1)}},
		{Ports: map[string]any{"db": num(8510)}}, // the API's port
		{Compose: []Compose{{}}},
		{Compose: []Compose{{Files: []string{"missing.yaml"}}}},
	} {
		g := complete()
		g.Ports, g.Compose = bad.Ports, bad.Compose
		if _, err := Resolve(root, g, Overrides{}); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestName(t *testing.T) {
	for in, want := range map[string]string{"/src/shop.wt/Feat_Auth": "feat-auth", "/x/--": "worktree", "/a/demo-alpha": "demo-alpha"} {
		if got := Name(in); got != want {
			t.Errorf("Name(%q) = %q", in, got)
		}
	}
}

func TestURLs(t *testing.T) {
	p := &Plan{APIPort: 41000, Web: &WebPlan{Port: 41006}, Ports: map[string]int{"portal_web": 41003}}
	u := p.URLs("demo-alpha", Gateway{Web: 8000, Postgres: 5432})
	if u.Web != "http://demo-alpha.localhost:8000" || u.API != "http://api.demo-alpha.localhost:8000" || u.Ports["portal_web"] != "http://portal-web.demo-alpha.localhost:8000" {
		t.Fatalf("gateway URLs %+v", u)
	}
	u = p.URLs("demo-alpha", Gateway{})
	if u.Web != "http://localhost:41006" || u.API != "http://localhost:41000" || u.Ports["portal_web"] != "http://localhost:41003" {
		t.Fatalf("plain URLs %+v", u)
	}
	if URLVar("portal_web") != "FLASHPOINT_URL_PORTAL_WEB" {
		t.Fatal(URLVar("portal_web"))
	}
}

func TestServiceAddr(t *testing.T) {
	g := Gateway{Web: 8000, Postgres: 5432}
	for _, c := range []struct {
		s             Service
		shown, off, v string
	}{
		{Service{Name: "postgres", Target: 5432, Kind: PostgresPort, Main: true, Port: 41001}, "postgres.alpha.localhost:5432", "localhost:41001", "POSTGRES"},
		{Service{Name: "object_store", Target: 9001, Kind: HTTPPort, Port: 41002}, "object-store-9001.alpha.localhost:8000", "localhost:41002", "OBJECT_STORE_9001"},
		{Service{Name: "redis", Target: 6379, Kind: TCPPort, Main: true, Port: 41005}, "localhost:41005", "localhost:41005", "REDIS"},
	} {
		if got := c.s.Shown("alpha", g); got != c.shown {
			t.Errorf("%s: %q", c.s.Name, got)
		}
		if got := c.s.Shown("alpha", Gateway{}); got != c.off || c.s.Addr() != c.off {
			t.Errorf("%s without a gateway: %q, %q", c.s.Name, got, c.s.Addr())
		}
		if c.s.Var() != c.v {
			t.Errorf("%s: var %q", c.s.Name, c.s.Var())
		}
	}
}

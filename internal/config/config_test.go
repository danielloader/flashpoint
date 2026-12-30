package config

import (
	"errors"
	"maps"
	"net/url"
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
	outer, _ = filepath.EvalSymlinks(outer)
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

func project(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write(t, filepath.Join(root, FileName), "")
	write(t, filepath.Join(root, "internal", "x", "x.go"), "package x\n")
	write(t, filepath.Join(root, "web", "package.json"), `{}`)
	write(t, filepath.Join(root, "docker-compose.yaml"), "services: {}\n")
	return root
}

// allocator gives ports from 41000 and remembers what for.
func allocator() (func(string) (int, error), *[]string) {
	var keys []string
	return func(key string) (int, error) { keys = append(keys, key); return 40999 + len(keys), nil }, &keys
}

const full = `
compose   = "docker-compose.yaml"
env_files = [".env", ".env.local"]

[env]
PUBLIC_URL = "http://web.$WORKTREE.localhost"

[web]
dir = "web"
run = "npm run dev"

[api]
build = "go build -o bin/api ./cmd/api"
run   = "bin/api"
watch = ["**/*.go", "go.mod"]
exclude = ["gen/**"]
stop_timeout = "3s"

[api.env]
LOG_LEVEL = "debug"

[worker]
run = "bin/worker"
address = false

[proto]
build = "buf generate"
watch = ["proto/**"]

[test]
build = "go test -exec true ./..."
run   = "go test ./..."
`

func TestParseAndResolve(t *testing.T) {
	f, err := Parse([]byte(full))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range f.Components {
		names = append(names, c.Name)
	}
	if want := []string{"web", "api", "worker", "proto"}; !slices.Equal(names, want) {
		t.Fatalf("components %q, want them in the file's order %q", names, want)
	}
	if f.Test.Run != "go test ./..." || f.Test.Build == "" || f.Env["PUBLIC_URL"] == "" || !slices.Equal(f.Compose, []string{"docker-compose.yaml"}) {
		t.Fatalf("%+v", f)
	}
	root := project(t)
	allocate, keys := allocator()
	p, err := Resolve(root, f, allocate)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"web.port", "api.port"}; !slices.Equal(*keys, want) {
		t.Errorf("ports for %q, want %q: a worker and a build listen on nothing", *keys, want)
	}
	web, api, worker, proto := p.Component("web"), p.Component("api"), p.Component("worker"), p.Component("proto")
	if web.Dir != filepath.Join(root, "web") || web.Rebuilt() || web.StopSignal != syscall.SIGTERM {
		t.Errorf("web %+v", web)
	}
	if !api.Rebuilt() || api.StopSignal != syscall.SIGINT || api.StopTimeout != 3*time.Second || api.ReadyTimeout != time.Minute || !slices.Equal(api.Env, []string{"LOG_LEVEL=debug"}) {
		t.Errorf("api %+v", api)
	}
	if want := append(slices.Clone(DefaultExclude), "gen/**"); !slices.Equal(api.Exclude, want) {
		t.Errorf("exclude %q", api.Exclude)
	}
	if worker.Port != 0 || proto.Port != 0 || proto.Run != "" {
		t.Errorf("worker %+v, proto %+v", worker, proto)
	}
	if want := []string{filepath.Join(root, ".env"), filepath.Join(root, ".env.local")}; !slices.Equal(p.EnvFiles, want) {
		t.Errorf("env files %q", p.EnvFiles)
	}
	if p.PortKeys()["api.port"] != api.Port {
		t.Errorf("port keys %v", p.PortKeys())
	}
}

func TestParseSaysWhatIsWrong(t *testing.T) {
	for in, want := range map[string]string{
		"[api]\nrnu = \"x\"\n":              "api: unknown key rnu",
		"[api]\nrun = 3\n":                  "api: run",
		"[api]\nport = 8080\n":              "$PORT",
		"[web]\ncommand = \"x\"\n":          "called run",
		"[api]\nmain = \"./cmd/x\"\n":       "build it with build",
		"[api]\nenv_file = [\".env\"]\n":    "env_files",
		"[ports]\ndb = 1\n":                 "list no ports",
		"[http]\nproxy = true\n":            "flashpoint http on",
		"[watch]\ndebounce = \"1s\"\n":      "its own watch",
		"[logs]\ndir = \"x\"\n":             "flashpoint logs",
		"[all]\nrun = \"x\"\n":              "log of everything",
		"[[compose]]\nfiles = [\"x\"]\n":    "compose = \"docker-compose.yaml\"",
		"[\"My API\"]\nrun = \"x\"\n":       "hostname",
		"[api_two]\nrun = \"x\"\n":          "hostname",
		"envfiles = [\".env\"]\n":           "unknown key envfiles",
		"[api]\nready_timeout = \"soon\"\n": "ready_timeout",
		"env_files = [3]\n":                 "list of strings",
		"[api\n":                            "line 1",
	} {
		if _, err := Parse([]byte(in)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", in, err, want)
		}
	}
}

func TestResolveSaysWhatIsWrong(t *testing.T) {
	root := project(t)
	allocate, _ := allocator()
	for in, want := range map[string]string{
		"":                            "no components",
		"[api]\nwatch = [\"*.go\"]\n": "[api] needs build or run",
		"[api]\nrun = \"x\"\ndir = \"missing\"\n":   "not a directory",
		"[api]\nrun = \"x\"\nstop_signal = \"X\"\n": "stop_signal",
		"compose = \"no.yaml\"\n[api]\nrun = \"x\"": "no.yaml",
	} {
		f, err := Parse([]byte(in))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Resolve(root, f, allocate); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", in, err, want)
		}
	}
}

func TestAddresses(t *testing.T) {
	g := Gateway{Web: 80, Postgres: 5432}
	pg := Service{Name: "postgres", Target: 5432, Kind: PostgresPort, Main: true, Port: 41001, User: url.UserPassword("app", "p@ss"), Database: "shop"}
	store := Service{Name: "object_store", Target: 9001, Kind: HTTPPort, Port: 41002}
	redis := Service{Name: "redis", Target: 6379, Kind: TCPPort, Main: true, Port: 41005}
	for _, c := range []struct{ got, want string }{
		{g.URL(Host("alpha", "api")), "http://api.alpha.localhost"},
		{Gateway{Web: 8000}.URL(Host("alpha", "api")), "http://api.alpha.localhost:8000"},
		{pg.Shown("alpha", g), "postgres://app:p%40ss@postgres.alpha.localhost/shop?sslmode=require"},
		{pg.Shown("alpha", Gateway{Web: 80, Postgres: 6000}), "postgres://app:p%40ss@postgres.alpha.localhost:6000/shop?sslmode=require"},
		{pg.Shown("alpha", Gateway{}), "postgres://app:p%40ss@localhost:41001/shop"},
		{store.Shown("alpha", g), "http://object-store-9001.alpha.localhost"},
		{store.Shown("alpha", Gateway{}), "http://localhost:41002"},
		{redis.Shown("alpha", g), "localhost:41005"},
		{AddrVar(store.Label()), "FLASHPOINT_ADDR_OBJECT_STORE_9001"},
	} {
		if c.got != c.want {
			t.Errorf("got %q, want %q", c.got, c.want)
		}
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
	write(t, filepath.Join(root, FileName), "[api]\nrun = \"bin/api\"\n")
	f, err := Load(root)
	if err != nil || len(f.Components) != 1 || f.Components[0].Run != "bin/api" {
		t.Fatalf("%+v, %v", f, err)
	}
}

func TestName(t *testing.T) {
	for in, want := range map[string]string{"/src/shop.wt/Feat_Auth": "feat-auth", "/x/--": "worktree", "/a/demo-alpha": "demo-alpha"} {
		if got := Name(in); got != want {
			t.Errorf("Name(%q) = %q", in, got)
		}
	}
}

func TestPasses(t *testing.T) {
	for _, n := range []string{"PATH", "SSH_AUTH_SOCK", "LC_ALL", "GOFLAGS", "GOPRIVATE", "GOARM64", "GO111MODULE", "GOMAXPROCS", "CGO_ENABLED", "NODE_OPTIONS", "npm_config_registry", "NVM_DIR"} {
		if !Passes(n) {
			t.Errorf("%s does not pass", n)
		}
	}
	for _, n := range []string{"GOOGLE_API_KEY", "GOOGLE_CLIENT_SECRET", "GOOGLE_CLOUD_PROJECT", "NODE_AUTH_TOKEN", "npm_config_//registry.npmjs.org/:_authToken", "npm_config__auth", "MISE_GITHUB_TOKEN", "AWS_PROFILE"} {
		if Passes(n) {
			t.Errorf("%s passes", n)
		}
	}
}

func TestEnvDiff(t *testing.T) {
	a := []string{"PATH=/bin", "TERM=xterm-256color", "SSH_AUTH_SOCK=/a", "HOME=/h", "TMPDIR=/t", "GOFLAGS=-v"}
	if d := EnvDiff(a, []string{"HOME=/h", "PATH=/bin", "TERM=tmux", "XDG_SESSION_ID=4", "GOFLAGS=-v", "TMPDIR=/sandbox"}); len(d) != 0 {
		t.Errorf("another terminal is another environment: %q", d)
	}
	if d := EnvDiff(a, []string{"HOME=/h", "PATH=/opt/bin:/bin", "NODE_ENV=x"}); !slices.Equal(d, []string{"GOFLAGS", "NODE_ENV", "PATH"}) {
		t.Errorf("differs in %q", d)
	}
}

func TestPatterns(t *testing.T) {
	got, err := patterns("watch", []string{"./cmd/**/*.go", "./go.mod", "a//b/*.[ch]"})
	if err != nil || !slices.Equal(got, []string{"cmd/**/*.go", "go.mod", "a/b/*.[ch]"}) {
		t.Errorf("%q %v", got, err)
	}
	for _, bad := range []string{"src/[a", "../shared/**", "/etc/*", ""} {
		if _, err := patterns("watch", []string{bad}); err == nil || !strings.Contains(err.Error(), "watch") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

// The same directory by two names is one worktree.
func TestFindRootResolvesLinks(t *testing.T) {
	root, _ := filepath.EvalSymlinks(project(t))
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if got, err := FindRoot(link); err != nil || got != root {
		t.Errorf("%q %v, want %q", got, err, root)
	}
}

func TestQueues(t *testing.T) {
	f, err := Parse([]byte("[queues]\ndefault = 2\ne2e = 1\n\n[api]\nrun = \"x\"\n"))
	if err != nil || !maps.Equal(f.Queues, map[string]int{"default": 2, "e2e": 1}) || len(f.Components) != 1 {
		t.Errorf("%+v %v", f, err)
	}
	for _, bad := range []string{"queues = 2\n", "[queues]\ne2e = 0\n", "[queues]\ne2e = \"1\"\n", "[queues]\nE2E = 1\n"} {
		if _, err := Parse([]byte(bad)); err == nil || !strings.HasPrefix(err.Error(), "queues: ") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestWithPort(t *testing.T) {
	for g, want := range map[Gateway]string{{Web: 80}: "alpha.localhost", {Web: 40080}: "alpha.localhost:40080", {}: "alpha.localhost"} {
		if got := g.WithPort("alpha.localhost"); got != want {
			t.Errorf("%+v: %s, want %s", g, got, want)
		}
	}
}

// Compose files are layered in the order written, so it must be kept.
func TestComposeFiles(t *testing.T) {
	root := project(t)
	f, err := Parse([]byte("compose = [\"z.yaml\", \"deploy/a.yaml\"]\n[api]\nrun = \"x\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "z.yaml"), "")
	write(t, filepath.Join(root, "deploy/a.yaml"), "")
	allocate, _ := allocator()
	p, err := Resolve(root, f, allocate)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{filepath.Join(root, "z.yaml"), filepath.Join(root, "deploy/a.yaml")}; !slices.Equal(p.Compose.Files, want) {
		t.Errorf("files %q, want %q", p.Compose.Files, want)
	}
}

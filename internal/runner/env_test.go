package runner

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/danielloader/flashpoint/internal/config"
)

// The shell gives only what tools need: a secret in an agent's shell stays
// there. Then the shared env, a component's own, and the env files, which
// win, so a developer can override either.
func TestEnvLayers(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, ".env"), []byte("SHARED=file\nexport QUOTED=\"a b\" # note\nWORKTREE=forged\nPORT=1\n"), 0o644)
	os.WriteFile(filepath.Join(root, ".env.local"), []byte("LEVEL=mine\nDB=app_feat\n"), 0o644)
	plan := &config.Plan{
		Root:     root,
		EnvFiles: []string{filepath.Join(root, ".env"), filepath.Join(root, ".env.missing"), filepath.Join(root, ".env.local")},
		Env:      []string{"LEVEL=team", "PUBLIC_URL=http://web.$WORKTREE.localhost", "SHARED=team", "ONLY=shared"},
		Components: []config.ComponentPlan{
			{Name: "api", Run: "x", Build: "x", Port: 41000, Env: []string{"LEVEL=api", "ONLY=api", "DATABASE_URL=postgres://db.$WORKTREE.localhost/${DB:-none}", "CALLBACK=$PUBLIC_URL/cb"}},
			{Name: "web", Run: "x", Port: 41001},
			{Name: "worker", Run: "x"},
		},
	}
	opts := Options{Name: "feat", Env: []string{"PATH=/bin", "GOFLAGS=-mod=mod", "AWS_SECRET_ACCESS_KEY=shh", "LEVEL=shell"}}
	e, err := readLayers(plan, opts)
	if err != nil {
		t.Fatal(err)
	}
	check := func(what string, env []string, want map[string]string) {
		t.Helper()
		got := envMap(env)
		for k, v := range want {
			if got[k] != v {
				t.Errorf("%s: %s = %q, want %q", what, k, got[k], v)
			}
		}
		if v, ok := got["AWS_SECRET_ACCESS_KEY"]; ok {
			t.Errorf("%s: a shell secret reached the stack: %q", what, v)
		}
	}
	check("api", e.component(plan.Components[0]), map[string]string{
		"PATH": "/bin", "GOFLAGS": "-mod=mod", "QUOTED": "a b",
		"LEVEL": "mine", "SHARED": "file", "ONLY": "api",
		"DATABASE_URL": "postgres://db.feat.localhost/app_feat",
		"PUBLIC_URL":   "http://web.feat.localhost",
		"CALLBACK":     "http://web.feat.localhost/cb",
		"WORKTREE":     "feat", "PORT": "41000", // no file overrides flashpoint's own
		"FLASHPOINT_ADDR_WEB": "localhost:41001",
	})
	check("web", e.component(plan.Components[1]), map[string]string{"ONLY": "shared", "PORT": "41001", "DATABASE_URL": ""})
	check("compose", e.stack(), map[string]string{"PUBLIC_URL": "http://web.feat.localhost", "ONLY": "shared", "WORKTREE": "feat"})

	os.WriteFile(filepath.Join(root, ".env.local"), []byte("LEVEL='unterminated\n"), 0o644)
	if _, err := readLayers(plan, opts); err == nil {
		t.Fatal("want a parse error")
	}
}

func TestEnvDiff(t *testing.T) {
	got := envDiff(
		[]string{"A=1", "B=1", "C=1", "D=1", "D=2"},
		[]string{"A=1", "B=2", "E=1", "D=2"},
	)
	if want := []string{"B", "C", "E"}; !slices.Equal(got, want) {
		t.Fatalf("got %q", got)
	}
}

// What an env file holds is secret, also when it does not parse: the error
// names the line, and quotes nothing.
func TestEnvFileErrorHoldsNoValues(t *testing.T) {
	root := t.TempDir()
	for body, line := range map[string]string{
		"A=1\nTOKEN hunter2 is secret\nB=hunter3\n": "line 2",
		"A=1\n\nB=\"hunter2\nC=hunter3\n":           "line 3",
	} {
		os.WriteFile(filepath.Join(root, ".env"), []byte(body), 0o600)
		_, err := envFiles(&config.Plan{Root: root, EnvFiles: []string{filepath.Join(root, ".env")}})
		if err == nil || strings.Contains(err.Error(), "hunter") || !strings.Contains(err.Error(), ".env, "+line) {
			t.Errorf("%q: %v", body, err)
		}
	}
}

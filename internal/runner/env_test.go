package runner

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/danielloader/flashpoint/internal/config"
)

// The stack's environment is its env files and config. The shell gives
// only what tools need: a secret in an agent's shell stays there.
func TestEnvLayers(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, ".env"), []byte("SHARED=base\nOVERRIDDEN=env\nexport QUOTED=\"a b\" # note\nFLASHPOINT_NAME=forged\n"), 0o644)
	os.WriteFile(filepath.Join(root, ".env.local"), []byte("OVERRIDDEN=local\n"), 0o644)
	os.WriteFile(filepath.Join(root, ".env.worktree"), []byte("OVERRIDDEN=worktree\nDB=app_feat\n"), 0o644)
	plan := &config.Plan{
		Root:     root,
		APIPort:  8080,
		EnvFiles: []string{filepath.Join(root, ".env"), filepath.Join(root, ".env.local"), filepath.Join(root, ".env.missing"), filepath.Join(root, ".env.worktree")},
		Env:      []string{"DATABASE_URL=postgres://localhost/${DB:-none}"},
	}
	opts := Options{Name: "feat", Env: []string{"PATH=/bin", "GOFLAGS=-mod=mod", "AWS_SECRET_ACCESS_KEY=shh", "OVERRIDDEN=shell"}}
	base, err := projectEnv(plan, opts)
	if err != nil {
		t.Fatal(err)
	}
	got := envMap(apiEnv(plan, base))
	for k, want := range map[string]string{
		"PATH":            "/bin",
		"GOFLAGS":         "-mod=mod",
		"SHARED":          "base",
		"OVERRIDDEN":      "worktree", // the last file wins
		"QUOTED":          "a b",
		"DATABASE_URL":    "postgres://localhost/app_feat",
		"FLASHPOINT_NAME": "feat", // flashpoint's own variables beat the files
	} {
		if got[k] != want {
			t.Errorf("%s = %q, want %q", k, got[k], want)
		}
	}
	if v, ok := got["AWS_SECRET_ACCESS_KEY"]; ok {
		t.Errorf("a shell secret reached the stack: %q", v)
	}

	os.WriteFile(filepath.Join(root, ".env.local"), []byte("OVERRIDDEN='unterminated\n"), 0o644)
	if _, err := projectEnv(plan, opts); err == nil {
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

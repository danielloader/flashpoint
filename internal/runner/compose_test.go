package runner

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// Without its compose files, a stack is addressed by project name alone,
// and nothing in a working directory may add to that.
func TestStackFallsBackToProjectName(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "compose.yaml")
	os.WriteFile(f, []byte("services: {}\n"), 0o644)
	st := stack{project: "p", args: []string{"compose", "-p", "p", "-f", f}, files: []string{f}}
	if args, byName := st.base(); byName || !slices.Equal(args, st.args) {
		t.Fatalf("with its file: %q %v", args, byName)
	}
	os.Remove(f)
	if args, byName := st.base(); !byName || !slices.Equal(args, []string{"compose", "-p", "p"}) {
		t.Fatalf("without its file: %q %v", args, byName)
	}
}

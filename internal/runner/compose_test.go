package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/danielloader/flashpoint/internal/config"
)

// Without its compose files, a stack is addressed by project name alone,
// and nothing in a working directory may add to that.
func TestStackFallsBackToProjectName(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "compose.yaml")
	os.WriteFile(f, []byte("services: {}\n"), 0o644)
	svc := &services{project: "p", root: dir, plan: &config.ComposePlan{Files: []string{f}}}
	if args, byName := svc.base(); byName || !slices.Equal(args, []string{"compose", "-p", "p", "-f", f}) {
		t.Fatalf("with its file: %q %v", args, byName)
	}
	os.Remove(f)
	if args, byName := svc.base(); !byName || !slices.Equal(args, []string{"compose", "-p", "p"}) {
		t.Fatalf("without its file: %q %v", args, byName)
	}
}

// Components start together, and all wait for the containers: one failure
// is one attempt, not one for each, and a later reload tries again.
func TestServicesFailOnceForAll(t *testing.T) {
	tries := 0
	svc := &services{log: &logger{sink: multi{}}, attach: func(context.Context) error { tries++; return errors.New("no") }}
	began := time.Now()
	for range 3 {
		if svc.Up(context.Background(), began) == nil {
			t.Fatal("want an error")
		}
	}
	if tries != 1 {
		t.Fatalf("%d attempts for one start", tries)
	}
	svc.attach = func(context.Context) error { tries++; return nil }
	if err := svc.Up(context.Background(), time.Now()); err != nil || tries != 2 {
		t.Fatalf("a reload did not try again: %v, %d attempts", err, tries)
	}
}

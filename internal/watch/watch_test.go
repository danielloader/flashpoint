package watch

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestMatch(t *testing.T) {
	cases := []struct {
		pat, name string
		want      bool
	}{
		{"config/*.yaml", "config/app.yaml", true},
		{"config/*.yaml", "config/sub/app.yaml", false},
		{"config/**/*.yaml", "config/app.yaml", true},
		{"config/**/*.yaml", "config/a/b/app.yaml", true},
		{"**/*.sql", "db/migrations/001.sql", true},
		{"**/*.sql", "001.sql", true},
		{"internal/gen/**", "internal/gen/api.go", true},
		{"internal/gen/**", "internal/other.go", false},
		{"templates/index.html", "templates/index.html", true},
	}
	for _, c := range cases {
		if got := Match(c.pat, c.name); got != c.want {
			t.Errorf("Match(%q, %q) = %v", c.pat, c.name, got)
		}
	}
}

func TestBase(t *testing.T) {
	for pat, want := range map[string]string{
		"config/**/*.yaml":     "config",
		"**/*.sql":             "",
		"templates/index.html": "templates",
		"a/b/*/c":              "a/b",
	} {
		if got := base(pat); got != want {
			t.Errorf("base(%q) = %q, want %q", pat, got, want)
		}
	}
}

func TestRelevant(t *testing.T) {
	opts := Options{Root: "/src/app", Include: []string{"**/*.go", "go.mod", "config/**/*.yaml"}, Exclude: []string{"internal/gen/**", "**/*_test.go"}}
	cases := map[string]bool{
		"/src/app/main.go":             true,
		"/src/app/internal/x/new.go":   true,
		"/src/app/go.mod":              true,
		"/src/app/main_test.go":        false, // excluded
		"/src/app/internal/gen/api.go": false, // excluded
		"/src/app/README.md":           false,
		"/src/app/config/dev/app.yaml": true,
		"/src/app/web/src/App.tsx":     false,
	}
	for name, want := range cases {
		if got := Relevant(opts, name); got != want {
			t.Errorf("Relevant(%s) = %v", name, got)
		}
	}
}

// On a fake clock, so a busy machine cannot stretch the burst.
func TestDebounceCoalescesABurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		in := make(chan string)
		out := Debounce(in, 40*time.Millisecond)
		for range 5 {
			in <- "a.go"
			in <- "b.go"
			time.Sleep(10 * time.Millisecond)
		}
		select {
		case b := <-out:
			if !slices.Equal(b, []string{"a.go", "b.go"}) {
				t.Fatalf("batch %q", b)
			}
		case <-time.After(time.Second):
			t.Fatal("no batch")
		}
		select {
		case b := <-out:
			t.Fatalf("second batch %q", b)
		case <-time.After(80 * time.Millisecond):
		}
		close(in)
		if _, ok := <-out; ok {
			t.Fatal("out should close")
		}
	})
}

func TestDebounceWaitsForQuiet(t *testing.T) {
	in := make(chan string)
	out := Debounce(in, 50*time.Millisecond)
	start := time.Now()
	// Events every 20ms for 200ms: no batch until they stop.
	for range 10 {
		in <- "a.go"
		time.Sleep(20 * time.Millisecond)
	}
	<-out
	if el := time.Since(start); el < 200*time.Millisecond {
		t.Fatalf("fired after %v, during the burst", el)
	}
}

func TestDebounceFoldsUnreadBatches(t *testing.T) {
	in := make(chan string)
	out := Debounce(in, 10*time.Millisecond)
	in <- "a.go"
	time.Sleep(40 * time.Millisecond)
	in <- "b.go"
	time.Sleep(40 * time.Millisecond)
	if b := <-out; !slices.Equal(b, []string{"a.go", "b.go"}) {
		t.Fatalf("batch %q", b)
	}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWatcherEndToEnd(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	write(t, filepath.Join(root, "main.go"), "package main\n")
	write(t, filepath.Join(root, "lib", "lib.go"), "package lib\n")
	write(t, filepath.Join(root, "node_modules", "x", "x.go"), "package x\n")
	w, dirs, err := New(Options{
		Root:     root,
		Include:  []string{"**/*.go"},
		Exclude:  []string{"**/*_test.go"},
		Debounce: 30 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if dirs != 2 {
		t.Fatalf("watching %d directories, want the root and lib/", dirs)
	}
	expect := func(want ...string) {
		t.Helper()
		select {
		case b := <-w.Changes:
			if len(want) == 0 {
				t.Fatalf("unexpected change %q", b)
			}
			if !slices.Equal(b, want) {
				t.Fatalf("changes %q, want %q", b, want)
			}
		case <-time.After(400 * time.Millisecond):
			if len(want) > 0 {
				t.Fatalf("no change, want %q", want)
			}
		}
	}
	write(t, filepath.Join(root, "lib", "lib.go"), "package lib\n\nvar X = 1\n")
	expect("lib/lib.go")
	write(t, filepath.Join(root, "lib", "lib_test.go"), "package lib\n")
	write(t, filepath.Join(root, "node_modules", "x", "x.go"), "package x\n\nvar Y = 1\n")
	write(t, filepath.Join(root, "notes.txt"), "x")
	expect()
	// A directory created after the start is watched once it appears.
	// So are the files it came with.
	ready := filepath.Join(t.TempDir(), "ready")
	write(t, filepath.Join(ready, "sub", "r.go"), "package sub\n")
	write(t, filepath.Join(ready, "node_modules", "n.go"), "package n\n")
	if err := os.Rename(ready, filepath.Join(root, "moved")); err != nil {
		t.Skip(err) // another filesystem
	}
	expect("moved/sub/r.go")
	os.Mkdir(filepath.Join(root, "fresh"), 0o755)
	time.Sleep(100 * time.Millisecond)
	write(t, filepath.Join(root, "fresh", "f.go"), "package fresh\n")
	expect("fresh/f.go")
}

// A branch without the only directory watched, then one with it again.
func TestWatchedDirectoryComesBack(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	src := filepath.Join(root, "app", "src")
	write(t, filepath.Join(src, "a.py"), "1")
	w, _, err := New(Options{Root: root, Include: []string{"app/src/**/*.py"}, Debounce: 30 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	next := func(what string) {
		t.Helper()
		select {
		case <-w.Changes:
		case <-time.After(3 * time.Second):
			t.Fatalf("no change for %s", what)
		}
	}
	os.RemoveAll(filepath.Join(root, "app"))
	next("its removal")
	w.Rescan()
	write(t, filepath.Join(src, "a.py"), "2")
	next("its return")
	time.Sleep(100 * time.Millisecond)
	write(t, filepath.Join(src, "a.py"), "3")
	next("a save after it")
}

func TestExcludedDirectoriesAreNotWatched(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	for _, f := range []string{"main.go", "vendor/x/x.go", "assets/a/b/c.txt", "lib/lib.go"} {
		write(t, filepath.Join(root, f), "x")
	}
	w, dirs, err := New(Options{Root: root, Include: []string{"**/*.go"}, Debounce: 30 * time.Millisecond,
		Skip: func(dir string) bool { return Excludes([]string{"assets/**"}, dir) }})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if dirs != 2 {
		t.Errorf("watching %d directories, want the root and lib", dirs)
	}
	// Named, vendor is watched after all.
	v, dirs, err := New(Options{Root: root, Include: []string{"vendor/x/**"}, Debounce: 30 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	if dirs != 3 {
		t.Errorf("watching %d directories, want the root, vendor and vendor/x", dirs)
	}
}

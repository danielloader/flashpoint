package logfile

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danielloader/flashpoint/internal/event"
)

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestWriteJoinsLinesAcrossChunks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.log")
	f, err := Open(path, false, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, chunk := range []string{"hel", "lo\nwor", "ld\n", "tail"} {
		f.Write([]byte(chunk))
	}
	f.Close()
	if got := read(t, path); got != "hello\nworld\ntail\n" {
		t.Fatalf("got %q", got)
	}
}

func TestRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.log")
	f, _ := Open(path, false, 20, nil)
	for _, l := range []string{"0123456789\n", "abcdefghij\n", "klmnopqrst\n"} {
		f.Write([]byte(l))
	}
	f.Close()
	if got := read(t, path); got != "klmnopqrst\n" {
		t.Fatalf("current %q", got)
	}
	if got := read(t, path+".1"); got != "abcdefghij\n" {
		t.Fatalf("rotated %q", got)
	}
}

func TestTruncateAndAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.log")
	os.WriteFile(path, []byte("old\n"), 0o644)
	f, _ := Open(path, false, 0, nil)
	f.Write([]byte("new\n"))
	f.Close()
	if got := read(t, path); got != "old\nnew\n" {
		t.Fatalf("append: %q", got)
	}
	f, _ = Open(path, true, 0, nil)
	f.Write([]byte("only\n"))
	f.Close()
	if got := read(t, path); got != "only\n" {
		t.Fatalf("truncate: %q", got)
	}
}

func TestWriteFailureWarnsOnceAndDoesNotBlock(t *testing.T) {
	// A pipe nobody reads fills after 64KB and then blocks its writer: the
	// stand-in for a stalled disk.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var warned atomic.Int32
	f := newFile("stalled", w, 0, func(error) { warned.Add(1) })
	line := []byte(strings.Repeat("x", 99) + "\n")
	start := time.Now()
	for range 20000 {
		f.Write(line)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("writes blocked for %v", el)
	}
	// Now make every write fail.
	w.Close()
	r.Close()
	go f.Close()
	deadline := time.Now().Add(5 * time.Second)
	for warned.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := warned.Load(); n != 1 {
		t.Fatalf("warned %d times, want once", n)
	}
}

func TestSinkRoutesStripsAndMarks(t *testing.T) {
	s := New([]string{"api", "web"})
	for _, l := range []event.Line{
		{Source: "api", Kind: event.Marker, Text: "--- build #1 started (start)"},
		{Source: "api", Kind: event.Output, Text: "\x1b[32mlistening\x1b[0m"},
		{Source: "api", Kind: event.Info, Text: "ready in 1.2s"},
		{Source: "api", Kind: event.Marker, Text: "--- build #1 ok in 1.2s"},
		{Source: "web", Kind: event.Output, Text: "VITE ready"},
		{Source: event.System, Kind: event.Output, Text: "compose │ up"},
		{Source: "api", Kind: event.Marker, Text: "--- build #2 started (main.go)"},
		{Source: "api", Kind: event.Diagnostic, Text: "./main.go:1:1: oops"},
		{Source: "stranger", Kind: event.Output, Text: "from nowhere"},
	} {
		s.Line(l)
	}
	for name, want := range map[string][]string{
		"api": {"--- build #1 started (start)", "listening", "--- build #1 ok in 1.2s", "--- build #2 started (main.go)", "./main.go:1:1: oops"},
		"web": {"VITE ready"},
		"flashpoint": {"api │ --- build #1 started (start)", "api ▸ ready in 1.2s", "api │ --- build #1 ok in 1.2s", "flashpoint │ compose │ up",
			"api │ --- build #2 started (main.go)", "api │ ./main.go:1:1: oops"},
	} {
		if got, _ := s.Tail(name, 0, false); !slices.Equal(got, want) {
			t.Errorf("%s:\n got %q\nwant %q", name, got, want)
		}
	}
	if all, _ := s.Tail(All, 0, false); !slices.Contains(all, "api │ listening") || !slices.Contains(all, "web │ VITE ready") {
		t.Errorf("all: %q", all)
	}
	if got, _ := s.Tail("api", 0, true); len(got) != 2 {
		t.Errorf("since build: %q", got)
	}
	// A build that changed nothing leaves the lines before it to read.
	s.Line(event.Line{Source: "api", Kind: event.Marker, Text: "--- build #3 started (cli)"})
	s.Line(event.Line{Source: "api", Kind: event.Marker, Text: "--- build #3 ok in 1s, no change"})
	if got, _ := s.Tail("api", 0, true); len(got) != 4 || got[0] != "--- build #2 started (main.go)" {
		t.Errorf("since build, after one with no change: %q", got)
	}
	if _, ok := s.Tail("nope", 0, false); ok {
		t.Error("found a log that is not there")
	}
}

func TestOpenPrivateIsOwnerOnly(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	path := filepath.Join(dir, "http.jsonl")
	l, err := OpenPrivate(path, false, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	for p, want := range map[string]os.FileMode{path: 0o600, dir: 0o700} {
		if st, err := os.Stat(p); err != nil || st.Mode().Perm() != want {
			t.Errorf("%s: %v, want %v", p, st.Mode().Perm(), want)
		}
	}
	// An existing, too-open file is tightened.
	os.Chmod(path, 0o644)
	l, err = OpenPrivate(path, false, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("reopened: %v", st.Mode().Perm())
	}
}

func TestFollow(t *testing.T) {
	s := New([]string{"api", "web"})
	s.Line(event.Line{Source: "api", Kind: event.Output, Text: "before"})
	lines, more, stop := s.Follow("api", 0, false)
	if !slices.Equal(lines, []string{"before"}) {
		t.Errorf("tail %q", lines)
	}
	s.Line(event.Line{Source: "web", Kind: event.Output, Text: "someone else's"})
	s.Line(event.Line{Source: "api", Kind: event.Output, Text: "after"})
	if got := <-more; got != "after" {
		t.Errorf("got %q", got)
	}
	stop()
	s.Line(event.Line{Source: "api", Kind: event.Output, Text: "too late"})
	select {
	case l := <-more:
		t.Errorf("got %q after stop", l)
	default:
	}
}

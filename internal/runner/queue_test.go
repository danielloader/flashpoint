package runner

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestQueueMerges(t *testing.T) {
	q := newQueue()
	q.push(trigger{files: []string{"a.go"}})
	q.push(trigger{files: []string{"b.go"}, reasons: []string{"signal"}, force: true})
	<-q.c
	got, ok := q.take()
	if !ok || !slices.Equal(got.files, []string{"a.go", "b.go"}) || !got.force || !slices.Equal(got.reasons, []string{"signal"}) {
		t.Fatalf("got %+v", got)
	}
	if _, ok := q.take(); ok {
		t.Fatal("queue should be empty")
	}
}

func TestSummarise(t *testing.T) {
	for in, want := range map[string]string{
		"a":     "a",
		"a,b":   "a and b",
		"a,b,c": "a and 2 more",
	} {
		if got := summarise(strings.Split(in, ",")); got != want {
			t.Errorf("%s: %q", in, got)
		}
	}
}

func TestExpandEnv(t *testing.T) {
	env := map[string]string{"WEB_PORT": "5501", "DATABASE_URL": "postgres://caller"}
	get := func(k string) string { return env[k] }
	got := ExpandEnv([]string{
		"DATABASE_URL=${DATABASE_URL:-postgres://default}",
		"CACHE_URL=${CACHE_URL:-redis://default}",
		"DEV_APP_URL=http://localhost:${WEB_PORT:-5273}",
		"PLAIN=fixed",
		"BARE=$WEB_PORT",
	}, nil, get)
	want := []string{
		"DATABASE_URL=postgres://caller",
		"CACHE_URL=redis://default",
		"DEV_APP_URL=http://localhost:5501",
		"PLAIN=fixed",
		"BARE=5501",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q", got)
	}
}

// Long after the stack came up a crash is the code's own: no retry.
func TestRetriesOnlyWhileTheStackSettles(t *testing.T) {
	a := &component{svc: &services{}, queue: newQueue()}
	if a.retry(t.Context()) {
		t.Error("retried with no stack up")
	}
	a.svc.upAt = time.Now().Add(-settlingFor - time.Second)
	if a.retry(t.Context()) {
		t.Error("retried long after")
	}
	if a.svc.upAt = time.Now(); !a.svc.settling() {
		t.Error("not settling just after")
	}
}

// Entries may refer to each other, in any order, and to what they replace.
func TestExpandAmong(t *testing.T) {
	over := map[string]string{"HOST": "mine"}
	under := func(k string) string { return map[string]string{"PATH": "/bin", "HOST": "shell"}[k] }
	got := expandAmong([]string{
		"CALLBACK=$BASE/callback", "BASE=http://$HOST", "HOST=theirs", "PATH=/opt:$PATH", "A=$B", "B=${A:-round}",
	}, over, under)
	want := []string{"CALLBACK=http://mine/callback", "BASE=http://mine", "HOST=theirs", "PATH=/opt:/bin", "A=round", "B=round"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
}

// A save that the last build has read starts nothing again.
func TestPendingIgnoresWhatIsCovered(t *testing.T) {
	a := &component{queue: newQueue(), read: time.Now()}
	if a.pending() {
		t.Error("an empty queue")
	}
	a.queue.push(trigger{files: []string{"a.go"}, saved: a.read.Add(-time.Second)})
	if a.pending() {
		t.Error("a save from before the build")
	}
	a.queue.push(trigger{files: []string{"a.go"}, saved: a.read.Add(time.Second)})
	if !a.pending() {
		t.Error("a save since")
	}
}

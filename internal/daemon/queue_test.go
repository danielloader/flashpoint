//go:build unix

package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/danielloader/flashpoint/internal/config"
)

func next(t *testing.T, c <-chan QueueUpdate) QueueUpdate {
	t.Helper()
	select {
	case u, ok := <-c:
		if !ok {
			t.Fatal("lease stream ended")
		}
		return u
	case <-time.After(5 * time.Second):
		t.Fatal("no update")
	}
	return QueueUpdate{}
}

// untilState reads updates until one has the state and position wanted.
func untilState(t *testing.T, c <-chan QueueUpdate, state string, pos int) QueueUpdate {
	t.Helper()
	for {
		if u := next(t, c); u.State == state && u.Position == pos {
			return u
		}
	}
}

func TestQueueGrantsInOrderAndFreesOnHangUp(t *testing.T) {
	state, _ := filepath.EvalSymlinks(t.TempDir())
	ln, err := Listen(state)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go New(Options{StateDir: state, Queues: map[string]int{TestKey: 2}}).Serve(ctx, ln)
	c, err := Connect(state)
	if err != nil {
		t.Fatal(err)
	}

	tests := func() Queue {
		all, err := c.Queues()
		if err != nil || len(all.Queues) > 1 {
			t.Fatalf("queues %+v %v", all, err)
		}
		if len(all.Queues) == 0 {
			return Queue{}
		}
		return all.Queues[0]
	}
	lease := func(name string) (<-chan QueueUpdate, context.CancelFunc) {
		lctx, cancel := context.WithCancel(ctx)
		u, err := c.Lease(lctx, LeaseRequest{Key: TestKey, Worktree: name})
		if err != nil {
			t.Fatal(err)
		}
		return u, cancel
	}
	a, cancelA := lease("a")
	untilState(t, a, "running", 0)
	b, cancelB := lease("b")
	untilState(t, b, "running", 0)
	cq, cancelC := lease("c")
	if u := untilState(t, cq, "queued", 1); len(u.Queue.Running) != 2 || u.Queue.Max != 2 {
		t.Fatalf("c's view %+v", u)
	}
	d, cancelD := lease("d")
	untilState(t, d, "queued", 2)

	// d gives up while queued: c is still first.
	cancelD()
	// The daemon sees each connection close on its own, in either order.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if q := tests(); len(q.Waiting) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("d is still queued")
		}
	}
	// a hangs up: its slot goes to c, the first waiting.
	cancelA()
	untilState(t, cq, "running", 0)
	q := tests()
	if len(q.Running) != 2 || len(q.Waiting) != 0 || q.Running[0].Worktree != "b" || q.Running[1].Worktree != "c" {
		t.Fatalf("queue %+v", q)
	}
	cancelB()
	cancelC()
	deadline := time.Now().Add(5 * time.Second)
	for {
		q := tests()
		if len(q.Running) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("slots not freed: %+v", q)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Each keyword has its own queue, and each run says how many it can bear.
func TestQueuesByKeyword(t *testing.T) {
	q := newQueues(map[string]int{"lint": 3})
	join := func(key, wt string, max int) *lease { return q.join(LeaseRequest{Key: key, Worktree: wt, Max: max}, 0) }
	state := func(l *lease) string {
		u, _ := q.state(l)
		if u.State == "queued" {
			return fmt.Sprintf("%s %d of %d", u.State, u.Position, len(u.Queue.Waiting))
		}
		return u.State
	}
	t1, t2 := join(TestKey, "a", 0), join(TestKey, "b", 0)
	d1, d2, d3 := join(DefaultKey, "a", 0), join(DefaultKey, "a", 0), join(DefaultKey, "a", 0)
	e1, e2, e3 := join("e2e", "a", 1), join("e2e", "b", 1), join("e2e", "a", 5)
	for i, c := range []struct {
		l    *lease
		want string
	}{{t1, "running"}, {t2, "queued 1 of 1"}, {d1, "running"}, {d2, "running"}, {d3, "queued 1 of 1"},
		{e1, "running"}, {e2, "queued 1 of 2"}, {e3, "queued 2 of 2"}} {
		if got := state(c.l); got != c.want {
			t.Errorf("%d (%s): %s, want %s", i, c.l.Key, got, c.want)
		}
	}
	var got []string
	for _, r := range queueRuns(q.list(), "a") {
		got = append(got, r.Key+": "+r.State)
	}
	if want := []string{"default: 2 running, queued #1", "e2e: running, queued #2", "test: running"}; !slices.Equal(got, want) {
		t.Errorf("a has %q", got)
	}
	for _, c := range []struct {
		r    LeaseRequest
		want int
	}{{LeaseRequest{Key: "lint"}, 3}, {LeaseRequest{Key: "lint", Config: 7}, 3}, {LeaseRequest{Key: "lint", Config: 7, Max: 5}, 5},
		{LeaseRequest{Key: TestKey, Config: 4}, 4}, {LeaseRequest{Key: "other"}, 2}, {LeaseRequest{Key: "other", Max: -1}, 2}} {
		l := q.join(c.r, 0)
		if l.Max != c.want {
			t.Errorf("%+v: %d at once, want %d", c.r, l.Max, c.want)
		}
		q.leave(l)
	}
	// e2's one slot frees: e3, which can bear five, starts beside it.
	q.leave(e1)
	if state(e2) != "running" || state(e3) != "running" || state(t2) != "queued 1 of 1" {
		t.Errorf("after e1: %s, %s, %s", state(e2), state(e3), state(t2))
	}
	for key, ok := range map[string]bool{"e2e": true, "a": true, "db-heavy": true, "": false, "E2E": false, "a b": false, "-x": false, "[test]": false} {
		if config.QueueKey.MatchString(key) != ok {
			t.Errorf("%q: valid %v", key, !ok)
		}
	}
}

// How long each waited and ran is remembered, also by the next daemon.
func TestQueuesRememberRuns(t *testing.T) {
	file := filepath.Join(t.TempDir(), "queue.jsonl")
	q := newQueues(nil)
	q.restore(file)
	first := q.join(LeaseRequest{Key: TestKey, Worktree: "a"}, 0)
	second := q.join(LeaseRequest{Key: TestKey, Worktree: "a"}, 0)
	never := q.join(LeaseRequest{Key: TestKey, Worktree: "a"}, 0)
	time.Sleep(60 * time.Millisecond)
	q.ended(first.id, 0)
	q.leave(first)
	q.leave(never) // it gave up while it waited: no run
	if r := queueRuns(q.list(), "a"); len(r) != 1 || r[0].State != "running" || !strings.HasPrefix(r[0].Times, "waited ") || r[0].tone != "primary" {
		t.Errorf("while the second runs: %+v", r)
	}
	time.Sleep(30 * time.Millisecond)
	q.ended(second.id, 3)
	q.leave(second)
	killed := q.join(LeaseRequest{Key: "e2e", Worktree: "a"}, 0)
	q.leave(killed)

	next := newQueues(nil)
	os.WriteFile(file, append([]byte("not a run\n"), must(os.ReadFile(file))...), 0o600)
	next.restore(file)
	got := next.list().Recent
	if len(got) != 3 || got[0].Exit == nil || *got[0].Exit != 0 || got[0].WaitedMs > 40 || got[0].RanMs < 60 ||
		got[1].WaitedMs < 60 || got[1].RanMs < 30 || got[1].Result() != "failed (exit 3)" || got[2].Result() != "killed" {
		t.Errorf("remembered %+v", got)
	}
	if b := must(os.ReadFile(file)); strings.Contains(string(b), "not a run") || strings.Count(string(b), "\n") != 3 {
		t.Errorf("file %s", b)
	}
	r := queueRuns(next.list(), "a")
	if len(r) != 2 || r[0].Key != "e2e" || r[1].State != "failed (exit 3)" || !strings.Contains(r[1].Times, " · ran ") || r[1].Age() != "just now" {
		t.Errorf("runs %+v", r)
	}
	// Not for ever.
	next.recent[1].Started = time.Now().Add(-2 * showEnded)
	next.recent[0].Started = next.recent[1].Started
	if r := queueRuns(next.list(), "a"); len(r) != 1 {
		t.Errorf("an old one still shows: %+v", r)
	}
}

// Cancelled while it waits, a run leaves the queue at once; while it runs, it
// keeps its slot until its client has stopped it.
func TestCancelRun(t *testing.T) {
	q := newQueues(nil)
	state := func(l *lease) string { u, _ := q.state(l); return u.State }
	first := q.join(LeaseRequest{Key: TestKey, Worktree: "a"}, 0)
	second := q.join(LeaseRequest{Key: TestKey, Worktree: "b"}, 0)
	third := q.join(LeaseRequest{Key: TestKey, Worktree: "c"}, 0)
	_, changed := q.state(second)
	if !q.cancel(second.id) || state(second) != "cancelled" {
		t.Fatalf("second: %s", state(second))
	}
	select {
	case <-changed:
	default:
		t.Error("nobody was told")
	}
	if u, _ := q.state(third); u.State != "queued" || u.Position != 1 {
		t.Errorf("third: %+v", u)
	}
	q.leave(second)
	if !q.cancel(first.id) || state(first) != "cancelled" || state(third) != "queued" {
		t.Errorf("first %s, third %s", state(first), state(third))
	}
	q.ended(first.id, 86)
	q.leave(first)
	if state(third) != "running" {
		t.Errorf("third: %s", state(third))
	}
	if r := q.list().Recent; len(r) != 1 || !r[0].Cancelled || r[0].Result() != "cancelled" {
		t.Errorf("remembered %+v", r)
	}
	if r := queueRuns(q.list(), "a"); len(r) != 1 || r[0].State != "cancelled" || r[0].tone != "secondary" || r[0].Age() != "just now" {
		t.Errorf("shown %+v", r)
	}
	if q.cancel(first.id) || q.cancel(0) {
		t.Error("cancelled what is not there")
	}
	// What it was in the way of can start.
	wide := q.join(LeaseRequest{Key: "e2e", Worktree: "a", Max: 2}, 0)
	narrow := q.join(LeaseRequest{Key: "e2e", Worktree: "b", Max: 1}, 0)
	behind := q.join(LeaseRequest{Key: "e2e", Worktree: "c", Max: 2}, 0)
	if state(wide) != "running" || state(behind) != "queued" {
		t.Fatalf("wide %s, behind %s", state(wide), state(behind))
	}
	if q.cancel(narrow.id); state(behind) != "running" {
		t.Errorf("behind: %s", state(behind))
	}
}

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

//go:build unix

package daemon

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func next(t *testing.T, c <-chan TestUpdate) TestUpdate {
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
	return TestUpdate{}
}

// untilState reads updates until one has the state and position wanted.
func untilState(t *testing.T, c <-chan TestUpdate, state string, pos int) TestUpdate {
	t.Helper()
	for {
		if u := next(t, c); u.State == state && u.Position == pos {
			return u
		}
	}
}

func TestTestQueueGrantsInOrderAndFreesOnHangUp(t *testing.T) {
	state, _ := filepath.EvalSymlinks(t.TempDir())
	ln, err := Listen(state)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go New(Options{StateDir: state, Tests: 2}).Serve(ctx, ln)
	c, err := Connect(state)
	if err != nil {
		t.Fatal(err)
	}

	lease := func(name string) (<-chan TestUpdate, context.CancelFunc) {
		lctx, cancel := context.WithCancel(ctx)
		u, err := c.Lease(lctx, name)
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
	if u := untilState(t, cq, "queued", 1); len(u.Queue.Running) != 2 || u.Queue.Slots != 2 {
		t.Fatalf("c's view %+v", u)
	}
	d, cancelD := lease("d")
	untilState(t, d, "queued", 2)

	// d gives up while queued: c is still first.
	cancelD()
	// The daemon sees each connection close on its own, in either order.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if q, _ := c.Tests(); len(q.Waiting) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("d is still queued")
		}
	}
	// a hangs up: its slot goes to c, the first waiting.
	cancelA()
	untilState(t, cq, "running", 0)
	q, err := c.Tests()
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Running) != 2 || len(q.Waiting) != 0 || q.Running[0].Worktree != "b" || q.Running[1].Worktree != "c" {
		t.Fatalf("queue %+v", q)
	}
	cancelB()
	cancelC()
	deadline := time.Now().Add(5 * time.Second)
	for {
		q, _ := c.Tests()
		if len(q.Running) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("slots not freed: %+v", q)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

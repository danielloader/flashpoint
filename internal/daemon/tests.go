package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"
)

// testQueue limits how many test runs happen at once across every
// worktree: integration tests start containers, and a machine runs only so
// many suites well. First come, first served. A slot is held by an open
// connection, so a run whose client dies frees its slot at once.
type testQueue struct {
	slots int

	mu      sync.Mutex
	running []*lease
	waiting []*lease
	changed chan struct{} // closed and replaced on every change
}

type lease struct {
	wt      string
	queued  time.Time
	started time.Time
	granted chan struct{}
}

// TestHolder is one run in the queue.
type TestHolder struct {
	Worktree string `json:"worktree"`
	// Since is when it started running, or joined the queue.
	Since time.Time `json:"since"`
}

// TestQueue is GET /tests: what runs and what waits, in order.
type TestQueue struct {
	Slots   int          `json:"slots"`
	Running []TestHolder `json:"running"`
	Waiting []TestHolder `json:"waiting"`
}

// TestUpdate is one line of POST /tests/lease's stream.
type TestUpdate struct {
	// State is "queued" or "running".
	State string `json:"state"`
	// Position is this run's place among the waiting, from 1.
	Position int       `json:"position,omitempty"`
	Queue    TestQueue `json:"queue"`
}

func newTestQueue(slots int) *testQueue {
	if slots < 1 {
		slots = 2
	}
	return &testQueue{slots: slots, changed: make(chan struct{})}
}

// notify wakes everyone watching; mu is held.
func (q *testQueue) notify() {
	close(q.changed)
	q.changed = make(chan struct{})
}

// grant moves waiting runs into free slots; mu is held.
func (q *testQueue) grant() {
	for len(q.running) < q.slots && len(q.waiting) > 0 {
		l := q.waiting[0]
		q.waiting = q.waiting[1:]
		l.started = time.Now()
		q.running = append(q.running, l)
		close(l.granted)
	}
}

func (q *testQueue) join(wt string) *lease {
	q.mu.Lock()
	defer q.mu.Unlock()
	l := &lease{wt: wt, queued: time.Now(), granted: make(chan struct{})}
	q.waiting = append(q.waiting, l)
	q.grant()
	q.notify()
	return l
}

// leave ends a lease, running or waiting.
func (q *testQueue) leave(l *lease) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.running = slices.DeleteFunc(q.running, func(x *lease) bool { return x == l })
	q.waiting = slices.DeleteFunc(q.waiting, func(x *lease) bool { return x == l })
	q.grant()
	q.notify()
}

// state is l's update and a channel closed on the next change.
func (q *testQueue) state(l *lease) (TestUpdate, <-chan struct{}) {
	q.mu.Lock()
	defer q.mu.Unlock()
	u := TestUpdate{State: "queued", Queue: q.snapshotLocked()}
	if i := slices.Index(q.waiting, l); i >= 0 {
		u.Position = i + 1
	} else {
		u.State = "running"
	}
	return u, q.changed
}

func (q *testQueue) snapshot() TestQueue {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.snapshotLocked()
}

func (q *testQueue) snapshotLocked() TestQueue {
	s := TestQueue{Slots: q.slots, Running: []TestHolder{}, Waiting: []TestHolder{}}
	for _, l := range q.running {
		s.Running = append(s.Running, TestHolder{l.wt, l.started})
	}
	for _, l := range q.waiting {
		s.Waiting = append(s.Waiting, TestHolder{l.wt, l.queued})
	}
	return s
}

// heartbeat is how often a waiting client hears from the queue even when
// nothing moves, so it can say how long it has waited.
const heartbeat = 15 * time.Second

// serveLease is POST /tests/lease?wt=name: it streams TestUpdates while the
// run waits, one "running" update once it has a slot, and then holds the
// slot until the client closes the connection.
func (d *Daemon) serveLease(w http.ResponseWriter, r *http.Request) {
	wt := r.URL.Query().Get("wt")
	if wt == "" {
		wt = "unnamed"
	}
	l := d.tests.join(wt)
	defer func() {
		d.tests.leave(l)
		d.testEvent(wt, "test slot released")
	}()
	w.Header().Set("Content-Type", "application/x-ndjson")
	enc := json.NewEncoder(w)
	fl, _ := w.(http.Flusher)
	send := func(u TestUpdate) bool {
		if enc.Encode(u) != nil {
			return false
		}
		if fl != nil {
			fl.Flush()
		}
		return true
	}
	t := time.NewTicker(heartbeat)
	defer t.Stop()
	for {
		u, changed := d.tests.state(l)
		if !send(u) {
			return
		}
		if u.State == "running" {
			d.testEvent(wt, "test slot granted after "+time.Since(l.queued).Round(time.Second).String())
			break
		}
		d.testEvent(wt, "test queued at position "+strconv.Itoa(u.Position))
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		case <-t.C:
		}
	}
	// Running: the slot is the client's until it hangs up.
	<-r.Context().Done()
}

// testEvent notes a test queue event in the worktree's log, if it is up.
func (d *Daemon) testEvent(wt, msg string) {
	d.mu.Lock()
	_, up := d.wts[wt]
	d.mu.Unlock()
	d.logf("%s: %s", wt, msg)
	if up {
		d.hub.systemLine(wt, msg)
	}
}

// Lease joins the test queue as wt and returns the updates: queued ones,
// then one "running" once a slot is this run's. The slot is held until ctx
// ends; the channel closes if the daemon goes away.
func (c *Client) Lease(ctx context.Context, wt string) (<-chan TestUpdate, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", "http://flashpoint/tests/lease?wt="+url.QueryEscape(wt), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, &APIError{Status: resp.StatusCode, Msg: resp.Status}
	}
	out := make(chan TestUpdate, 16)
	go func() {
		defer close(out)
		defer resp.Body.Close()
		dec := json.NewDecoder(resp.Body)
		for {
			var u TestUpdate
			if dec.Decode(&u) != nil {
				return
			}
			select {
			case out <- u:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

// Tests is the test queue now.
func (c *Client) Tests() (TestQueue, error) {
	var q TestQueue
	return q, c.do("GET", "/tests", nil, &q)
}

package daemon

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/danielloader/flashpoint/internal/config"
	"github.com/danielloader/flashpoint/internal/event"
)

// queues limit how much of the same kind happens at once across every
// worktree: integration tests start containers, say, and a machine runs only
// so many suites well. What shares a keyword shares a queue: first come,
// first served. A slot is held by an open connection, so a run whose client
// dies frees its slot at once.
type queues struct {
	limits map[string]int // this machine's own, by keyword

	mu      sync.Mutex
	running []*lease
	waiting []*lease
	changed chan struct{} // closed and replaced on every change
	last    uint64        // the last lease's id
	recent  []Run         // those that have ended, oldest first
	file    string        // where they are kept too, a line of JSON each
}

// The keyword of flashpoint test, and that of a command given none.
const (
	TestKey    = "test"
	DefaultKey = "default"
)

// maxOf is how many of a keyword run at once if nobody says otherwise. A
// test suite, with its containers, runs alone.
func maxOf(key string) int {
	if key == TestKey {
		return 1
	}
	return 2
}

// LeaseRequest asks for a slot.
type LeaseRequest struct {
	Key      string
	Worktree string
	// Max is how many of Key may run at once for this one to start, by the
	// command's own word, and Config by its project's; 0 for no word. The
	// machine's limit comes between them.
	Max, Config int
	// Nested is whether it runs inside a run that has a slot in another
	// queue, whose use has this one's in it.
	Nested bool
}

type lease struct {
	LeaseRequest
	id   uint64
	exit *int
	// cancelled is whether somebody has asked it to end. One that waits is
	// out of the queue then; one that runs keeps its slot until it has gone.
	cancelled bool
	pid       int // the client's, whose children are the run
	queued    time.Time
	started   time.Time
}

// Holder is one run in a queue.
type Holder struct {
	// ID is what cancels it, until the daemon restarts.
	ID       uint64 `json:"id"`
	Worktree string `json:"worktree"`
	// Since is when it started running, or joined the queue.
	Since time.Time `json:"since"`
	// WaitedMs is how long it waited before it started.
	WaitedMs int64 `json:"waitedMs,omitempty"`

	pid    int
	nested bool
}

func (h Holder) Waited() time.Duration { return time.Duration(h.WaitedMs) * time.Millisecond }

// Run is a command that has ended.
type Run struct {
	Key      string    `json:"key"`
	Worktree string    `json:"worktree"`
	Started  time.Time `json:"started"`
	WaitedMs int64     `json:"waitedMs"` // for its slot, before it started
	RanMs    int64     `json:"ranMs"`
	// Exit is its exit code; absent if flashpoint was killed under it.
	Exit *int `json:"exit,omitempty"`
	// Cancelled is whether somebody ended it from outside.
	Cancelled bool `json:"cancelled,omitempty"`
}

func (r Run) Waited() time.Duration { return time.Duration(r.WaitedMs) * time.Millisecond }
func (r Run) Ran() time.Duration    { return time.Duration(r.RanMs) * time.Millisecond }

// Ended is when it did.
func (r Run) Ended() time.Time { return r.Started.Add(r.Ran()) }

// Result is how it ended, in a word or two.
func (r Run) Result() string {
	switch {
	case r.Cancelled:
		return "cancelled"
	case r.Exit == nil:
		return "killed"
	case *r.Exit == 0:
		return "done"
	}
	return fmt.Sprintf("failed (exit %d)", *r.Exit)
}

// QueueList is GET /queues: those with something in them, by keyword, and
// what has ended, the latest last.
type QueueList struct {
	Queues []Queue `json:"queues"`
	Recent []Run   `json:"recent"`
}

// Queue is what runs and what waits under one keyword, in order.
type Queue struct {
	Key string `json:"key"`
	// Max is how many may run at once, by the word of the last to join.
	Max     int      `json:"max"`
	Running []Holder `json:"running"`
	Waiting []Holder `json:"waiting"`
}

// QueueUpdate is one line of POST /queues/lease's stream.
type QueueUpdate struct {
	// State is "queued", "running", or "cancelled": then the client ends what
	// it runs, if it has started, and hangs up.
	State string `json:"state"`
	// ID names this run, to say how it ended or to cancel it.
	ID uint64 `json:"id"`
	// Position is this run's place among the waiting, from 1.
	Position int   `json:"position,omitempty"`
	Queue    Queue `json:"queue"`
}

func newQueues(limits map[string]int) *queues {
	return &queues{limits: limits, changed: make(chan struct{})}
}

// notify wakes everyone watching; mu is held.
func (q *queues) notify() {
	close(q.changed)
	q.changed = make(chan struct{})
}

// grant gives free slots to those that wait; mu is held.
func (q *queues) grant() {
	running, behind := map[string]int{}, map[string]bool{}
	for _, l := range q.running {
		running[l.Key]++
	}
	q.waiting = slices.DeleteFunc(q.waiting, func(l *lease) bool {
		// Nobody passes one that joined before it.
		if behind[l.Key] || running[l.Key] >= l.Max {
			behind[l.Key] = true
			return false
		}
		running[l.Key]++
		l.started = time.Now()
		q.running = append(q.running, l)
		return true
	})
}

func (q *queues) join(r LeaseRequest, pid int) *lease {
	q.mu.Lock()
	defer q.mu.Unlock()
	// The first that says anything.
	r.Max = cmp.Or(max(r.Max, 0), q.limits[r.Key], max(r.Config, 0), maxOf(r.Key))
	q.last++
	l := &lease{LeaseRequest: r, id: q.last, pid: pid, queued: time.Now()}
	q.waiting = append(q.waiting, l)
	q.grant()
	q.notify()
	return l
}

// leave ends a lease, running or waiting.
func (q *queues) leave(l *lease) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if slices.Contains(q.running, l) {
		q.record(Run{Key: l.Key, Worktree: l.Worktree, Started: l.started, Exit: l.exit, Cancelled: l.cancelled,
			WaitedMs: l.started.Sub(l.queued).Milliseconds(), RanMs: time.Since(l.started).Milliseconds()})
	}
	q.running = slices.DeleteFunc(q.running, func(x *lease) bool { return x == l })
	q.waiting = slices.DeleteFunc(q.waiting, func(x *lease) bool { return x == l })
	q.grant()
	q.notify()
}

// cancel asks the run to end, and reports whether there is one by that id.
func (q *queues) cancel(id uint64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, l := range slices.Concat(q.running, q.waiting) {
		if l.id != id {
			continue
		}
		l.cancelled = true
		q.waiting = slices.DeleteFunc(q.waiting, func(x *lease) bool { return x == l })
		q.grant() // it may have been in the way of the next
		q.notify()
		return true
	}
	return false
}

// ended notes the exit code of a run that is about to leave.
func (q *queues) ended(id uint64, exit int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, l := range q.running {
		if l.id == id {
			l.exit = &exit
		}
	}
}

// keepRuns is how many ended runs are remembered.
const keepRuns = 500

// record remembers a run; mu is held.
func (q *queues) record(r Run) {
	q.recent = append(q.recent, r)
	q.recent = q.recent[max(0, len(q.recent)-keepRuns):]
	if q.file == "" {
		return
	}
	// A history is not worth failing for.
	if f, err := os.OpenFile(q.file, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		json.NewEncoder(f).Encode(r)
		f.Close()
	}
}

// restore reads the runs of the daemons before this one, and drops the
// oldest from the file.
func (q *queues) restore(file string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.file = file
	b, err := os.ReadFile(file)
	if err != nil {
		return
	}
	lines := 0
	for l := range bytes.Lines(b) {
		lines++
		var r Run
		if json.Unmarshal(l, &r) == nil && r.Key != "" {
			q.recent = append(q.recent, r)
		}
	}
	q.recent = q.recent[max(0, len(q.recent)-keepRuns):]
	if lines == len(q.recent) {
		return
	}
	var kept bytes.Buffer
	enc := json.NewEncoder(&kept)
	for _, r := range q.recent {
		enc.Encode(r)
	}
	if os.WriteFile(file+".tmp", kept.Bytes(), 0o600) == nil {
		os.Rename(file+".tmp", file)
	}
}

// list is what GET /queues says.
func (q *queues) list() QueueList {
	q.mu.Lock()
	defer q.mu.Unlock()
	return QueueList{q.snapshotLocked(), append([]Run{}, q.recent...)}
}

// state is l's update and a channel closed on the next change.
func (q *queues) state(l *lease) (QueueUpdate, <-chan struct{}) {
	q.mu.Lock()
	defer q.mu.Unlock()
	u := QueueUpdate{State: "running", ID: l.id}
	for _, k := range q.snapshotLocked() {
		if k.Key == l.Key {
			u.Queue = k
		}
	}
	switch {
	case l.cancelled:
		u.State = "cancelled"
	case slices.Contains(q.waiting, l):
		u.State = "queued"
		for _, w := range q.waiting {
			if w.Key == l.Key {
				u.Position++
			}
			if w == l {
				break
			}
		}
	}
	return u, q.changed
}

func (q *queues) snapshot() []Queue {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.snapshotLocked()
}

// snapshotLocked is every queue with something in it, by keyword.
func (q *queues) snapshotLocked() []Queue {
	at := map[string]*Queue{}
	of := func(l *lease) *Queue {
		if at[l.Key] == nil {
			at[l.Key] = &Queue{Key: l.Key, Running: []Holder{}, Waiting: []Holder{}}
		}
		at[l.Key].Max = l.Max
		return at[l.Key]
	}
	for _, l := range q.running {
		k := of(l)
		k.Running = append(k.Running, Holder{Worktree: l.Worktree, Since: l.started, WaitedMs: l.started.Sub(l.queued).Milliseconds(),
			ID: l.id, pid: l.pid, nested: l.Nested})
	}
	for _, l := range q.waiting {
		k := of(l)
		k.Waiting = append(k.Waiting, Holder{ID: l.id, Worktree: l.Worktree, Since: l.queued})
	}
	out := make([]Queue, 0, len(at))
	for _, key := range slices.Sorted(maps.Keys(at)) {
		out = append(out, *at[key])
	}
	return out
}

// heartbeat is how often a waiting client hears from the queue even when
// nothing moves, so it can say how long it has waited.
const heartbeat = 15 * time.Second

// serveLease is POST /queues/lease, with a LeaseRequest and the client's pid
// in its query: it streams QueueUpdates while the run waits, one "running"
// update once it has a slot, and then holds the slot until the client closes
// the connection. "cancelled" can follow any of them, and is the last.
func (d *Daemon) serveLease(w http.ResponseWriter, r *http.Request) {
	v := r.URL.Query()
	number := func(key string) int { n, _ := strconv.Atoi(v.Get(key)); return n }
	req := LeaseRequest{Key: v.Get("key"), Worktree: v.Get("wt"), Max: number("max"), Config: number("config"), Nested: v.Get("nested") != ""}
	if !config.QueueKey.MatchString(req.Key) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "key", "error": fmt.Sprintf("a queue's keyword is lower-case letters, digits and dashes, not %q", req.Key)})
		return
	}
	if req.Worktree == "" {
		req.Worktree = "unnamed"
	}
	wt, key := req.Worktree, req.Key
	l := d.queues.join(req, number("pid"))
	defer func() {
		d.queues.leave(l)
		d.queueEvent(wt, key+" slot released"+l.times())
	}()
	w.Header().Set("Content-Type", "application/x-ndjson")
	enc := json.NewEncoder(w)
	fl, _ := w.(http.Flusher)
	send := func(u QueueUpdate) bool {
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
	u, changed := d.queues.state(l)
	for ; ; u, changed = d.queues.state(l) {
		if !send(u) {
			return
		}
		if u.State == "cancelled" {
			d.queueEvent(wt, key+" cancelled while queued")
			return
		}
		if u.State == "running" {
			d.queueEvent(wt, key+" slot granted after "+time.Since(l.queued).Round(time.Second).String())
			break
		}
		d.queueEvent(wt, key+" queued at position "+strconv.Itoa(u.Position))
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		case <-t.C:
		}
	}
	// Running: the slot is the client's until it hangs up, also once it is
	// cancelled, as what it runs takes a while to stop.
	for {
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		}
		if u, changed = d.queues.state(l); u.State == "cancelled" {
			d.queueEvent(wt, key+" cancelled")
			send(u)
			<-r.Context().Done()
			return
		}
	}
}

// CancelRun ends a run that waits or runs in a queue.
func (d *Daemon) CancelRun(id uint64) error {
	if !d.queues.cancel(id) {
		return fmt.Errorf("nothing with the id %d waits or runs in a queue now", id)
	}
	return nil
}

// times is how long a run that has left waited and ran.
func (l *lease) times() string {
	if l.started.IsZero() {
		return ""
	}
	return fmt.Sprintf("; waited %s, ran %s", event.Seconds(l.started.Sub(l.queued)), event.Seconds(time.Since(l.started)))
}

// queueEvent notes a queue's event in the worktree's log, if it is up.
func (d *Daemon) queueEvent(wt, msg string) {
	d.mu.Lock()
	_, up := d.wts[wt]
	d.mu.Unlock()
	d.logf("%s: %s", wt, msg)
	if up {
		d.hub.systemLine(wt, msg)
	}
}

// Lease joins the queue of r.Key and returns the updates: queued ones, then
// one "running" once a slot is this run's, and one "cancelled" if somebody
// cancels it. The slot is held until ctx ends;
// the channel closes if the daemon goes away.
func (c *Client) Lease(ctx context.Context, r LeaseRequest) (<-chan QueueUpdate, error) {
	v := url.Values{"key": {r.Key}, "wt": {r.Worktree}, "max": {strconv.Itoa(r.Max)}, "config": {strconv.Itoa(r.Config)}, "pid": {strconv.Itoa(os.Getpid())}}
	if r.Nested {
		v.Set("nested", "1")
	}
	req, err := http.NewRequestWithContext(ctx, "POST", "http://flashpoint/queues/lease?"+v.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		e := &APIError{Status: resp.StatusCode}
		if json.NewDecoder(resp.Body).Decode(e) != nil || e.Msg == "" {
			e.Msg = resp.Status
		}
		return nil, e
	}
	out := make(chan QueueUpdate, 16)
	go func() {
		defer close(out)
		defer resp.Body.Close()
		dec := json.NewDecoder(resp.Body)
		for {
			var u QueueUpdate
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

// Ended tells how the run that the update's id names ended. Its slot is free
// once its lease's context ends.
func (c *Client) Ended(id uint64, exit int) error {
	return c.do("POST", fmt.Sprintf("/queues/ended?id=%d&exit=%d", id, exit), nil, nil)
}

// Cancel ends a run that waits or runs in a queue.
func (c *Client) Cancel(id uint64) error {
	return c.do("POST", fmt.Sprintf("/queues/%d/cancel", id), nil, nil)
}

// Queues are those with something in them now, and what has ended.
func (c *Client) Queues() (QueueList, error) {
	var q QueueList
	return q, c.do("GET", "/queues", nil, &q)
}

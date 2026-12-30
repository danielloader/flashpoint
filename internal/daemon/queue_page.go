package daemon

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/danielloader/flashpoint/internal/event"
)

// QueueRun is what a worktree has in one queue.
type QueueRun struct {
	Key string `json:"key"`
	// State is "running", "2 running", "queued #2" (its place) or both; or
	// how the last run ended, for a while.
	State string `json:"state"`
	// Since is when the first of them started, or joined, or the last ended.
	Since time.Time `json:"since"`
	// Times are how long it waited, and ran.
	Times string `json:"times,omitempty"`

	tone  string
	ended bool
}

// Age is how long it has run or waited, or how long ago it ended.
func (q QueueRun) Age() string {
	if q.ended {
		return event.Ago(time.Since(q.Since))
	}
	return event.Seconds(time.Since(q.Since))
}

// Tone is Bootstrap's word for the state's colour.
func (q QueueRun) Tone() string { return q.tone }

// showEnded is how long the last run stays in sight once it has ended.
const showEnded = time.Hour

// QueueRow is one queue of the whole machine, on the page.
type QueueRow struct {
	Queue
	Used, Free int

	usage map[uint64]Usage // of those that run, by id
}

// row is what the run's use is measured as. No component or service has such
// a name.
func (h Holder) row() string { return fmt.Sprintf("[%d]", h.ID) }

// QueueLine is one slot of a queue, or one place behind them.
type QueueLine struct {
	ID       uint64 // of the run, 0 for a free slot
	Place    string // "1", a slot; "#1", first in line
	Worktree string
	State    string // "running", "available" or "waiting"
	Tone     string // Bootstrap's word for its colour
	Time     string // how long it has run, or waited
	Waited   string // how long it had waited before it ran
	Usage    *Usage // what it uses, if it runs
}

// Lines are the queue's slots, used and available, and who waits for one. A
// long row of either is cut short: More says by how many.
func (q QueueRow) Lines() (out []QueueLine) {
	for i, h := range q.Running {
		u := q.usage[h.ID]
		out = append(out, QueueLine{ID: h.ID, Place: strconv.Itoa(i + 1), Worktree: h.Worktree, State: "running", Tone: "primary",
			Time: event.Seconds(time.Since(h.Since)), Waited: event.Seconds(h.Waited()), Usage: &u})
	}
	for i := range min(q.Free, mostLines) {
		out = append(out, QueueLine{Place: strconv.Itoa(q.Used + i + 1), State: "available", Tone: "success"})
	}
	for i, h := range q.Waiting[:min(len(q.Waiting), mostLines)] {
		out = append(out, QueueLine{ID: h.ID, Place: fmt.Sprintf("#%d", i+1), Worktree: h.Worktree, State: "waiting", Tone: "warning", Time: event.Seconds(time.Since(h.Since))})
	}
	return out
}

// mostLines is how many free slots, and how many that wait, are listed.
const mostLines = 5

// More says how many of each Lines left out.
func (q QueueRow) More() string {
	var out []string
	if n := q.Free - mostLines; n > 0 {
		out = append(out, fmt.Sprintf("%d more available", n))
	}
	if n := len(q.Waiting) - mostLines; n > 0 {
		out = append(out, fmt.Sprintf("%d more waiting", n))
	}
	return strings.Join(out, ", ")
}

// queueTable is every queue there is to use: those with something in them,
// flashpoint's own, and those that this machine or a project here limits.
func (d *Daemon) queueTable() []QueueRow {
	limits := map[string]int{TestKey: 0, DefaultKey: 0}
	d.mu.Lock()
	for _, w := range d.wts {
		for key, n := range w.plan.Queues {
			limits[key] = max(limits[key], n)
		}
	}
	d.mu.Unlock()
	for key, n := range d.opts.Queues {
		limits[key] = n
	}
	rows := map[string]QueueRow{}
	for key, n := range limits {
		rows[key] = QueueRow{Queue: Queue{Key: key, Max: cmp.Or(n, maxOf(key))}}
	}
	for _, q := range d.queues.snapshot() {
		row := QueueRow{Queue: q, usage: map[uint64]Usage{}}
		for _, h := range q.Running {
			if u, ok := d.usageOf(h.Worktree, h.row()); ok {
				row.usage[h.ID] = u
			}
		}
		rows[q.Key] = row
	}
	var out []QueueRow
	for _, key := range slices.Sorted(maps.Keys(rows)) {
		r := rows[key]
		r.Used = len(r.Running)
		r.Free = max(0, r.Max-r.Used)
		out = append(out, r)
	}
	return out
}

// queueRuns is what the worktree has in each queue, or had last.
func queueRuns(all QueueList, wt string) (out []QueueRun) {
	shown := map[string]bool{}
	for _, q := range all.Queues {
		run := QueueRun{Key: q.Key, tone: "secondary"}
		running, place := 0, 0
		for _, h := range q.Running {
			if h.Worktree != wt {
				continue
			}
			if running++; running == 1 {
				run.Since, run.tone = h.Since, "primary"
				run.Times = "waited " + event.Seconds(h.Waited())
			}
		}
		for i, h := range q.Waiting {
			if h.Worktree == wt && place == 0 {
				if place = i + 1; running == 0 {
					run.Since = h.Since
				}
			}
		}
		var state []string
		switch {
		case running == 1:
			state = append(state, "running")
		case running > 1:
			state = append(state, fmt.Sprintf("%d running", running))
		}
		if place > 0 {
			state = append(state, fmt.Sprintf("queued #%d", place))
		}
		if run.State = strings.Join(state, ", "); run.State != "" {
			shown[q.Key] = true
			out = append(out, run)
		}
	}
	for _, r := range slices.Backward(all.Recent) {
		if shown[r.Key] || r.Worktree != wt || time.Since(r.Ended()) > showEnded {
			continue
		}
		shown[r.Key] = true
		run := QueueRun{Key: r.Key, State: r.Result(), Since: r.Ended(), tone: "danger", ended: true}
		switch {
		case r.Cancelled:
			run.tone = "secondary"
		case r.Exit != nil && *r.Exit == 0:
			run.tone = "success"
		}
		run.Times = "waited " + event.Seconds(r.Waited()) + " · ran " + event.Seconds(r.Ran())
		out = append(out, run)
	}
	slices.SortFunc(out, func(a, b QueueRun) int { return strings.Compare(a.Key, b.Key) })
	return out
}

package daemon

import (
	"slices"
	"sync"
	"time"

	"github.com/danielloader/flashpoint/internal/event"
)

// Event is one thing that happened in one worktree, as GET /events streams
// it: a log line, a status change, or the worktree going away. Dropped
// counts events a slow viewer missed just before this one.
type Event struct {
	Worktree string        `json:"wt"`
	Line     *event.Line   `json:"line,omitempty"`
	Status   *event.Status `json:"status,omitempty"`
	Gone     bool          `json:"gone,omitempty"`
	// Reason says why a worktree went, when it wasn't a plain down.
	Reason  string `json:"reason,omitempty"`
	Dropped int    `json:"dropped,omitempty"`
}

// backlogLines is how many lines per worktree a new viewer can catch up on.
const backlogLines = 5000

// subBuffer is how far a viewer may fall behind before events are dropped.
const subBuffer = 4096

// hub fans every worktree's events out to any number of viewers, and keeps
// a backlog so a viewer that attaches late sees recent history. A slow
// viewer loses events rather than slowing a build.
type hub struct {
	mu     sync.Mutex
	status map[string]event.Status
	lines  map[string][]event.Line
	order  []string // worktrees in the order they appeared
	subs   map[*sub]struct{}
}

type sub struct {
	wt      string // "" for every worktree
	ch      chan Event
	dropped int
}

func newHub() *hub {
	return &hub{status: map[string]event.Status{}, lines: map[string][]event.Line{}, subs: map[*sub]struct{}{}}
}

func (h *hub) line(wt string, l event.Line) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.touch(wt)
	ls := append(h.lines[wt], l)
	if len(ls) > backlogLines+backlogLines/4 {
		ls = append([]event.Line(nil), ls[len(ls)-backlogLines:]...)
	}
	h.lines[wt] = ls
	h.publish(Event{Worktree: wt, Line: &l})
}

func (h *hub) setStatus(wt string, st event.Status) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.touch(wt)
	h.status[wt] = st
	h.publish(Event{Worktree: wt, Status: &st})
}

// systemLine adds a note from the daemon itself to a worktree's log.
func (h *hub) systemLine(wt, text string) {
	h.line(wt, event.Line{Time: time.Now(), Source: event.System, Kind: event.Info, Text: text})
}

// remove forgets a worktree and tells viewers it is gone, and why.
func (h *hub) remove(wt, reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.status, wt)
	delete(h.lines, wt)
	for i, n := range h.order {
		if n == wt {
			h.order = append(h.order[:i], h.order[i+1:]...)
			break
		}
	}
	h.publish(Event{Worktree: wt, Gone: true, Reason: reason})
}

// pause is remove for a suspended worktree: its lines stay, to say what
// happened before.
func (h *hub) pause(wt, reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.status, wt)
	h.publish(Event{Worktree: wt, Gone: true, Reason: reason})
}

func (h *hub) touch(wt string) {
	if _, ok := h.status[wt]; ok {
		return
	}
	if _, ok := h.lines[wt]; ok {
		return
	}
	h.order = append(h.order, wt)
}

// publish runs with mu held.
func (h *hub) publish(e Event) {
	for s := range h.subs {
		if s.wt != "" && s.wt != e.Worktree {
			continue
		}
		if s.dropped > 0 {
			select {
			case s.ch <- Event{Worktree: e.Worktree, Dropped: s.dropped}:
				s.dropped = 0
			default:
				s.dropped++
				continue
			}
		}
		select {
		case s.ch <- e:
		default:
			s.dropped++
		}
	}
}

// subscribe returns the backlog (each worktree's status, then up to n of
// its latest lines, of source alone if it is not "") and a channel of what
// happens next. wt "" means every worktree. Call the returned func to stop.
func (h *hub) subscribe(wt string, source event.Source, n int) ([]Event, <-chan Event, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var backlog []Event
	for _, name := range h.order {
		if wt != "" && name != wt {
			continue
		}
		if st, ok := h.status[name]; ok {
			backlog = append(backlog, Event{Worktree: name, Status: &st})
		}
		ls := h.lines[name]
		if source != "" {
			ls = slices.DeleteFunc(slices.Clone(ls), func(l event.Line) bool { return l.Source != source })
		}
		if n >= 0 && len(ls) > n {
			ls = ls[len(ls)-n:]
		}
		for i := range ls {
			backlog = append(backlog, Event{Worktree: name, Line: &ls[i]})
		}
	}
	s := &sub{wt: wt, ch: make(chan Event, subBuffer)}
	h.subs[s] = struct{}{}
	return backlog, s.ch, func() {
		h.mu.Lock()
		delete(h.subs, s)
		h.mu.Unlock()
	}
}

// sinkFor is the event.Sink a worktree's runner writes to.
func (h *hub) sinkFor(wt string) event.Sink { return hubSink{h: h, wt: wt} }

type hubSink struct {
	h  *hub
	wt string
}

func (s hubSink) Line(l event.Line)      { s.h.line(s.wt, l) }
func (s hubSink) Status(st event.Status) { s.h.setStatus(s.wt, st) }

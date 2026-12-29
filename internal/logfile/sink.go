package logfile

import (
	"fmt"
	"strings"
	"sync"

	"github.com/charmbracelet/x/ansi"

	"github.com/danielloader/flashpoint/internal/event"
)

// All is the log of everything, interleaved and labelled. Each component's
// own output is in the log of its name, and what flashpoint says about them
// in event.System's.
const All = "all"

// Sink is an event.Sink that keeps recent lines, by log, for `flashpoint
// logs`.
type Sink struct {
	mu    sync.Mutex
	names []string
	rings map[string]*ring
	subs  map[*follower]struct{}
}

// follower is a reader of one log's new lines. One that falls behind loses
// some rather than slow a build.
type follower struct {
	name string
	ch   chan string
	lost int
}

const ringLines = 5000

// New returns a Sink for the named components.
func New(components []string) *Sink {
	s := &Sink{rings: map[string]*ring{}, subs: map[*follower]struct{}{}}
	s.names = append(append(s.names, components...), string(event.System), All)
	for _, name := range s.names {
		s.rings[name] = &ring{}
	}
	return s
}

// Names lists the logs.
func (s *Sink) Names() []string { return s.names }

// logs says which logs a line belongs to.
func logs(l event.Line) []string {
	out := []string{All}
	if l.Source != event.System && l.Kind != event.Info && l.Kind != event.Error {
		out = append(out, string(l.Source))
	}
	if l.Kind != event.Output || l.Source == event.System {
		out = append(out, string(event.System))
	}
	return out
}

// Line implements event.Sink.
func (s *Sink) Line(l event.Line) {
	text := ansi.Strip(strings.TrimRight(l.Text, "\r"))
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, name := range logs(l) {
		r := s.rings[name]
		if r == nil {
			continue
		}
		body := text
		if name != string(l.Source) || name == string(event.System) {
			sep := "│"
			if l.Kind == event.Info || l.Kind == event.Error {
				sep = "▸"
			}
			body = fmt.Sprintf("%s %s %s", l.Source, sep, text)
		}
		r.add(body, l.Kind == event.Marker && strings.Contains(text, " started"))
		if l.Kind == event.Marker && strings.HasSuffix(text, "no change") {
			r.noChange()
		}
		for f := range s.subs {
			if f.name == name {
				f.send(body)
			}
		}
	}
}

// Status implements event.Sink.
func (s *Sink) Status(event.Status) {}

func (f *follower) send(l string) {
	if f.lost > 0 {
		select {
		case f.ch <- fmt.Sprintf("… %d lines dropped (this reader fell behind)", f.lost):
			f.lost = 0
		default:
		}
	}
	select {
	case f.ch <- l:
	default:
		f.lost++
	}
}

// Follow is Tail, and a channel of the lines that come after. Call stop to
// end it.
func (s *Sink) Follow(name string, n int, sinceBuild bool) (lines []string, more <-chan string, stop func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := &follower{name: name, ch: make(chan string, 4096)}
	s.subs[f] = struct{}{}
	if r := s.rings[name]; r != nil {
		lines = r.tail(n, sinceBuild)
	}
	return lines, f.ch, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.subs, f)
	}
}

// Tail returns the last n lines of a log (all of them for n <= 0), or only
// those since the last build started.
func (s *Sink) Tail(name string, n int, sinceBuild bool) ([]string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rings[name]
	if !ok {
		return nil, false
	}
	return r.tail(n, sinceBuild), true
}

type ring struct {
	lines     []string
	lastBuild int // index of the last build's start marker, or -1
	has       bool
	prev      int // lastBuild before that, to go back to
	hadPrev   bool
}

func (r *ring) add(line string, buildStart bool) {
	r.lines = append(r.lines, line)
	if buildStart {
		r.prev, r.hadPrev = r.lastBuild, r.has
		r.lastBuild, r.has = len(r.lines)-1, true
	}
	if over := len(r.lines) - ringLines; over > ringLines/5 {
		r.lines = append([]string(nil), r.lines[over:]...)
		r.lastBuild -= over
		if r.prev -= over; r.prev < 0 {
			r.hadPrev = false
		}
		if r.lastBuild < 0 {
			r.has = false
		}
	}
}

// noChange undoes the last build's start marker: that build changed
// nothing, so the server's lines since the one before are still the ones to
// read.
func (r *ring) noChange() {
	if r.hadPrev {
		r.lastBuild, r.hadPrev = r.prev, false
	}
}

func (r *ring) tail(n int, sinceBuild bool) []string {
	lines := r.lines
	if sinceBuild && r.has {
		lines = lines[r.lastBuild:]
	}
	if n > 0 && len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return append([]string(nil), lines...)
}

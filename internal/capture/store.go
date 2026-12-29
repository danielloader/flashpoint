package capture

import (
	"encoding/json"
	"slices"
	"strings"
	"sync"

	"github.com/danielloader/flashpoint/internal/logfile"
)

// maxKeptBytes bounds the bodies kept in memory, on top of the count.
const maxKeptBytes = 32 << 20

// Store keeps the latest exchanges in memory and appends every one to a
// JSON Lines file. Adding never waits for the disk: the file is a
// logfile.File, which queues lines for a writer goroutine.
type Store struct {
	opts                        Options
	redactHeaders, redactFields map[string]bool

	mu    sync.Mutex
	next  int64
	ring  []Exchange // oldest first
	bytes int
	file  *logfile.File
	fail  bool // the file could not be opened; do not retry
	subs  map[chan Exchange]bool
}

func newStore(opts Options) *Store {
	if opts.Keep <= 0 {
		opts.Keep = 500
	}
	return &Store{
		opts:          opts,
		redactHeaders: lowerSet(DefaultRedactHeaders),
		redactFields:  lowerSet(DefaultRedactFields),
		subs:          map[chan Exchange]bool{},
	}
}

// File is the JSON Lines file, or "".
func (s *Store) File() string { return s.opts.File }

// Len is how many exchanges are kept in memory.
func (s *Store) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.ring)
}

func size(e *Exchange) int { return len(e.Request.Body) + len(e.Response.Body) + 512 }

func (s *Store) add(e Exchange) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	e.ID = s.next
	s.ring = append(s.ring, e)
	s.bytes += size(&e)
	for len(s.ring) > s.opts.Keep || (s.bytes > maxKeptBytes && len(s.ring) > 1) {
		s.bytes -= size(&s.ring[0])
		s.ring[0] = Exchange{}
		s.ring = s.ring[1:]
	}
	for c := range s.subs {
		select {
		case c <- e:
		default: // a slow follower misses lines rather than slow the gateway
		}
	}
	s.write(&e)
}

// write appends e to the file, opening it on first use so a session that
// never captures leaves no file; mu is held.
func (s *Store) write(e *Exchange) {
	if s.opts.File == "" || s.fail {
		return
	}
	if s.file == nil {
		warn := s.opts.Warn
		if warn == nil {
			warn = func(error) {}
		}
		// Bodies can hold secrets redaction missed: owner only.
		f, err := logfile.OpenPrivate(s.opts.File, false, s.opts.FileMaxSize, warn)
		if err != nil {
			s.fail = true
			warn(err)
			return
		}
		s.file = f
	}
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	s.file.Write(append(b, '\n'))
}

func (s *Store) close() {
	s.mu.Lock()
	f := s.file
	s.file, s.fail = nil, true
	for c := range s.subs {
		close(c)
		delete(s.subs, c)
	}
	s.mu.Unlock()
	if f != nil {
		f.Close()
	}
}

// Query selects exchanges.
type Query struct {
	N      int            // the last N; 0 for all kept
	Failed bool           // only failures
	Builds map[string]int // only these builds, by component; nil for any
	To     []string       // only requests to these; none for any
	Path   string         // only URLs under this path
	After  int64          // only IDs after this one
}

// Match reports whether e is selected, ignoring N.
func (q Query) Match(e *Exchange) bool {
	if q.Failed && !e.Failed() {
		return false
	}
	if q.Builds != nil && e.Build != q.Builds[e.To] {
		return false
	}
	if len(q.To) > 0 && !slices.Contains(q.To, e.To) {
		return false
	}
	if q.After > 0 && e.ID <= q.After {
		return false
	}
	if q.Path != "" {
		path, _, _ := strings.Cut(e.URL, "?")
		if path != q.Path && !strings.HasPrefix(path, strings.TrimSuffix(q.Path, "/")+"/") {
			return false
		}
	}
	return true
}

// List returns the selected exchanges, oldest first.
func (s *Store) List(q Query) []Exchange {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Exchange
	for i := len(s.ring) - 1; i >= 0 && (q.N <= 0 || len(out) < q.N); i-- {
		if q.Match(&s.ring[i]) {
			out = append(out, s.ring[i])
		}
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// Get returns the exchange with id, if it is still kept.
func (s *Store) Get(id int64) (Exchange, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.ring {
		if s.ring[i].ID == id {
			return s.ring[i], true
		}
	}
	return Exchange{}, false
}

// Subscribe returns a channel of new exchanges, and a function that ends
// the subscription. The channel closes when the store does.
func (s *Store) Subscribe() (<-chan Exchange, func()) {
	c := make(chan Exchange, 256)
	s.mu.Lock()
	s.subs[c] = true
	s.mu.Unlock()
	return c, func() {
		s.mu.Lock()
		if s.subs[c] {
			delete(s.subs, c)
			close(c)
		}
		s.mu.Unlock()
	}
}

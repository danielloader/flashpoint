package capture

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Recorder keeps the exchanges the gateway reports for one worktree. The
// gateway is Traefik, whose tap middleware posts one record for a request
// and one for its response; Tap joins them. A Recorder's methods are safe
// for concurrent use and do nothing on a nil Recorder.
type Recorder struct {
	opts  Options
	store *Store

	mu      sync.Mutex
	on      []string            // whose requests are recorded; none when off
	builds  map[string]int      // each component's running build
	pending map[string]Exchange // requests whose response has not come
	order   []string            // their ids, oldest first
}

// maxPending bounds the requests waiting for a response.
const maxPending = 1000

// New returns a Recorder.
func New(opts Options) *Recorder {
	if opts.MaxBody <= 0 {
		opts.MaxBody = 64 << 10
	}
	return &Recorder{opts: opts, store: newStore(opts), pending: map[string]Exchange{}, builds: map[string]int{}}
}

// Store is where the exchanges are kept.
func (r *Recorder) Store() *Store {
	if r == nil {
		return nil
	}
	return r.store
}

// Close flushes and closes the exchange file.
func (r *Recorder) Close() {
	if r != nil {
		r.SetCapture(nil)
		r.store.close()
	}
}

// On are the components and services whose requests are recorded.
func (r *Recorder) On() []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.on)
}

// Capturing reports whether requests to name are recorded.
func (r *Recorder) Capturing(name string) bool { return slices.Contains(r.On(), name) }

// MaxBody is how much of each body to record.
func (r *Recorder) MaxBody() int64 { return r.opts.MaxBody }

// SetCapture records requests to the names, and to nothing else.
func (r *Recorder) SetCapture(names []string) {
	if r != nil {
		r.mu.Lock()
		r.on = slices.Clone(names)
		r.mu.Unlock()
	}
}

// SetBuild says which build of a component answers from now on.
func (r *Recorder) SetBuild(name string, n int) {
	if r != nil {
		r.mu.Lock()
		r.builds[name] = n
		r.mu.Unlock()
	}
}

func (r *Recorder) build(name string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.builds[name]
}

// tapRecord is what the tap middleware posts. Bodies are base64 in JSON.
type tapRecord struct {
	ID      string    `json:"id"`
	Kind    string    `json:"kind"` // "request" or "response"
	Time    time.Time `json:"time"`
	Request *struct {
		Method    string      `json:"method"`
		Host      string      `json:"host"`
		URL       string      `json:"url"`
		Headers   http.Header `json:"headers"`
		Body      []byte      `json:"body"`
		Truncated bool        `json:"bodyTruncated"`
	} `json:"request"`
	Response *struct {
		Status    int           `json:"status"`
		Headers   http.Header   `json:"headers"`
		Body      []byte        `json:"body"`
		Truncated bool          `json:"bodyTruncated"`
		Duration  time.Duration `json:"duration"`
	} `json:"response"`
}

// Tap takes one record from the gateway, of a request to name. Records that
// arrive after capture was switched off are dropped, except responses to
// requests already seen.
func (r *Recorder) Tap(name string, body io.Reader) error {
	var t tapRecord
	if err := json.NewDecoder(body).Decode(&t); err != nil {
		return err
	}
	switch {
	case t.ID == "":
		return errors.New("a record needs an id")
	case t.Kind == "request" && t.Request != nil:
		if !r.Capturing(name) {
			return nil
		}
		ex := Exchange{Time: t.Time.Local(), To: name, Host: t.Request.Host, Method: t.Request.Method, URL: t.Request.URL}
		ex.Request = newMessage(t.Request.Headers, t.Request.Body, t.Request.Truncated, r.opts.MaxBody)
		r.mu.Lock()
		r.pending[t.ID] = ex
		r.order = append(r.order, t.ID)
		for len(r.order) > maxPending {
			delete(r.pending, r.order[0])
			r.order = r.order[1:]
		}
		r.mu.Unlock()
		return nil
	case t.Kind == "response" && t.Response != nil:
		r.mu.Lock()
		ex, ok := r.pending[t.ID]
		delete(r.pending, t.ID)
		if i := indexOf(r.order, t.ID); i >= 0 {
			r.order = append(r.order[:i], r.order[i+1:]...)
		}
		r.mu.Unlock()
		if !ok {
			return nil // capture came on, or was cut short, mid-request
		}
		// Not when it was asked: one that waited out a restart was answered
		// by the new build.
		ex.Build = r.build(name)
		ex.Status = t.Response.Status
		ex.DurationMs = float64(t.Response.Duration.Microseconds()) / 1000
		ex.Response = newMessage(t.Response.Headers, t.Response.Body, t.Response.Truncated, r.opts.MaxBody)
		if ex.Status == http.StatusSwitchingProtocols {
			ex.Response.Omitted, ex.Response.Body = "upgrade", ""
		}
		// Traefik's own answer when it cannot reach the app.
		if ex.Status == http.StatusBadGateway && ex.Response.Body == "Bad Gateway" {
			ex.Error = "it did not answer"
		}
		redact(&ex, r.store.redactHeaders, r.store.redactFields)
		r.store.add(ex)
		return nil
	}
	return errors.New("unknown record kind " + strconv.Quote(t.Kind))
}

func indexOf(ids []string, id string) int {
	for i, v := range ids {
		if v == id {
			return i
		}
	}
	return -1
}

// newMessage is one side of an exchange, without the headers the gateway adds.
func newMessage(h http.Header, body []byte, truncated bool, max int64) Message {
	kept := http.Header{}
	for k, v := range h {
		if !strings.HasPrefix(k, "X-Forwarded-") && k != "X-Real-Ip" {
			kept[k] = v
		}
	}
	m := Message{Headers: kept, ContentType: h.Get("Content-Type"), Size: int64(len(body))}
	if n, err := strconv.ParseInt(h.Get("Content-Length"), 10, 64); err == nil && n > m.Size {
		m.Size = n
	}
	m.setBody(body, strings.ToLower(strings.TrimSpace(h.Get("Content-Encoding"))), truncated, max)
	return m
}

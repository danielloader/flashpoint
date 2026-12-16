package capture

import (
	"bytes"
	"compress/gzip"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// record is an exchange in flight. Its fields are touched on the request's
// goroutine, except the request body's tee, which the transport reads on
// its own.
type record struct {
	ex        Exchange
	start     time.Time
	req       *tee
	resp      *tee
	respEnc   string
	streaming bool
	done      bool
	max       int64
}

func (p *Proxy) begin(r *http.Request) *record {
	rec := &record{start: time.Now(), max: p.opts.MaxBody}
	rec.ex = Exchange{
		Time:   rec.start,
		Build:  int(p.build.Load()),
		Method: r.Method,
		URL:    r.URL.RequestURI(),
		Request: Message{
			Headers:     r.Header.Clone(),
			ContentType: r.Header.Get("Content-Type"),
		},
	}
	return rec
}

// wrapRequestBody tees the request body as the transport reads it: no
// extra buffering, and a body the app never reads is never read.
func (rec *record) wrapRequestBody(r *http.Request) {
	if r.Body == nil || r.Body == http.NoBody {
		return
	}
	rec.req = newTee(r.Body, rec.max, isText(rec.ex.Request.ContentType))
	r.Body = rec.req
}

// response notes the response headers and tees its body, unless it is a
// stream or an upgrade, which pass through untouched.
func (rec *record) response(resp *http.Response) {
	rec.ex.Status = resp.StatusCode
	rec.ex.Response.Headers = resp.Header.Clone()
	ct := resp.Header.Get("Content-Type")
	rec.ex.Response.ContentType = ct
	switch {
	case resp.StatusCode == http.StatusSwitchingProtocols:
		rec.streaming, rec.ex.Response.Omitted = true, "upgrade"
		return
	case isStream(ct):
		rec.streaming, rec.ex.Response.Omitted = true, "stream"
		return
	}
	enc := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	keep := isText(ct)
	if enc != "" && enc != "identity" && enc != "gzip" {
		rec.ex.Response.Omitted, keep = "encoded", false
	}
	rec.respEnc = enc
	rec.resp = newTee(resp.Body, rec.max, keep)
	resp.Body = rec.resp
}

func (rec *record) fail(msg string) {
	if rec.ex.Error == "" {
		rec.ex.Error = msg
	}
}

// finish fills in the bodies, sizes and duration.
func (rec *record) finish(max int64) Exchange {
	ex := rec.ex
	ex.DurationMs = float64(time.Since(rec.start).Microseconds()) / 1000
	if rec.req != nil {
		rec.req.fill(&ex.Request, "", max)
	}
	if rec.resp != nil {
		rec.resp.fill(&ex.Response, rec.respEnc, max)
	}
	return ex
}

// tee passes a body through while keeping its first bytes for the record.
type tee struct {
	rc   io.ReadCloser
	keep bool // a text body: keep its first bytes

	mu    sync.Mutex
	buf   []byte
	limit int64
	n     int64
}

func newTee(rc io.ReadCloser, limit int64, keep bool) *tee {
	return &tee{rc: rc, limit: limit, keep: keep}
}

func (t *tee) Read(p []byte) (int, error) {
	n, err := t.rc.Read(p)
	t.mu.Lock()
	t.n += int64(n)
	if t.keep && int64(len(t.buf)) < t.limit {
		t.buf = append(t.buf, p[:min(int64(n), t.limit-int64(len(t.buf)))]...)
	}
	t.mu.Unlock()
	return n, err
}

func (t *tee) Close() error { return t.rc.Close() }

func (t *tee) fill(m *Message, enc string, max int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	m.Size = t.n
	if !t.keep {
		if m.Omitted == "" && t.n > 0 {
			m.Omitted = "binary"
		}
		return
	}
	body, truncated := t.buf, t.n > int64(len(t.buf))
	if enc == "gzip" {
		body, truncated = gunzip(body, max, truncated)
		m.Encoding = "gzip"
	}
	if m.ContentType == "" && !utf8.Valid(body) {
		// No type and not text: say so rather than store noise.
		m.Omitted = "binary"
		return
	}
	m.Body, m.Truncated = strings.ToValidUTF8(string(body), "�"), truncated
}

// gunzip decodes up to max bytes of a gzip body, which may itself have been
// cut short.
func gunzip(raw []byte, max int64, cut bool) ([]byte, bool) {
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, true
	}
	out, err := io.ReadAll(io.LimitReader(zr, max+1))
	truncated := cut || err != nil
	if int64(len(out)) > max {
		out, truncated = out[:max], true
	}
	return out, truncated
}

// isText reports whether a content type is worth keeping as text: JSON,
// text, forms, XML and JavaScript. No type at all counts, and is checked
// for valid UTF-8 later.
func isText(ct string) bool {
	if ct == "" {
		return true
	}
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	switch {
	case strings.HasPrefix(mt, "text/"),
		mt == "application/json", strings.HasSuffix(mt, "+json"),
		mt == "application/xml", strings.HasSuffix(mt, "+xml"),
		mt == "application/x-www-form-urlencoded",
		mt == "application/javascript", mt == "application/graphql":
		return mt != "text/event-stream"
	}
	return false
}

// isStream reports a response that is consumed as it arrives and may never
// end.
func isStream(ct string) bool {
	mt, _, _ := mime.ParseMediaType(ct)
	return mt == "text/event-stream" || mt == "application/x-ndjson" || mt == "application/grpc"
}

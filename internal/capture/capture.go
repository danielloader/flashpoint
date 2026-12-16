// Package capture is a reverse proxy for the API that can record each
// request and response, headers and bodies, for an agent debugging an HTTP
// contract. Capture switches on and off at runtime; while it is off the
// proxy only forwards. It is net/http/httputil.ReverseProxy underneath.
package capture

import (
	"net/http"
	"time"
)

// Options configure a Proxy.
type Options struct {
	// Target is the app's own port on localhost.
	Target int
	// Capture is whether capture starts on.
	Capture bool
	// MaxBody caps each recorded body; default 64KB.
	MaxBody int64
	// RedactHeaders are masked on top of DefaultRedactHeaders.
	RedactHeaders []string
	// RedactFields are JSON fields, form fields and query parameters whose
	// values are masked.
	RedactFields []string
	// Hold bounds how long a request waits while the API restarts before
	// it is answered 503; default 15s.
	Hold time.Duration
	// File is the JSON Lines file exchanges are appended to; "" for none.
	File string
	// FileMaxSize rotates File to File.1 past this size; 0 never.
	FileMaxSize int64
	// Keep bounds the exchanges kept in memory; default 500.
	Keep int
	// Warn is told of a file write error, once.
	Warn func(error)
}

// DefaultRedactHeaders are always masked: credentials have no place in a
// log an agent reads and may paste elsewhere.
var DefaultRedactHeaders = []string{"Authorization", "Cookie", "Set-Cookie", "Proxy-Authorization"}

// Redacted replaces a masked value.
const Redacted = "[redacted]"

// Exchange is one request and its response.
type Exchange struct {
	ID    int64     `json:"id"`
	Time  time.Time `json:"time"`
	Build int       `json:"build"` // the build that had last started
	// Method and URL are the request's; URL is its path and query.
	Method     string  `json:"method"`
	URL        string  `json:"url"`
	Status     int     `json:"status"` // 0 when no response came
	DurationMs float64 `json:"durationMs"`
	// HeldMs is how long of that the proxy held the request while the API
	// restarted.
	HeldMs float64 `json:"heldMs,omitempty"`
	// Error is why the proxy, not the app, answered or gave up: the app
	// not answering, or the API being offline.
	Error    string  `json:"error,omitempty"`
	Request  Message `json:"request"`
	Response Message `json:"response"`
}

// Failed reports whether the exchange is an error: no response, a proxy
// error, or a 4xx or 5xx.
func (e *Exchange) Failed() bool { return e.Status == 0 || e.Status >= 400 || e.Error != "" }

// Message is one side of an exchange.
type Message struct {
	Headers     http.Header `json:"headers,omitempty"`
	ContentType string      `json:"contentType,omitempty"`
	// Size is the body's length on the wire, or as much as passed through.
	Size int64 `json:"size"`
	// Body is the text body, up to the cap; a decoded copy for gzip.
	Body      string `json:"body,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	// Encoding is "gzip" when Body was decoded for the record.
	Encoding string `json:"encoding,omitempty"`
	// Omitted says why there is no body: "binary", "stream", "upgrade" or
	// "encoded" (a content encoding other than gzip).
	Omitted string `json:"omitted,omitempty"`
}

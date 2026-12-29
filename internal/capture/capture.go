// Package capture keeps the requests and responses that reach the API,
// headers and bodies, for an agent debugging an HTTP contract. The daemon's
// gateway reports them; capture switches on and off at runtime.
package capture

import (
	"net/http"
	"time"
)

// Options configure a Recorder.
type Options struct {
	// Capture is whether capture starts on.
	Capture bool
	// MaxBody caps each recorded body; default 64KB.
	MaxBody int64
	// RedactHeaders are masked on top of DefaultRedactHeaders.
	RedactHeaders []string
	// RedactFields are JSON fields, form fields and query parameters whose
	// values are masked.
	RedactFields []string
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

// DefaultRedactFields are always masked too, in JSON, forms and queries.
var DefaultRedactFields = []string{"access_token", "refresh_token", "id_token", "client_secret", "code_verifier", "password"}

// signInFields are masked in a query or form that belongs to an OAuth
// sign-in; elsewhere such common names are left alone.
var signInFields = lowerSet([]string{"code", "state", "nonce"})

// Redacted replaces a masked value.
const Redacted = "[redacted]"

// Exchange is one request and its response.
type Exchange struct {
	ID    int64     `json:"id"`
	Time  time.Time `json:"time"`
	Build int       `json:"build"` // the build that answered
	// Method and URL are the request's; URL is its path and query.
	Method     string  `json:"method"`
	URL        string  `json:"url"`
	Status     int     `json:"status"` // 0 when no response came
	DurationMs float64 `json:"durationMs"`
	// Error is why the gateway, not the app, answered.
	Error    string  `json:"error,omitempty"`
	Request  Message `json:"request"`
	Response Message `json:"response"`
}

// Failed reports whether the exchange is an error: no response, a
// gateway error, or a 4xx or 5xx.
func (e *Exchange) Failed() bool { return e.Status == 0 || e.Status >= 400 || e.Error != "" }

// Message is one side of an exchange.
type Message struct {
	Headers     http.Header `json:"headers,omitempty"`
	ContentType string      `json:"contentType,omitempty"`
	// Size is the body's length on the wire, or as much as was recorded.
	Size int64 `json:"size"`
	// Body is the text body, up to the cap; a decoded copy for gzip.
	Body      string `json:"body,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	// Encoding is "gzip" when Body was decoded for the record.
	Encoding string `json:"encoding,omitempty"`
	// Omitted says why there is no body: "binary", "upgrade", "encoded" (a
	// content encoding other than gzip) or "redirect" (HTML that only
	// repeats the Location).
	Omitted string `json:"omitted,omitempty"`
}

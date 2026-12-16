package capture

import (
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// HAR 1.2 (http://www.softwareishard.com/blog/har-12-spec/), only the
// fields an exchange fills. It is a few structs, so no library: the HAR
// packages in Go either come with a large module (chromedp/cdproto) or a
// CLI and its dependencies (hargo).

// HAR is a HAR file.
type HAR struct {
	Log harLog `json:"log"`
}

type harLog struct {
	Version string     `json:"version"`
	Creator harCreator `json:"creator"`
	Entries []harEntry `json:"entries"`
}

type harCreator struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type harEntry struct {
	StartedDateTime string      `json:"startedDateTime"`
	Time            float64     `json:"time"`
	Request         harRequest  `json:"request"`
	Response        harResponse `json:"response"`
	Cache           struct{}    `json:"cache"`
	Timings         harTimings  `json:"timings"`
	Comment         string      `json:"comment,omitempty"`
}

type harNV struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type harRequest struct {
	Method      string       `json:"method"`
	URL         string       `json:"url"`
	HTTPVersion string       `json:"httpVersion"`
	Cookies     []harNV      `json:"cookies"`
	Headers     []harNV      `json:"headers"`
	QueryString []harNV      `json:"queryString"`
	PostData    *harPostData `json:"postData,omitempty"`
	HeadersSize int          `json:"headersSize"`
	BodySize    int64        `json:"bodySize"`
}

type harPostData struct {
	MimeType string `json:"mimeType"`
	Text     string `json:"text"`
}

type harResponse struct {
	Status      int        `json:"status"`
	StatusText  string     `json:"statusText"`
	HTTPVersion string     `json:"httpVersion"`
	Cookies     []harNV    `json:"cookies"`
	Headers     []harNV    `json:"headers"`
	Content     harContent `json:"content"`
	RedirectURL string     `json:"redirectURL"`
	HeadersSize int        `json:"headersSize"`
	BodySize    int64      `json:"bodySize"`
}

type harContent struct {
	Size     int64  `json:"size"`
	MimeType string `json:"mimeType"`
	Text     string `json:"text,omitempty"`
	Comment  string `json:"comment,omitempty"`
}

type harTimings struct {
	Send    float64 `json:"send"`
	Wait    float64 `json:"wait"`
	Receive float64 `json:"receive"`
}

// ToHAR exports exchanges as HAR. host is the API's public address, for
// absolute URLs.
func ToHAR(exs []Exchange, host, version string) HAR {
	h := HAR{Log: harLog{Version: "1.2", Creator: harCreator{"flashpoint", version}, Entries: []harEntry{}}}
	for _, e := range exs {
		u := "http://" + host + e.URL
		var query []harNV
		if parsed, err := url.Parse(u); err == nil {
			for _, k := range slices.Sorted(maps.Keys(parsed.Query())) {
				for _, v := range parsed.Query()[k] {
					query = append(query, harNV{k, v})
				}
			}
		}
		en := harEntry{
			StartedDateTime: e.Time.Format(time.RFC3339Nano),
			Time:            e.DurationMs,
			Request: harRequest{
				Method: e.Method, URL: u, HTTPVersion: "HTTP/1.1",
				Cookies: []harNV{}, Headers: nvs(e.Request.Headers), QueryString: orEmpty(query),
				HeadersSize: -1, BodySize: e.Request.Size,
			},
			Response: harResponse{
				Status: e.Status, StatusText: http.StatusText(e.Status), HTTPVersion: "HTTP/1.1",
				Cookies: []harNV{}, Headers: nvs(e.Response.Headers),
				Content:     harContent{Size: e.Response.Size, MimeType: e.Response.ContentType, Text: e.Response.Body, Comment: note(e.Response)},
				HeadersSize: -1, BodySize: e.Response.Size,
			},
			Timings: harTimings{Wait: e.DurationMs},
			Comment: strings.TrimSpace("flashpoint #" + itoa(e.ID) + " build " + itoa(int64(e.Build)) + " " + e.Error),
		}
		if e.Request.Body != "" {
			en.Request.PostData = &harPostData{MimeType: e.Request.ContentType, Text: e.Request.Body}
		}
		h.Log.Entries = append(h.Log.Entries, en)
	}
	return h
}

func note(m Message) string {
	var parts []string
	if m.Omitted != "" {
		parts = append(parts, m.Omitted+" body not recorded")
	}
	if m.Encoding != "" {
		parts = append(parts, "decoded from "+m.Encoding)
	}
	if m.Truncated {
		parts = append(parts, "truncated")
	}
	return strings.Join(parts, "; ")
}

func nvs(h http.Header) []harNV {
	out := []harNV{}
	for _, k := range slices.Sorted(maps.Keys(h)) {
		for _, v := range h[k] {
			out = append(out, harNV{k, v})
		}
	}
	return out
}

func orEmpty(s []harNV) []harNV {
	if s == nil {
		return []harNV{}
	}
	return s
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

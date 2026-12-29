package capture

import (
	"bytes"
	"compress/gzip"
	"io"
	"mime"
	"strings"
	"unicode/utf8"
)

// setBody fills in the body as text, or says why there is none.
func (m *Message) setBody(body []byte, enc string, truncated bool, max int64) {
	if len(body) == 0 {
		return
	}
	switch {
	case !isText(m.ContentType):
		m.Omitted = "binary"
		return
	case enc == "gzip":
		body, truncated = gunzip(body, max, truncated)
		m.Encoding = "gzip"
	case enc != "" && enc != "identity":
		m.Omitted = "encoded"
		return
	}
	if m.ContentType == "" && !utf8.Valid(body) {
		// No type and not text: say so rather than store noise.
		m.Omitted = "binary"
		return
	}
	m.Body, m.Truncated = strings.ToValidUTF8(string(body), "\uFFFD"), truncated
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
		mt == "application/json", mt == "application/x-ndjson", strings.HasSuffix(mt, "+json"),
		mt == "application/xml", strings.HasSuffix(mt, "+xml"),
		mt == "application/x-www-form-urlencoded",
		mt == "application/javascript", mt == "application/graphql":
		return true
	}
	return false
}

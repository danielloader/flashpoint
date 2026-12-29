package capture

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// toWidth is the usual width of to.
const toWidth = 8

// to is whom the request was to, and which build of it: "api b3", or "dex"
// for a container.
func to(e Exchange) string {
	if e.Build == 0 {
		return e.To
	}
	return e.To + " b" + strconv.Itoa(e.Build)
}

// Line is an exchange in one line, for a list:
//
//	#12   b3   15:04:02.113  GET    /api/hello  200  12.3ms  req 0B  resp 85B
func Line(e Exchange) string {
	status := "---"
	if e.Status > 0 {
		status = fmt.Sprint(e.Status)
	}
	s := fmt.Sprintf("#%-4d %-*s %s  %-6s %s  %s  %s  req %s  resp %s", e.ID, toWidth, to(e), e.Time.Local().Format("15:04:05.000"),
		e.Method, e.URL, status, ms(e.DurationMs), bytesize(e.Request.Size), bytesize(e.Response.Size))
	if e.Response.Omitted == "upgrade" {
		s += "  (" + e.Response.Omitted + ")"
	}
	if e.Error != "" {
		s += "  error: " + e.Error
	}
	return printable(s, false)
}

// Detail is the whole exchange, laid out as the HTTP messages were, with
// anything a terminal would act on escaped.
func Detail(e Exchange) string { return printable(detail(e), true) }

// detail lays the exchange out; Detail escapes it, on every path.
func detail(e Exchange) string {
	var b strings.Builder
	fmt.Fprintf(&b, "#%d · %s · %s · %s\n", e.ID, to(e), e.Time.Local().Format(time.RFC3339Nano), ms(e.DurationMs))
	if e.Error != "" {
		fmt.Fprintf(&b, "error: %s\n", e.Error)
	}
	fmt.Fprintf(&b, "\n%s %s\n", e.Method, e.URL)
	if e.Host != "" {
		fmt.Fprintf(&b, "Host: %s\n", e.Host)
	}
	message(&b, e.Request)
	if e.Status == 0 {
		b.WriteString("\nno response\n")
		return b.String()
	}
	fmt.Fprintf(&b, "\nHTTP %d %s\n", e.Status, http.StatusText(e.Status))
	message(&b, e.Response)
	return b.String()
}

// printable escapes what a terminal would act on rather than show: C0 and
// C1 controls (so ANSI and OSC sequences), DEL and invalid UTF-8, written
// as \x1b and the like. A captured body is the server's (or a client's)
// bytes, not ours, and goes to someone's terminal. Newlines and tabs stay
// in a multi-line view.
func printable(s string, multiline bool) string {
	var b strings.Builder
	for i, r := range s {
		switch {
		case r == utf8.RuneError && !strings.HasPrefix(s[i:], "\uFFFD"):
			fmt.Fprintf(&b, "\\x%02x", s[i])
		case multiline && (r == '\n' || r == '\t'):
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			fmt.Fprintf(&b, "\\x%02x", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func message(b *strings.Builder, m Message) {
	for _, k := range slices.Sorted(maps.Keys(m.Headers)) {
		for _, v := range m.Headers[k] {
			fmt.Fprintf(b, "%s: %s\n", k, v)
		}
	}
	switch {
	case m.Omitted != "":
		fmt.Fprintf(b, "\n[%s body, %s, not recorded]\n", m.Omitted, bytesize(m.Size))
		return
	case m.Body == "":
		return
	}
	b.WriteString("\n")
	body := pretty(m)
	b.WriteString(body)
	if !strings.HasSuffix(body, "\n") {
		b.WriteString("\n")
	}
	var notes []string
	if m.Encoding != "" {
		notes = append(notes, "decoded from "+m.Encoding)
	}
	if m.Truncated {
		notes = append(notes, fmt.Sprintf("truncated; %s on the wire", bytesize(m.Size)))
	}
	if len(notes) > 0 {
		fmt.Fprintf(b, "[%s]\n", strings.Join(notes, ", "))
	}
}

// pretty indents a complete JSON body; anything else is shown as it was.
func pretty(m Message) string {
	mt, _, _ := mime.ParseMediaType(m.ContentType)
	if m.Truncated || !(mt == "application/json" || strings.HasSuffix(mt, "+json")) {
		return m.Body
	}
	var out bytes.Buffer
	if json.Indent(&out, []byte(m.Body), "", "  ") != nil {
		return m.Body
	}
	return out.String()
}

func ms(d float64) string {
	if d >= 1000 {
		return fmt.Sprintf("%.2fs", d/1000)
	}
	return fmt.Sprintf("%.1fms", d)
}

func bytesize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1fMB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1fKB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%dB", n)
}

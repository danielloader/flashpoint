package capture

import (
	"mime"
	"net/url"
	"strings"
)

// redact masks the headers and fields an exchange must not keep. It runs
// before the exchange is stored anywhere.
func redact(ex *Exchange, headers, fields map[string]bool) {
	for _, m := range []*Message{&ex.Request, &ex.Response} {
		for name, vs := range m.Headers {
			if headers[strings.ToLower(name)] {
				for i := range vs {
					vs[i] = Redacted
				}
			}
		}
		if len(fields) == 0 || m.Body == "" {
			continue
		}
		mt, _, _ := mime.ParseMediaType(m.ContentType)
		switch {
		case mt == "application/x-www-form-urlencoded":
			m.Body = redactForm(m.Body, fields)
		case mt == "application/json" || strings.HasSuffix(mt, "+json") || mt == "":
			m.Body = redactJSON(m.Body, fields)
		}
	}
	if len(fields) > 0 {
		if path, q, ok := strings.Cut(ex.URL, "?"); ok {
			ex.URL = path + "?" + redactForm(q, fields)
		}
	}
}

func lowerSet(lists ...[]string) map[string]bool {
	m := map[string]bool{}
	for _, l := range lists {
		for _, s := range l {
			m[strings.ToLower(s)] = true
		}
	}
	return m
}

// redactForm masks the values of a query string or form body, keeping
// everything else byte for byte.
func redactForm(s string, fields map[string]bool) string {
	parts := strings.Split(s, "&")
	for i, kv := range parts {
		k, _, ok := strings.Cut(kv, "=")
		name, err := url.QueryUnescape(k)
		if err != nil {
			name = k
		}
		if ok && fields[strings.ToLower(name)] {
			parts[i] = k + "=" + url.QueryEscape(Redacted)
		}
	}
	return strings.Join(parts, "&")
}

// redactJSON masks the value of every object member whose name is in
// fields, at any depth, keeping the rest of the text as it was. It scans
// rather than parses, so it also works on a body cut short at the cap: a
// value that runs off the end is masked to the end.
func redactJSON(s string, fields map[string]bool) string {
	var b strings.Builder
	i := 0
	for i < len(s) {
		if s[i] != '"' {
			b.WriteByte(s[i])
			i++
			continue
		}
		end := stringEnd(s, i)
		key := s[i:end]
		b.WriteString(key)
		i = end
		j := skipSpace(s, i)
		if j >= len(s) || s[j] != ':' || !fields[strings.ToLower(unquote(key))] {
			continue
		}
		// A member we mask: keep the colon and spacing, replace the value.
		k := skipSpace(s, j+1)
		b.WriteString(s[i:k])
		b.WriteString(`"` + Redacted + `"`)
		i = valueEnd(s, k)
	}
	return b.String()
}

// stringEnd is the index just past the JSON string starting at s[i].
func stringEnd(s string, i int) int {
	for j := i + 1; j < len(s); j++ {
		switch s[j] {
		case '\\':
			j++
		case '"':
			return j + 1
		}
	}
	return len(s)
}

// valueEnd is the index just past the JSON value starting at s[i].
func valueEnd(s string, i int) int {
	if i >= len(s) {
		return i
	}
	switch s[i] {
	case '"':
		return stringEnd(s, i)
	case '{', '[':
		depth := 0
		for j := i; j < len(s); j++ {
			switch s[j] {
			case '"':
				j = stringEnd(s, j) - 1
			case '{', '[':
				depth++
			case '}', ']':
				if depth--; depth == 0 {
					return j + 1
				}
			}
		}
		return len(s)
	}
	j := i
	for j < len(s) && !strings.ContainsRune(",}] \t\r\n", rune(s[j])) {
		j++
	}
	return j
}

func skipSpace(s string, i int) int {
	for i < len(s) && strings.ContainsRune(" \t\r\n", rune(s[i])) {
		i++
	}
	return i
}

// unquote is a key's text; escapes are rare in keys and left as they are.
func unquote(q string) string {
	q = strings.TrimPrefix(q, `"`)
	return strings.TrimSuffix(q, `"`)
}

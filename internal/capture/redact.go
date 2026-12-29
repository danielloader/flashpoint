package capture

import (
	"mime"
	"net/url"
	"regexp"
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
		// A redirect during sign-in carries its secrets in the URL.
		for _, name := range []string{"Location", "Referer"} {
			for i, v := range m.Headers[name] {
				m.Headers[name][i] = redactURL(v, fields)
			}
		}
		if m.Body == "" {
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
	ex.URL = redactURL(ex.URL, fields)
	if ex.Status >= 300 && ex.Status < 400 && strings.HasPrefix(ex.Response.ContentType, "text/html") {
		ex.Response.Body, ex.Response.Omitted = "", "redirect"
	}
}

func redactURL(u string, fields map[string]bool) string {
	// The implicit flow puts tokens in the fragment, which may hold a path
	// and a query of its own.
	u, frag, hasFrag := strings.Cut(u, "#")
	path, q, hasQuery := strings.Cut(u, "?")
	signIn := callbackPath.MatchString(path)
	if hasQuery {
		u = path + "?" + redactPairs(q, fields, signIn)
	}
	if hasFrag {
		if before, q, ok := strings.Cut(frag, "?"); ok {
			frag = before + "?" + redactPairs(q, fields, true)
		} else {
			frag = redactPairs(frag, fields, true)
		}
		u += "#" + frag
	}
	return u
}

// callbackPath is where a provider sends the browser back to; whatever code
// comes there is a sign-in's.
var callbackPath = regexp.MustCompile(`(?i)(callback|oauth|oidc|/auth|/login|/sso)`)

// isSignIn reports whether the form's names are those of an OAuth request
// (client_id, response_type), callback (code, state) or token request
// (grant_type).
func isSignIn(parts []string) bool {
	has := map[string]bool{}
	for _, kv := range parts {
		k, _, _ := strings.Cut(kv, "=")
		has[strings.ToLower(k)] = true
	}
	return has["code"] && (has["state"] || has["iss"] || has["session_state"] || has["scope"]) || has["client_id"] && has["response_type"] || has["grant_type"]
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
func redactForm(s string, fields map[string]bool) string { return redactPairs(s, fields, false) }

// redactPairs is redactForm for pairs that may be known to be a sign-in's.
func redactPairs(s string, fields map[string]bool, signIn bool) string {
	parts := strings.Split(s, "&")
	signIn = signIn || isSignIn(parts)
	for i, kv := range parts {
		k, _, ok := strings.Cut(kv, "=")
		name, err := url.QueryUnescape(k)
		if err != nil {
			name = k
		}
		if n := strings.ToLower(name); ok && (fields[n] || signIn && signInFields[n]) {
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

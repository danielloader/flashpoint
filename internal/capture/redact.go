package capture

import (
	"mime"
	"net/url"
	"regexp"
	"strings"

	"github.com/danielloader/flashpoint/internal/secret"
)

// redact masks the headers and fields an exchange must not keep. It runs
// before the exchange is stored anywhere.
func redact(ex *Exchange) {
	for _, m := range []*Message{&ex.Request, &ex.Response} {
		for name, vs := range m.Headers {
			if secret.Name(name) {
				for i := range vs {
					vs[i] = Redacted
				}
			}
		}
		// A redirect during sign-in carries its secrets in the URL.
		for _, name := range []string{"Location", "Referer"} {
			for i, v := range m.Headers[name] {
				m.Headers[name][i] = redactURL(v)
			}
		}
		if m.Body == "" {
			continue
		}
		mt, _, _ := mime.ParseMediaType(m.ContentType)
		switch {
		case mt == "application/x-www-form-urlencoded":
			m.Body = redactForm(m.Body)
		default:
			// Any other text may hold JSON: a line of it each, an event
			// stream's, a script's. This scans, so it need not be all JSON.
			path, _, _ := strings.Cut(ex.URL, "?")
			m.Body = redactJSON(m.Body, m == &ex.Request && callbackPath.MatchString(path))
		}
	}
	ex.URL = redactURL(ex.URL)
	if ex.Status >= 300 && ex.Status < 400 && strings.HasPrefix(ex.Response.ContentType, "text/html") {
		ex.Response.Body, ex.Response.Omitted = "", "redirect"
	}
}

func redactURL(u string) string {
	// The implicit flow puts tokens in the fragment, which may hold a path
	// and a query of its own.
	u, frag, hasFrag := strings.Cut(u, "#")
	path, q, hasQuery := strings.Cut(u, "?")
	signIn := callbackPath.MatchString(path)
	if hasQuery {
		u = path + "?" + redactPairs(q, signIn)
	}
	if hasFrag {
		if before, q, ok := strings.Cut(frag, "?"); ok {
			frag = before + "?" + redactPairs(q, true)
		} else {
			frag = redactPairs(frag, true)
		}
		u += "#" + frag
	}
	return u
}

// callbackPath is where a provider sends the browser back to; whatever code
// comes there is a sign-in's.
var callbackPath = regexp.MustCompile(`(?i)(callback|oauth|oidc|/auth|/login|/sso)`)

// isSignIn reports whether the pairs' names are those of an OAuth request.
func isSignIn(parts []string) bool {
	has := map[string]bool{}
	for _, kv := range parts {
		k, _, _ := strings.Cut(kv, "=")
		has[strings.ToLower(k)] = true
	}
	return signInNames(has)
}

// signInNames reports whether names are those of an OAuth request
// (client_id, response_type), callback (code, state) or token request
// (grant_type).
func signInNames(has map[string]bool) bool {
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
func redactForm(s string) string { return redactPairs(s, false) }

// redactPairs is redactForm for pairs that may be known to be a sign-in's.
func redactPairs(s string, signIn bool) string {
	parts := strings.Split(s, "&")
	signIn = signIn || isSignIn(parts)
	for i, kv := range parts {
		k, _, ok := strings.Cut(kv, "=")
		name, err := url.QueryUnescape(k)
		if err != nil {
			name = k
		}
		if n := strings.ToLower(name); ok && (secret.Name(n) || signIn && signInFields[n]) {
			parts[i] = k + "=" + url.QueryEscape(Redacted)
		}
	}
	return strings.Join(parts, "&")
}

// redactJSON masks the value of every object member whose name is a
// secret's, at any depth, keeping the rest of the text as it was. It scans
// rather than parses, so it also works on a body cut short at the cap: a
// value that runs off the end is masked to the end.
//
// signIn says the text is known to be a sign-in's, whose code and state are
// secrets too; its members' names may say so as well.
func redactJSON(s string, signIn bool) string {
	signIn = signIn || signInNames(jsonNames(s))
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
		if name := unquote(key); j >= len(s) || s[j] != ':' || !secret.Name(name) && !(signIn && signInFields[strings.ToLower(name)]) {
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

// jsonNames are the names of the members in s, in lower case.
func jsonNames(s string) map[string]bool {
	names := map[string]bool{}
	for i := 0; i < len(s); {
		if s[i] != '"' {
			i++
			continue
		}
		end := stringEnd(s, i)
		if j := skipSpace(s, end); j < len(s) && s[j] == ':' {
			names[strings.ToLower(unquote(s[i:end]))] = true
		}
		i = end
	}
	return names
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

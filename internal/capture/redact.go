package capture

import (
	"mime"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// redact masks the headers and fields an exchange must not keep. It runs
// before the exchange is stored anywhere.
func redact(ex *Exchange) {
	for _, m := range []*Message{&ex.Request, &ex.Response} {
		for name, vs := range m.Headers {
			if secretName(name) {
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
		case mt == "application/json" || strings.HasSuffix(mt, "+json") || mt == "":
			m.Body = redactJSON(m.Body)
		}
	}
	ex.URL = redactURL(ex.URL)
	if ex.Status >= 300 && ex.Status < 400 && strings.HasPrefix(ex.Response.ContentType, "text/html") {
		ex.Response.Body, ex.Response.Omitted = "", "redirect"
	}
}

// secretEnds are how the names of secrets end, once in lower case without
// punctuation. There is no list for a project to extend, so this errs on
// the side of masking: X-Api-Key, sessionToken, new_password, and a
// presigned URL's X-Amz-Signature, but not token_type or max_tokens.
var secretEnds = []string{"authorization", "cookie", "token", "secret", "pwd", "apikey", "privatekey",
	"secretkey", "secretaccesskey", "signingkey", "encryptionkey", "accesskey", "authkey", "signature", "credential", "credentials", "codeverifier", "sessionid", "otp", "jwt"}

// secretNames are whole names, too short or too particular to be endings.
var secretNames = []string{"sig", "assertion", "clientassertion", "samlresponse", "samlrequest"}

// secretName reports whether a header, field or parameter holds a secret,
// by its name.
func secretName(name string) bool {
	n := strings.Map(func(r rune) rune {
		if r == '-' || r == '_' || r == '.' || r == '[' || r == ']' || r == ' ' {
			return -1
		}
		return unicode.ToLower(r)
	}, name)
	n = strings.TrimRight(n, "0123456789") // password1
	for _, word := range []string{"password", "passwd", "passphrase"} {
		if strings.Contains(n, word) { // password_confirmation, passwordHash
			return true
		}
	}
	return slices.Contains(secretNames, n) || slices.ContainsFunc(secretEnds, func(end string) bool { return strings.HasSuffix(n, end) })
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
		if n := strings.ToLower(name); ok && (secretName(n) || signIn && signInFields[n]) {
			parts[i] = k + "=" + url.QueryEscape(Redacted)
		}
	}
	return strings.Join(parts, "&")
}

// redactJSON masks the value of every object member whose name is a
// secret's, at any depth, keeping the rest of the text as it was. It scans
// rather than parses, so it also works on a body cut short at the cap: a
// value that runs off the end is masked to the end.
func redactJSON(s string) string {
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
		if j >= len(s) || s[j] != ':' || !secretName(unquote(key)) {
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

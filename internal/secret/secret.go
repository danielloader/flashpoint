// Package secret tells secrets by their names.
package secret

import (
	"slices"
	"strings"
	"unicode"
)

// ends are how the names of secrets end, once in lower case without
// punctuation. There is no list for a project to extend, so this errs on
// the side of masking: X-Api-Key, sessionToken, new_password, and a
// presigned URL's X-Amz-Signature, but not token_type or max_tokens.
var ends = []string{"authorization", "cookie", "token", "secret", "pwd", "apikey", "privatekey",
	"secretkey", "secretaccesskey", "signingkey", "encryptionkey", "accesskey", "authkey", "signature", "credential", "credentials", "codeverifier", "sessionid", "otp", "jwt"}

// names are whole names, too short or too particular to be endings.
var names = []string{"sig", "assertion", "clientassertion", "samlresponse", "samlrequest"}

// Name reports whether a header, field or parameter holds a secret,
// by its name.
func Name(name string) bool {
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
	return slices.Contains(names, n) || slices.ContainsFunc(ends, func(end string) bool { return strings.HasSuffix(n, end) })
}

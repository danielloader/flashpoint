package config

import "strings"

// A stack's environment is its env files and config, not the shell that
// started it: the same worktree gets the same values from any terminal,
// and no secret in an agent's shell leaks into its stack. Only what tools
// need in order to run passes from the shell.
var (
	passNames = map[string]bool{
		"PATH": true, "HOME": true, "USER": true, "LOGNAME": true, "SHELL": true,
		"TMPDIR": true, "TMP": true, "TEMP": true, "LANG": true, "TERM": true,
		"COLORTERM": true, "TZ": true, "SSH_AUTH_SOCK": true,
		"DOCKER_HOST": true, "DOCKER_CONTEXT": true, "DOCKER_CONFIG": true,
		"DOCKER_CERT_PATH": true, "DOCKER_TLS_VERIFY": true,
	}
	// Prefixes: locale, XDG directories, Go's and Node's settings (nvm and
	// asdf put a worktree's own versions on PATH and in these).
	passPrefixes = []string{"LC_", "XDG_", "GO", "CGO_", "NODE_", "NVM_", "npm_config_", "ASDF_", "MISE_"}
)

// Passes reports whether the shell variable name reaches a stack.
func Passes(name string) bool {
	if passNames[name] {
		return true
	}
	for _, p := range passPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// Passthrough keeps the entries of env (KEY=value) that reach a stack.
func Passthrough(env []string) []string {
	var out []string
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if Passes(k) {
			out = append(out, kv)
		}
	}
	return out
}

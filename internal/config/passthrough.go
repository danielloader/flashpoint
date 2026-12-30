package config

import (
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/danielloader/flashpoint/internal/secret"
)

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
	passPrefixes = []string{"LC_", "XDG_", "CGO_", "NODE_", "NVM_", "npm_config_", "ASDF_", "MISE_"}
	// Go's settings have no prefix of their own: GOOGLE_API_KEY is not one.
	goNames = regexp.MustCompile(`^GO(PATH|ROOT|BIN|ENV|FLAGS|WORK|OS|ARCH|(AMD|ARM|MIPS|PPC|RISCV)[0-9A-Z]*|386|WASM|PROXY|PRIVATE|NOPROXY|NOSUMDB|SUMDB|INSECURE|VCS|AUTH|MODCACHE|CACHE|CACHEPROG|TMPDIR|TOOLCHAIN|TOOLDIR|TELEMETRY|EXPERIMENT|DEBUG|FIPS140|MAXPROCS|MEMLIMIT|GC|TRACEBACK|RACE|COVERDIR|111MODULE)$`)
	// session variables say which terminal or login this is, not what the
	// stack should be.
	session = regexp.MustCompile(`^(TERM|COLORTERM|SHELL|TMPDIR|TMP|TEMP|SSH_AUTH_SOCK|XDG_(SESSION|SEAT|VTNR|RUNTIME|CURRENT_DESKTOP|MENU).*)$`)
)

// Passes reports whether the shell variable name reaches a stack.
func Passes(name string) bool {
	if passNames[name] {
		return true
	}
	// NODE_AUTH_TOKEN, npm_config__auth: a secret stays in its shell.
	if secret.Name(name) || strings.HasSuffix(strings.ToLower(name), "_auth") {
		return false
	}
	if goNames.MatchString(name) {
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

// EnvDiff names the variables that would make another stack of one in
// environment b than of one in a: whatever their order, and whichever
// terminal each is from.
func EnvDiff(a, b []string) []string {
	set := func(env []string) map[string]string {
		m := map[string]string{}
		for _, kv := range env {
			if k, v, _ := strings.Cut(kv, "="); !session.MatchString(k) {
				m[k] = v
			}
		}
		return m
	}
	ma, mb := set(a), set(b)
	var out []string
	for k, v := range mb {
		if old, ok := ma[k]; !ok || old != v {
			out = append(out, k)
		}
		delete(ma, k)
	}
	out = append(out, slices.Collect(maps.Keys(ma))...)
	slices.Sort(out)
	return out
}

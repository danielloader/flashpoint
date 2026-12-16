// Package config reads flashpoint.toml. flashpoint detects nothing: the file
// says how to build and run the API, how to start the web dev server, which
// files to watch and which ports to expect.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// Name turns a directory's name into a worktree name: lower-case letters,
// digits and dashes, usable in a hostname or a compose project name.
func Name(dir string) string {
	n := strings.Trim(nonName.ReplaceAllString(strings.ToLower(filepath.Base(dir)), "-"), "-")
	if n == "" {
		return "worktree"
	}
	return n
}

var nonName = regexp.MustCompile(`[^a-z0-9]+`)

// FileName is the config file at the project root.
const FileName = "flashpoint.toml"

// File is flashpoint.toml. [api] is required; [web] is optional.
type File struct {
	API   API   `toml:"api"`
	Web   Web   `toml:"web"`
	Watch Watch `toml:"watch"`
	Logs  Logs  `toml:"logs"`
	// Ports names more ports the stack uses, such as a database's: each a
	// number or "auto", exported as $FLASHPOINT_PORT_<NAME>.
	Ports map[string]any `toml:"ports"`
	// Compose are docker compose stacks to run beside the API.
	Compose []Compose `toml:"compose"`
	// Test is what `flashpoint test` runs.
	Test Test `toml:"test"`
	// EnvFiles are dotenv files, relative to the project root, read in
	// order with the last value winning, e.g. [".env", ".env.local",
	// ".env.worktree"]. A missing file is skipped. Every process of the
	// stack gets them: the build, the API, the web server and compose.
	EnvFiles []string `toml:"env_files"`
	// HTTP puts a capturing reverse proxy in front of the API.
	HTTP HTTP `toml:"http"`
}

// HTTP configures the proxy flashpoint can put in front of the API, which
// records requests and responses while capture is on.
type HTTP struct {
	// Proxy = true runs the proxy for the whole session: it takes the
	// public API port ($FLASHPOINT_API_PORT) and the app listens on an
	// internal one ($FLASHPOINT_API_LISTEN).
	Proxy bool `toml:"proxy"`
	// Capture is whether capture starts on; `flashpoint http on|off`
	// switches it at runtime.
	Capture bool `toml:"capture"`
	// MaxBody caps each recorded body; the rest is cut and marked. Default
	// 64KB.
	MaxBody Size `toml:"max_body"`
	// RedactHeaders are masked in addition to Authorization, Cookie,
	// Set-Cookie and Proxy-Authorization.
	RedactHeaders []string `toml:"redact_headers"`
	// RedactFields are JSON body fields, form fields and query parameters
	// whose values are masked, e.g. ["password", "token"].
	RedactFields []string `toml:"redact_fields"`
	// ListenPort is the app's internal port: a number, or "auto" (the
	// default).
	ListenPort any `toml:"listen_port"`
}

func (h HTTP) configured() bool {
	return h.Capture || h.MaxBody.Bytes > 0 || len(h.RedactHeaders) > 0 || len(h.RedactFields) > 0 || h.ListenPort != nil
}

// Test configures `flashpoint test`, which runs the tests only while it
// holds one of the daemon's test slots, so the machine runs only so many
// container-heavy suites at once.
type Test struct {
	// Command runs the tests under sh -c in the project root, while holding
	// a slot.
	Command string `toml:"command"`
	// Prepare runs first, before queueing, without a slot: compiling, say,
	// so the slot is spent on the tests alone. Optional.
	Prepare string `toml:"prepare"`
	// Env is added to the caller's environment, expanded like api.env.
	Env map[string]string `toml:"env"`
}

// Compose is one docker compose stack that belongs to this worktree alone.
// flashpoint starts it with the API (which waits until its services are
// healthy) and stops it when the stack stops; its volumes stay until
// `flashpoint down --purge`.
type Compose struct {
	// Files are compose files, relative to the project root. Required.
	Files []string `toml:"files"`
	// Services limits it to these services; default all of them.
	Services []string `toml:"services"`
	// Project is the compose project name, which keeps one worktree's
	// containers and volumes apart from another's. It expands ${VAR};
	// default $FLASHPOINT_NAME, the worktree's name.
	Project string `toml:"project"`
	// Env is passed to compose for its own ${VAR} interpolation, expanded
	// like api.env, e.g. { PG_PORT = "${FLASHPOINT_PORT_POSTGRES}" }.
	Env map[string]string `toml:"env"`
}

// Logs tees each stream into a file. Paths are relative to the project root.
type Logs struct {
	// Dir writes api.log, web.log, flashpoint.log and all.log there.
	Dir        string `toml:"dir"`
	API        string `toml:"api"`
	Web        string `toml:"web"`
	Flashpoint string `toml:"flashpoint"`
	All        string `toml:"all"`
	Timestamps *bool  `toml:"timestamps"`
	Truncate   bool   `toml:"truncate"`
	MaxSize    Size   `toml:"max_size"`
}

// Size reads "10MB"-style strings (B, KB, MB, GB; powers of 1024).
type Size struct{ Bytes int64 }

// UnmarshalText implements encoding.TextUnmarshaler.
func (s *Size) UnmarshalText(b []byte) error {
	n, err := ParseSize(string(b))
	s.Bytes = n
	return err
}

// ParseSize parses "10MB", "512KB", "1GB" or a plain byte count.
func ParseSize(v string) (int64, error) {
	t := strings.ToUpper(strings.TrimSpace(v))
	mult := int64(1)
	for _, u := range []struct {
		suffix string
		mult   int64
	}{{"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10}, {"B", 1}} {
		if strings.HasSuffix(t, u.suffix) {
			t, mult = strings.TrimSpace(strings.TrimSuffix(t, u.suffix)), u.mult
			break
		}
	}
	n, err := strconv.ParseInt(t, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("size %q: use e.g. 10MB", v)
	}
	return n * mult, nil
}

// API configures the backend server.
type API struct {
	// Build is a shell command that builds the server, e.g.
	// "go build -o $OUT ./cmd/server". It runs under sh -c in the project
	// root with $OUT set to a path flashpoint chooses. Empty: no build step,
	// so a change only restarts Run.
	Build string `toml:"build"`
	// Run is the shell command that starts the server, e.g. "$OUT -v". It
	// runs under sh -c with $OUT set to the last good build. Required.
	Run string `toml:"run"`
	// Watch are the globs, relative to the project root, whose changes
	// rebuild and restart the server, e.g. ["**/*.go", "go.mod"]. Required
	// while file watching is on.
	Watch []string `toml:"watch"`
	// Port is the port your server listens on: a number, or "auto" for a
	// free port that flashpoint picks and exports as $FLASHPOINT_API_PORT
	// for the config to pass on. flashpoint never sets the app's port
	// itself. Required.
	Port any               `toml:"port"`
	Env  map[string]string `toml:"env"`
	// ReadyTimeout is how long a new server may take to accept on Port
	// before flashpoint says it is not listening there.
	ReadyTimeout Duration `toml:"ready_timeout"`
	StopSignal   string   `toml:"stop_signal"`
	StopTimeout  Duration `toml:"stop_timeout"`
}

// Web configures the front end's dev server. Without a [web] table there is
// none.
type Web struct {
	Enabled *bool `toml:"enabled"`
	// Dir is where Command runs, relative to the project root; default ".".
	Dir string `toml:"dir"`
	// Command starts the dev server, e.g. "pnpm run dev". It runs under
	// sh -c. Required.
	Command string `toml:"command"`
	// Port is the port your dev server listens on: a number, or "auto"
	// ($FLASHPOINT_WEB_PORT). Required.
	Port any               `toml:"port"`
	Env  map[string]string `toml:"env"`
}

// Watch tunes file watching; api.watch says what to watch.
type Watch struct {
	// Enabled = false turns file watching off: rebuilds happen only on
	// SIGUSR1 or `flashpoint reload`.
	Enabled *bool `toml:"enabled"`
	// Exclude are globs never to rebuild for, even when api.watch matches.
	Exclude  []string `toml:"exclude"`
	Debounce Duration `toml:"debounce"`
}

// Duration reads "150ms"-style strings.
type Duration struct{ time.Duration }

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

// Parse decodes a flashpoint.toml, rejecting unknown keys so a typo is not
// silently ignored.
func Parse(b []byte) (File, error) {
	var f File
	dec := toml.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		var sm *toml.StrictMissingError
		if errors.As(err, &sm) {
			for _, e := range sm.Errors {
				if hint, ok := removed[strings.Join(e.Key(), ".")]; ok {
					return f, fmt.Errorf("%s is no longer supported: %s", strings.Join(e.Key(), "."), hint)
				}
			}
			return f, fmt.Errorf("unknown key: %s", sm.String())
		}
		var de *toml.DecodeError
		if errors.As(err, &de) {
			row, col := de.Position()
			return f, fmt.Errorf("line %d, column %d: %s", row, col, de.Error())
		}
		return f, err
	}
	return f, nil
}

// removed are keys from before the config became explicit, with what to
// write instead.
var removed = map[string]string{
	"api.main":        `build it with api.build, e.g. api.build = "go build -o $OUT ./cmd/server", and set api.run = "$OUT"`,
	"api.build_flags": `put the flags in api.build, e.g. "go build -tags=dev -o $OUT ./cmd/server"`,
	"api.args":        `put the arguments in api.run, e.g. "$OUT -v"`,
	"watch.include":   `list every pattern that should rebuild the API in api.watch`,
	"api.env_file":    `use env_files at the top level, which every process of the stack gets: env_files = [".env", ".env.local", ".env.worktree"]`,
}

// ErrNoConfig means no flashpoint.toml was found.
var ErrNoConfig = errors.New("no " + FileName)

// FindRoot returns the nearest directory at or above dir that holds
// flashpoint.toml. flashpoint runs the commands in that file as you, so the
// search stops at a git root (a directory with .git, which a worktree also
// has), and a config that someone else could have put there is refused:
// one owned by another user, or one in a directory anyone may write to.
func FindRoot(dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for d := dir; ; d = filepath.Dir(d) {
		name := filepath.Join(d, FileName)
		// Lstat: a symlink is judged by who made the link, not its target.
		if st, err := os.Lstat(name); err == nil {
			if err := trusted(name, st, d == dir); err != nil {
				return "", err
			}
			return d, nil
		}
		_, git := os.Stat(filepath.Join(d, ".git"))
		if git == nil || filepath.Dir(d) == d {
			return "", fmt.Errorf("%w in %s or any parent directory up to %s\n  write one; the README's Configuration section has a complete example", ErrNoConfig, dir, d)
		}
	}
}

// trusted refuses a config that someone other than you could have written.
// here is true for a config in the directory flashpoint started in.
func trusted(name string, st fs.FileInfo, here bool) error {
	if !canCheckOwner {
		if !here {
			return fmt.Errorf("found %s above the current directory; on this platform flashpoint only uses a %s in the directory it starts in", name, FileName)
		}
		return nil
	}
	if !ownedByMe(st) {
		return fmt.Errorf("%s belongs to another user; flashpoint runs the commands in it, so it only reads a config you own", name)
	}
	if dir, err := os.Stat(filepath.Dir(name)); err == nil && dir.Mode().Perm()&0o002 != 0 && dir.Mode()&fs.ModeSticky == 0 {
		return fmt.Errorf("%s is in a directory anyone can write to, so anyone could have replaced it; move the project", name)
	}
	return nil
}

// Load reads root/flashpoint.toml. The ownership check and the read use one
// open file, so the file cannot be swapped between them, and a symlink's
// target must be yours too.
func Load(root string) (File, error) {
	name := filepath.Join(root, FileName)
	fh, err := os.Open(name)
	if err != nil {
		return File{}, err
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return File{}, err
	}
	if canCheckOwner && !ownedByMe(st) {
		return File{}, fmt.Errorf("%s belongs to another user; flashpoint runs the commands in it, so it only reads a config you own", name)
	}
	b, err := io.ReadAll(fh)
	if err != nil {
		return File{}, err
	}
	f, err := Parse(b)
	if err != nil {
		return f, fmt.Errorf("%s: %w", FileName, err)
	}
	return f, nil
}

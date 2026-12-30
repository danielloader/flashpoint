// Package config reads flashpoint.toml. flashpoint detects nothing: the file
// names the project's components and says how to build and run each one and
// which files to watch.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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

// File is flashpoint.toml: a few reserved keys, and a table for each
// component under its own name.
type File struct {
	// Compose is the project's docker compose files, relative to the root.
	Compose []string
	// EnvFiles are dotenv files, relative to the root, read in order with
	// the last value winning; a missing one is skipped. They win over Env
	// and every component's own env, so a developer can override either.
	EnvFiles []string
	// Env is given to every component and to compose.
	Env map[string]string
	// Test is what `flashpoint test` runs.
	Test Test
	// Queues is how many commands of a keyword `flashpoint queue` runs at
	// once, across every worktree on the machine.
	Queues map[string]int
	// Components are in the order the file has them.
	Components []Component
}

// Component is one part of the project: something to build, to run, or
// both.
type Component struct {
	Name string `toml:"-"`
	// Dir is where Build and Run run, relative to the root; default ".".
	Dir string `toml:"dir"`
	// Build is a shell command. A failed one leaves what runs alone.
	Build string `toml:"build"`
	// Run is the shell command that starts it, listening on $PORT.
	Run string `toml:"run"`
	// Watch are the globs, relative to the root, whose changes build and
	// restart it, e.g. ["**/*.go", "go.mod"]. Without any, only a reload
	// does: right for a dev server that reloads itself.
	Watch []string `toml:"watch"`
	// Exclude are globs that never count, besides DefaultExclude.
	Exclude []string `toml:"exclude"`
	// Env is given to this component alone, and wins over the shared one.
	Env map[string]string `toml:"env"`
	// Address = false says it listens on nothing, such as a queue worker,
	// so it has no hostname and is ready as soon as it runs.
	Address *bool `toml:"address"`
	// ReadyTimeout is how long a start may take to accept on $PORT before
	// flashpoint says it is not listening; default 60s.
	ReadyTimeout Duration `toml:"ready_timeout"`
	StopSignal   string   `toml:"stop_signal"`
	StopTimeout  Duration `toml:"stop_timeout"`
}

// Test is what `flashpoint test` runs, while it holds one of the daemon's
// test slots, so the machine runs only so many container-heavy suites.
type Test struct {
	// Build runs first, before queueing, without a slot: compiling, say.
	Build string `toml:"build"`
	Run   string `toml:"run"`
	// Env is added to the caller's environment.
	Env map[string]string `toml:"env"`
}

// DefaultExclude are the globs no component is rebuilt for.
var DefaultExclude = []string{"**/*_test.go", "**/testdata/**"}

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

// componentName is a component's name: a hostname label.
var componentName = regexp.MustCompile(`^[a-z]([a-z0-9-]*[a-z0-9])?$`)

// notComponents are names a component cannot have, and why. Some were
// tables before the config was a list of components.
var notComponents = map[string]string{
	"ports":      "list no ports: each component is given one in $PORT, and is reached by its name",
	"http":       "remove it: flashpoint http on needs no configuration",
	"watch":      "give each component its own watch and exclude",
	"logs":       "remove it: flashpoint logs <component> has them",
	"flashpoint": "it is the name of flashpoint's own log",
	"all":        "it is the name of the log of everything",
}

// oldKeys are a component's keys from before, with what to write instead.
var oldKeys = map[string]string{
	"port":        `flashpoint gives it a port in $PORT, and reaches it by its name`,
	"command":     `it is called run now`,
	"main":        `build it with build, e.g. build = "go build -o bin/server ./cmd/server", and set run = "bin/server"`,
	"build_flags": `put the flags in build`,
	"args":        `put the arguments in run`,
	"env_file":    `use env_files at the top of the file, which every component gets`,
	"enabled":     `remove the component instead`,
}

// QueueKey is a queue's keyword.
var QueueKey = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)

// limits reads [queues].
func limits(v any) (map[string]int, error) {
	t, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("it is a table of keywords and how many of each may run at once, such as e2e = 1")
	}
	out := map[string]int{}
	for k, v := range t {
		n, ok := v.(int64)
		if !ok || n < 1 || n > 1000 {
			return nil, fmt.Errorf("%s is how many may run at once, from 1", k)
		}
		if !QueueKey.MatchString(k) {
			return nil, fmt.Errorf("%q: a queue's keyword is lower-case letters, digits and dashes", k)
		}
		out[k] = int(n)
	}
	return out, nil
}

// Parse decodes a flashpoint.toml, rejecting unknown keys so a typo is not
// silently ignored.
func Parse(b []byte) (File, error) {
	var f File
	var raw map[string]any
	if err := toml.Unmarshal(b, &raw); err != nil {
		var de *toml.DecodeError
		if errors.As(err, &de) {
			row, col := de.Position()
			return f, fmt.Errorf("line %d, column %d: %s", row, col, de.Error())
		}
		return f, err
	}
	for _, key := range slices.SortedFunc(maps.Keys(raw), inFileOrder(b)) {
		v := raw[key]
		var err error
		switch key {
		case "compose":
			if _, old := v.([]map[string]any); old {
				err = errors.New(`list the files: compose = "docker-compose.yaml"`)
			} else if f.Compose, err = stringList(v); err != nil {
				err = fmt.Errorf("%w; [[compose]] is now compose = \"docker-compose.yaml\"", err)
			}
		case "env_files":
			f.EnvFiles, err = stringList(v)
		case "env":
			var t struct {
				Env map[string]string `toml:"env"`
			}
			err = strict(map[string]any{"env": v}, &t)
			f.Env = t.Env
		case "test":
			err = strict(v, &f.Test)
		case "queues":
			f.Queues, err = limits(v)
		default:
			if why, ok := notComponents[key]; ok {
				return f, fmt.Errorf("[%s] cannot be a component: %s", key, why)
			}
			if !componentName.MatchString(key) {
				return f, fmt.Errorf("%q: a component's name is its hostname, so it is lower-case letters, digits and dashes, starting with a letter", key)
			}
			if _, table := v.(map[string]any); !table {
				return f, fmt.Errorf("unknown key %s; a component is a table, [%s], with build, run and watch", key, key)
			}
			c := Component{Name: key}
			err = strict(v, &c)
			f.Components = append(f.Components, c)
		}
		if err != nil {
			return f, fmt.Errorf("%s: %w", key, err)
		}
	}
	return f, nil
}

// inFileOrder sorts top-level keys by where the file first has them.
func inFileOrder(b []byte) func(x, y string) int {
	at := map[string]int{}
	for i, line := range strings.Split(string(b), "\n") {
		key, _, _ := strings.Cut(strings.TrimLeft(strings.TrimSpace(line), "[ \""), "]")
		words := strings.FieldsFunc(key, func(r rune) bool { return strings.ContainsRune(".= \"", r) })
		if len(words) == 0 {
			continue
		}
		key = words[0]
		if _, seen := at[key]; !seen {
			at[key] = i
		}
	}
	return func(x, y string) int {
		if at[x] != at[y] {
			return at[x] - at[y]
		}
		return strings.Compare(x, y)
	}
}

// strict decodes one table into v and refuses keys v does not have.
func strict(table, v any) error {
	b, err := toml.Marshal(table)
	if err != nil {
		return err
	}
	dec := toml.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	err = dec.Decode(v)
	var sm *toml.StrictMissingError
	if errors.As(err, &sm) {
		key := strings.Join(sm.Errors[0].Key(), ".")
		if hint, ok := oldKeys[key]; ok {
			return fmt.Errorf("%s is no longer supported: %s", key, hint)
		}
		return fmt.Errorf("unknown key %s", key)
	}
	var de *toml.DecodeError
	if errors.As(err, &de) {
		return fmt.Errorf("%s: %s", strings.Join(de.Key(), "."), strings.TrimPrefix(de.Error(), "toml: "))
	}
	return err
}

// stringList reads a string, or a list of them.
func stringList(v any) ([]string, error) {
	switch v := v.(type) {
	case string:
		return []string{v}, nil
	case []any:
		var out []string
		for _, e := range v {
			s, ok := e.(string)
			if !ok {
				return nil, errors.New("want a string, or a list of strings")
			}
			out = append(out, s)
		}
		return out, nil
	}
	return nil, errors.New("want a string, or a list of strings")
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
	// One worktree has one root, whichever link led to it.
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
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

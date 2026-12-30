// Package watch reports saves to the files that match the config's globs.
package watch

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

// Options configure a Watcher.
type Options struct {
	Root    string
	Include []string // globs relative to Root whose changes count
	Exclude []string // globs never to count, even when Include matches
	// Skip reports a directory, relative to Root, that nobody wants watched.
	Skip     func(dir string) bool
	Debounce time.Duration
	OnError  func(error)
}

// Watcher sends a batch of changed files on Changes after each quiet spell.
type Watcher struct {
	Changes <-chan []string

	opts   Options
	fs     *fsnotify.Watcher
	events chan string

	mu   sync.Mutex
	dirs map[string]bool
}

// New starts watching every directory an Include pattern can match in. It
// returns the number of directories watched.
func New(opts Options) (*Watcher, int, error) {
	fw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, 0, err
	}
	if opts.OnError == nil {
		opts.OnError = func(error) {}
	}
	w := &Watcher{opts: opts, fs: fw, events: make(chan string, 256), dirs: map[string]bool{}}
	n := w.Rescan()
	w.Changes = Debounce(w.events, opts.Debounce)
	go w.run()
	return w, n, nil
}

// Rescan walks the patterns again, so a directory created or recreated
// since (a branch switch does both) is watched. It returns the number of
// directories watched.
func (w *Watcher) Rescan() int {
	for _, pattern := range w.opts.Include {
		b := base(pattern)
		w.addTree(filepath.Join(w.opts.Root, filepath.FromSlash(b)), pattern)
		// And what it is in, or nothing would tell of it coming back after a
		// branch without it.
		for b != "" {
			if b = path.Dir(b); b == "." {
				b = ""
			}
			w.add(filepath.Join(w.opts.Root, filepath.FromSlash(b)))
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.dirs)
}

// addTree watches start and, as far as pattern can reach, the directories
// below it.
func (w *Watcher) addTree(start, pattern string) {
	recursive := strings.Contains(pattern, "**")
	depth := strings.Count(pattern, "/")
	filepath.WalkDir(start, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if p != start && skipDir(d.Name()) {
			return filepath.SkipDir
		}
		if p != w.opts.Root && w.skips(rel(w.opts.Root, p)) {
			return filepath.SkipDir
		}
		w.add(p)
		if !recursive && p != start && strings.Count(rel(w.opts.Root, p), "/")+1 >= depth {
			// One level of wildcard directories is enough for a/*/b-style
			// patterns; deeper needs "**".
			return filepath.SkipDir
		}
		return nil
	})
}

func (w *Watcher) add(dir string) {
	// Re-adding is a no-op for a directory already watched, and covers one
	// that was removed and recreated.
	if err := w.fs.Add(dir); err != nil {
		if !os.IsNotExist(err) {
			w.opts.OnError(err)
		}
		return
	}
	w.mu.Lock()
	w.dirs[dir] = true
	w.mu.Unlock()
}

// created watches a new directory if a pattern can match under it.
func (w *Watcher) created(dir string) {
	if skipDir(filepath.Base(dir)) {
		return
	}
	r := rel(w.opts.Root, dir)
	if w.skips(r) {
		return
	}
	for _, pattern := range w.opts.Include {
		b := base(pattern)
		switch {
		case b == "" || r == b || strings.HasPrefix(r, b+"/"):
			w.addTree(dir, pattern)
		case strings.HasPrefix(b, r+"/"): // on the way to it
			w.add(dir)
			w.addTree(filepath.Join(w.opts.Root, filepath.FromSlash(b)), pattern)
		}
	}
}

// inside reports the files of a new directory: one moved into place, or
// filled before it was watched.
func (w *Watcher) inside(dir string) {
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
		case d.IsDir() && (skipDir(d.Name()) || w.skips(rel(w.opts.Root, p))):
			return filepath.SkipDir
		case !d.IsDir() && Relevant(w.opts, p):
			w.events <- rel(w.opts.Root, p)
		}
		return nil
	})
}

// skipDir reports a name that no pattern looks into, unless it says so.
func skipDir(name string) bool {
	return name == "node_modules" || name == "vendor" || strings.HasPrefix(name, ".")
}

func rel(root, p string) string {
	r, err := filepath.Rel(root, p)
	if err != nil {
		return p
	}
	return filepath.ToSlash(r)
}

// skips reports whether nothing in dir, relative to the root, can matter.
func (w *Watcher) skips(dir string) bool {
	return Excludes(w.opts.Exclude, dir) || w.opts.Skip != nil && w.opts.Skip(dir)
}

// Excludes reports whether a "dir/**" pattern covers all of dir.
func Excludes(patterns []string, dir string) bool {
	for _, p := range patterns {
		if d, ok := strings.CutSuffix(p, "/**"); ok && (Match(d, dir) || Match(p, dir)) {
			return true
		}
	}
	return false
}

// Relevant reports whether a change to name matches the options' globs.
func Relevant(opts Options, name string) bool {
	r := rel(opts.Root, name)
	for _, p := range opts.Exclude {
		if Match(p, r) {
			return false
		}
	}
	for _, p := range opts.Include {
		if Match(p, r) {
			return true
		}
	}
	return false
}

func (w *Watcher) run() {
	defer close(w.events)
	for {
		select {
		case ev, ok := <-w.fs.Events:
			if !ok {
				return
			}
			if ev.Op.Has(fsnotify.Create) {
				if st, err := os.Stat(ev.Name); err == nil && st.IsDir() {
					w.created(ev.Name)
					// What was in it already says nothing more.
					w.inside(ev.Name)
					continue
				}
			}
			if ev.Op == fsnotify.Chmod || !Relevant(w.opts, ev.Name) {
				continue
			}
			w.events <- rel(w.opts.Root, ev.Name)
		case err, ok := <-w.fs.Errors:
			if !ok {
				return
			}
			w.opts.OnError(err)
		}
	}
}

// Close stops watching.
func (w *Watcher) Close() error { return w.fs.Close() }

// Package gitlock locks a git worktree, as `git worktree lock` does, so
// `git worktree remove` refuses to delete it while flashpoint runs its
// stack. Git keeps a lock as a file, "locked", holding the reason, in the
// worktree's directory under the repository's .git/worktrees; this package
// writes and removes that file itself, without running git.
package gitlock

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Marker starts the reason of every lock flashpoint makes, which is how it
// knows a lock is its own to remove.
const Marker = "flashpoint:"

// ErrNotLinked means root is not a linked worktree (the main checkout, or
// not git at all); there is nothing to lock.
var ErrNotLinked = errors.New("not a linked git worktree")

// adminDir is the worktree's directory under .git/worktrees, from the
// "gitdir: <path>" in root/.git.
func adminDir(root string) (string, error) {
	b, err := os.ReadFile(filepath.Join(root, ".git"))
	if err != nil {
		// A .git directory is the main checkout; none is not git.
		return "", ErrNotLinked
	}
	dir, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir:")
	if !ok {
		return "", ErrNotLinked
	}
	dir = strings.TrimSpace(dir)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(root, dir)
	}
	// Only git's own worktree directory: it has a "gitdir" file pointing
	// back. Anything else is left alone.
	if _, err := os.Stat(filepath.Join(dir, "gitdir")); err != nil {
		return "", ErrNotLinked
	}
	return dir, nil
}

// Lock locks the worktree at root with reason, which must start with
// Marker, and returns git's directory for the worktree, for UnlockDir. It
// reports false when someone else already locked it, and leaves that lock
// as it is.
func Lock(root, reason string) (dir string, ok bool, err error) {
	if dir, err = adminDir(root); err != nil {
		return "", false, err
	}
	path := filepath.Join(dir, "locked")
	if b, err := os.ReadFile(path); err == nil && !strings.HasPrefix(string(b), Marker) {
		return dir, false, nil
	}
	return dir, true, os.WriteFile(path, []byte(reason), 0o644)
}

// Unlock removes flashpoint's lock from the worktree at root; another
// lock stays.
func Unlock(root string) error {
	dir, err := adminDir(root)
	if err != nil {
		return err
	}
	return UnlockDir(dir)
}

// UnlockDir removes flashpoint's lock from git's directory for a worktree,
// as Lock returned it. It works when the worktree's folder is gone (rm -rf),
// so git worktree prune can then tidy it.
func UnlockDir(dir string) error {
	path := filepath.Join(dir, "locked")
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !strings.HasPrefix(string(b), Marker) {
		return nil
	}
	return os.Remove(path)
}

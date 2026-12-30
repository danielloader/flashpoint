// Package gitstate says what work in a worktree is not yet committed, or
// not yet pushed.
package gitstate

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// State is a worktree's work in progress.
type State struct {
	Branch string `json:"branch,omitempty"` // empty when detached
	// Changed is how many files differ from the last commit, staged or
	// not, untracked ones included.
	Changed int `json:"changed"`
	// Unpushed is how many commits no remote has, whether or not the
	// branch follows one there.
	Unpushed int `json:"unpushed"`
	// Counted is false when Unpushed is not known: there is no remote, or
	// git could not say in time.
	Counted bool `json:"counted"`
	// Head is the last commit.
	Head string `json:"head,omitempty"`
}

// Read asks git about the worktree at dir. ok is false when it cannot say:
// there is no git, or dir is not a checkout.
func Read(ctx context.Context, dir string) (s State, ok bool) {
	out, err := git(ctx, dir, "status", "--porcelain=v2", "--branch")
	if err != nil {
		return s, false
	}
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		switch {
		case strings.HasPrefix(l, "# branch.head "):
			if s.Branch = strings.TrimPrefix(l, "# branch.head "); s.Branch == "(detached)" {
				s.Branch = ""
			}
		case strings.HasPrefix(l, "# branch.oid "):
			if s.Head = strings.TrimPrefix(l, "# branch.oid "); s.Head == "(initial)" {
				s.Head = ""
			}
		case l != "" && !strings.HasPrefix(l, "#"):
			s.Changed++
		}
	}
	if s.Head == "" {
		return s, true
	}
	if refs, err := git(ctx, dir, "for-each-ref", "--count=1", "refs/remotes"); err != nil || refs == "" {
		return s, true // nowhere to push to, or not known
	}
	if n, err := git(ctx, dir, "rev-list", "--count", "HEAD", "--not", "--remotes"); err == nil {
		s.Unpushed, err = strconv.Atoi(strings.TrimSpace(n))
		s.Counted = err == nil
	}
	return s, true
}

// Within reports whether commit has everything the worktree's last commit
// has. known is false when git cannot say, as this checkout lacks commit.
func Within(ctx context.Context, dir, commit string) (within, known bool) {
	_, err := git(ctx, dir, "merge-base", "--is-ancestor", "HEAD", commit)
	var ee *exec.ExitError
	return err == nil, err == nil || errors.As(err, &ee) && ee.ExitCode() == 1
}

// Head is the worktree's last commit.
func Head(ctx context.Context, dir string) string {
	out, _ := git(ctx, dir, "rev-parse", "HEAD")
	return strings.TrimSpace(out)
}

// git runs a command that only reads. It takes no lock, so it never makes
// an agent's own git command fail.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-C", dir}, args...)...)
	// A daemon started from a git hook would otherwise look at that hook's
	// repository.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "GIT_") })
	out, err := cmd.Output()
	return string(out), err
}

// Cache answers for many worktrees, asking git again only once an answer is
// a little old. The zero value is ready.
type Cache struct {
	mu   sync.Mutex
	seen map[string]entry
}

type entry struct {
	at time.Time
	s  *State
}

const (
	fresh   = 2 * time.Second
	timeout = 3 * time.Second
)

// Read returns the state of each directory, or nil for one git cannot
// speak for.
func (c *Cache) Read(dirs []string) []*State {
	out := make([]*State, len(dirs))
	var wg sync.WaitGroup
	limit := make(chan struct{}, 4)
	for i, dir := range dirs {
		c.mu.Lock()
		e, ok := c.seen[dir]
		c.mu.Unlock()
		if ok && time.Since(e.at) < fresh {
			out[i] = e.s
			continue
		}
		wg.Go(func() {
			limit <- struct{}{}
			defer func() { <-limit }()
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			if s, ok := Read(ctx, dir); ok {
				out[i] = &s
			}
		})
	}
	wg.Wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	// Only what was asked for, so a worktree that went is forgotten.
	next := make(map[string]entry, len(dirs))
	for i, dir := range dirs {
		next[dir] = entry{time.Now(), out[i]}
		if e, ok := c.seen[dir]; ok && time.Since(e.at) < fresh {
			next[dir] = e
		}
	}
	c.seen = next
	return out
}

// Package pull finds the GitHub pull request of a worktree's branch, with
// the gh command if it is installed and signed in. Without it, or away from
// GitHub, there is simply none.
package pull

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/danielloader/flashpoint/internal/gitstate"
)

// Request is a pull request.
type Request struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	URL    string `json:"url"`
	// State is "draft", "open", "merged" or "closed".
	State string `json:"state"`
	// Checks is "passing", "failing" or "pending", or empty without any.
	Checks string `json:"checks,omitempty"`
}

// finished reports whether it takes no more work.
func (r *Request) finished() bool { return r != nil && (r.State == "merged" || r.State == "closed") }

// Merged reports whether the work is in.
func (r *Request) Merged() bool { return r != nil && r.State == "merged" }

// view is what gh prints.
type view struct {
	Number      int
	Title       string
	URL         string
	State       string
	IsDraft     bool
	HeadRefOid  string
	StatusCheck []check `json:"statusCheckRollup"`
}

// check is a check run, which has a status and a conclusion, or a commit
// status, which has a state.
type check struct {
	Status, Conclusion, State string
	// Name and Workflow, or Context, say which check; StartedAt which run.
	Name, WorkflowName, Context string
	StartedAt                   time.Time
}

// latest drops the runs of a check that a newer one replaced.
func latest(all []check) []check {
	at := map[string]int{}
	var out []check
	for _, c := range all {
		key := c.WorkflowName + "/" + c.Name + "/" + c.Context
		if i, ok := at[key]; !ok {
			at[key] = len(out)
			out = append(out, c)
		} else if !c.StartedAt.Before(out[i].StartedAt) {
			out[i] = c
		}
	}
	return out
}

const fields = "number,title,url,state,isDraft,headRefOid,statusCheckRollup"

// find asks GitHub for the branch's pull request; nil when it has none. An
// error means it could not say.
func find(ctx context.Context, dir string) (*Request, error) {
	out, err := gh(ctx, dir, "pr", "view", "--json", fields)
	if err != nil {
		if strings.Contains(err.Error(), "no pull requests found") {
			return nil, nil
		}
		return nil, err
	}
	var v view
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, err
	}
	r := v.request()
	// gh goes by the branch's name. One that is finished is this work's
	// only if it has every commit here, or the name has been used again.
	if r.finished() {
		in, known := gitstate.Within(ctx, dir, v.HeadRefOid)
		if !known {
			// Its last commit was made on GitHub and never fetched.
			if in, err = lists(ctx, dir, gitstate.Head(ctx, dir)); err != nil {
				return nil, err
			}
		}
		if !in {
			return nil, nil
		}
	}
	return r, nil
}

// lists reports whether the branch's pull request has commit among its own.
func lists(ctx context.Context, dir, commit string) (bool, error) {
	out, err := gh(ctx, dir, "pr", "view", "--json", "commits", "--jq", ".commits[].oid")
	return commit != "" && slices.Contains(strings.Fields(string(out)), commit), err
}

// gh runs GitHub's command in the worktree, asking nothing of anyone.
func gh(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Dir = dir
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "GIT_") }),
		"GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("gh: %w: %s", err, stderr.String())
	}
	return out, nil
}

func (v view) request() *Request {
	r := &Request{Number: v.Number, Title: v.Title, URL: v.URL, State: strings.ToLower(v.State)}
	if r.State == "open" {
		r.Checks = checks(v.StatusCheck)
		if v.IsDraft {
			r.State = "draft"
		}
	}
	// It becomes a link on a page.
	if !strings.HasPrefix(r.URL, "https://") {
		r.URL = ""
	}
	return r
}

func checks(all []check) string {
	out := ""
	for _, c := range latest(all) {
		switch result := c.Conclusion + c.State; {
		case slices.Contains([]string{"FAILURE", "ERROR", "TIMED_OUT", "CANCELLED", "ACTION_REQUIRED", "STARTUP_FAILURE"}, result):
			return "failing"
		case c.State == "" && c.Status != "COMPLETED", result == "PENDING", result == "EXPECTED":
			out = "pending"
		case out == "":
			out = "passing"
		}
	}
	return out
}

// Cache remembers each worktree's pull request and never makes a caller
// wait: it answers with what it knows and asks GitHub behind it. Nothing is
// asked while nobody looks. The zero value is ready.
type Cache struct {
	mu   sync.Mutex
	seen map[string]*entry
	find func(context.Context, string) (*Request, error) // tests replace it
}

type entry struct {
	r      *Request
	at     gitstate.State // what r is about
	next   time.Time      // when to ask again
	asking bool
}

const (
	every = time.Minute
	// failed is how long to leave it when gh is missing, signed out or
	// away from GitHub.
	failed  = 5 * time.Minute
	timeout = 20 * time.Second
)

// Read returns the pull request of the worktree at dir, whose git state is
// g, or nil.
func (c *Cache) Read(dir string, g *gitstate.State) *Request {
	if g == nil || g.Branch == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.seen[dir]
	if e == nil || e.at.Branch != g.Branch {
		e = &entry{}
		if c.seen == nil {
			c.seen = map[string]*entry{}
		}
		c.seen[dir] = e
	}
	// One that is finished was found to have the commit that was last then.
	// It says nothing of a newer one, which must not pass for merged while
	// GitHub is asked, or cannot be.
	if e.r.finished() && e.at.Head != g.Head {
		e.r = nil
	}
	// A commit or a push may have changed it.
	moved := e.at.Head != g.Head || e.at.Unpushed != g.Unpushed
	if !e.asking && (moved || time.Now().After(e.next)) {
		e.asking, e.at = true, *g
		ask := c.find
		if ask == nil {
			ask = find
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			r, err := ask(ctx, dir)
			c.mu.Lock()
			defer c.mu.Unlock()
			e.asking, e.next = false, time.Now().Add(every)
			if err != nil {
				e.next = time.Now().Add(failed)
				return // what was known still stands
			}
			e.r = r
		}()
	}
	return e.r
}

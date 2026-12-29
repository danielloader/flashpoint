package gitstate

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestRead(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	repo, wt := filepath.Join(dir, "repo"), filepath.Join(dir, "wt")
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-c", "user.email=t@t", "-c", "user.name=t"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	want := func(what string, w State) {
		t.Helper()
		// As in a daemon that a git hook started.
		t.Setenv("GIT_DIR", "/nowhere")
		s, ok := Read(t.Context(), wt)
		os.Unsetenv("GIT_DIR")
		if s.Head == "" {
			t.Errorf("%s: no head", what)
		}
		s.Head = ""
		if !ok || s != w {
			t.Errorf("%s: %+v %v, want %+v", what, s, ok, w)
		}
	}
	if _, ok := Read(t.Context(), dir); ok {
		t.Error("a plain directory has a state")
	}
	run("init", "-q", "-b", "main", repo)
	run("-C", repo, "commit", "-q", "--allow-empty", "-m", "one")
	run("-C", repo, "worktree", "add", "-q", "-b", "feat", wt)
	want("no remote", State{Branch: "feat"})

	remote := filepath.Join(dir, "remote")
	run("init", "-q", "--bare", remote)
	run("-C", repo, "remote", "add", "origin", remote)
	run("-C", repo, "push", "-q", "origin", "main")
	// The branch follows nothing, but the remote has its commit.
	want("pushed as main", State{Branch: "feat", Counted: true})

	os.WriteFile(filepath.Join(wt, "a"), []byte("a"), 0o644)
	os.WriteFile(filepath.Join(wt, "b"), []byte("b"), 0o644)
	run("-C", wt, "add", "a")
	want("one staged, one untracked", State{Branch: "feat", Changed: 2, Counted: true})
	run("-C", wt, "add", "b")
	run("-C", wt, "commit", "-q", "-m", "two")
	want("committed", State{Branch: "feat", Unpushed: 1, Counted: true})
	run("-C", wt, "push", "-q", "origin", "feat")
	want("pushed", State{Branch: "feat", Counted: true})
	run("-C", wt, "checkout", "-q", "--detach")
	want("detached", State{Counted: true})
	for commit, want := range map[string][2]bool{"feat": {true, true}, "main": {false, true}, "1234567812345678123456781234567812345678": {false, false}} {
		if within, known := Within(t.Context(), wt, commit); within != want[0] || known != want[1] {
			t.Errorf("Within %s: %v %v, want %v", commit, within, known, want)
		}
	}
}

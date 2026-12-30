package gitlock

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// worktree makes a repository with a linked worktree and returns both.
func worktree(t *testing.T) (repo, wt string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	repo, wt = filepath.Join(dir, "repo"), filepath.Join(dir, "wt")
	for _, args := range [][]string{
		{"init", "-q", repo},
		{"-C", repo, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init"},
		{"-C", repo, "worktree", "add", "-q", wt},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return repo, wt
}

func remove(repo, wt string) (string, error) {
	out, err := exec.Command("git", "-C", repo, "worktree", "remove", wt).CombinedOutput()
	return string(out), err
}

func TestLockBlocksWorktreeRemove(t *testing.T) {
	repo, wt := worktree(t)
	reason := Marker + " demo's stack is up; run flashpoint down first"
	if _, ok, err := Lock(wt, reason); !ok || err != nil {
		t.Fatalf("lock: %v %v", ok, err)
	}
	out, err := remove(repo, wt)
	if err == nil || !strings.Contains(out, "run flashpoint down first") {
		t.Fatalf("removed a locked worktree: %v %s", err, out)
	}
	if err := Unlock(wt); err != nil {
		t.Fatal(err)
	}
	if out, err := remove(repo, wt); err != nil {
		t.Fatalf("remove after unlock: %v %s", err, out)
	}
}

func TestSomeoneElsesLockStays(t *testing.T) {
	repo, wt := worktree(t)
	if out, err := exec.Command("git", "-C", repo, "worktree", "lock", "--reason", "mine", wt).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if _, ok, err := Lock(wt, Marker+" x"); ok || err != nil {
		t.Fatalf("took over a foreign lock: %v %v", ok, err)
	}
	if err := Unlock(wt); err != nil {
		t.Fatal(err)
	}
	if out, _ := remove(repo, wt); !strings.Contains(out, "lock reason: mine") {
		t.Fatalf("the foreign lock went: %s", out)
	}
}

func TestOnlyLinkedWorktrees(t *testing.T) {
	repo, _ := worktree(t)
	if _, _, err := Lock(repo, Marker+" x"); err != ErrNotLinked {
		t.Fatalf("main checkout: %v", err)
	}
	fake := t.TempDir()
	os.WriteFile(filepath.Join(fake, ".git"), []byte("gitdir: /elsewhere\n"), 0o644)
	if _, _, err := Lock(fake, Marker+" x"); err != ErrNotLinked {
		t.Fatalf("a .git pointing nowhere: %v", err)
	}
}

// rm -rf leaves git's record of the worktree locked; UnlockDir clears it,
// so git worktree prune can tidy it.
func TestUnlockAfterTheFolderIsGone(t *testing.T) {
	repo, wt := worktree(t)
	dir, ok, err := Lock(wt, Marker+" x")
	if !ok || err != nil {
		t.Fatal(ok, err)
	}
	os.RemoveAll(wt)
	if err := UnlockDir(dir); err != nil {
		t.Fatal(err)
	}
	exec.Command("git", "-C", repo, "worktree", "prune").Run()
	if out, _ := exec.Command("git", "-C", repo, "worktree", "list").Output(); strings.Contains(string(out), wt) {
		t.Fatalf("prune kept it:\n%s", out)
	}
}

//go:build unix

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/danielloader/flashpoint/internal/daemon"
)

// Several agents may start the first daemon at once: one must win, and the
// others leave it alone.
func TestOnlyOneDaemonStarts(t *testing.T) {
	// Without the lock, about one round in twelve left two on a machine with
	// two processors.
	for range 30 {
		state, _ := filepath.EvalSymlinks(t.TempDir())
		var mu sync.Mutex
		left := 0
		var cmds []*exec.Cmd
		var wg sync.WaitGroup
		for range 8 {
			cmd := exec.Command(flashpointBin, "daemon")
			cmd.Env = append(os.Environ(), "FLASHPOINT_STATE_DIR="+state)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			cmds = append(cmds, cmd)
			wg.Go(func() {
				cmd.Wait()
				mu.Lock()
				left++
				mu.Unlock()
			})
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			mu.Lock()
			n := left
			mu.Unlock()
			if n == 7 {
				break
			}
			if n > 7 || time.Now().After(deadline) {
				for _, c := range cmds {
					c.Process.Kill()
				}
				t.Fatalf("%d of 8 daemons left, want 7", n)
			}
			time.Sleep(20 * time.Millisecond)
		}
		if code, out := fp(t, state, state, "ls"); code != 0 || !strings.Contains(out, "no worktrees") {
			t.Errorf("the daemon left does not answer: %d %s", code, out)
		}
		for _, c := range cmds {
			c.Process.Signal(syscall.SIGTERM)
		}
		wg.Wait()
	}
}

// An up while the last daemon still stops its stacks waits for it.
func TestUpWaitsForTheLastDaemonToStop(t *testing.T) {
	state, _ := filepath.EvalSymlinks(t.TempDir())
	src, _ := filepath.EvalSymlinks(t.TempDir())
	root := project(t, src, "next")
	t.Cleanup(func() { fp(t, state, src, "daemon", "stop") })
	unlock, err := daemon.LockState(state, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(7*time.Second, unlock)
	if code, out := fp(t, state, root, "up"); code != 0 {
		t.Fatalf("up: %d %s", code, out)
	}
}

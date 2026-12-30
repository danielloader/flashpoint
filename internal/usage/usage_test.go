//go:build darwin || linux

package usage

import (
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"syscall"
	"testing"
	"time"
)

func TestUnder(t *testing.T) {
	all := []process{
		{1, 0, 1}, {10, 1, 10}, // the shim
		{11, 10, 11}, {12, 11, 11}, {13, 12, 13}, // npm, node, and a child with a group of its own
		{14, 1, 11}, // its parent has gone, its group has not
		{20, 1, 20}, {21, 20, 20},
	}
	got := under(10, all)
	slices.Sort(got)
	if !slices.Equal(got, []int{11, 12, 13, 14}) {
		t.Errorf("under: %v", got)
	}
	if got := under(99, all); got != nil {
		t.Errorf("under nobody: %v", got)
	}
}

func TestPercent(t *testing.T) {
	t0 := time.Now()
	was := reading{at: t0, cpu: map[string]time.Duration{"a": time.Second, "gone": time.Minute}}
	now := reading{at: t0.Add(2 * time.Second), cpu: map[string]time.Duration{"a": 2 * time.Second, "new": 2 * time.Second}}
	if got := percent(was, now); got < 149 || got > 151 {
		t.Errorf("percent %v, want 150", got)
	}
}

func TestStatsLeaveOutTheFileCache(t *testing.T) {
	for in, want := range map[string]uint64{
		`{"memory_stats":{"usage":100,"stats":{"inactive_file":30}}}`:                         70,
		`{"memory_stats":{"usage":100,"stats":{"inactive_file":1,"total_inactive_file":40}}}`: 60,
		`{"memory_stats":{"usage":100}}`:                                                      100,
	} {
		var s stats
		if err := json.Unmarshal([]byte(in), &s); err != nil || s.mem() != want {
			t.Errorf("%s: %d %v", in, s.mem(), err)
		}
	}
}

// A shell's busy child counts as the component's, and the sampling stops
// when nobody looks.
func TestSamplesABusyChild(t *testing.T) {
	if testing.Short() {
		t.Skip("takes a few seconds")
	}
	cmd := exec.Command("sh", "-c", "sh -c 'while :; do :; done'; true")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // as a component has
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, pid := range under(cmd.Process.Pid, processes()) {
			if p, err := os.FindProcess(pid); err == nil {
				p.Kill()
			}
		}
		cmd.Process.Kill()
		cmd.Wait()
	}()
	s := New(func() []Target {
		return []Target{{Worktree: "w", Name: "api", Pid: cmd.Process.Pid}, {Worktree: "w", Name: "gone", Pid: 1 << 30}}
	})
	s.Watch()
	var got []Sample
	for deadline := time.Now().Add(10 * time.Second); len(got) == 0 && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		got = s.Series("w", "api")
	}
	if len(got) == 0 || got[0].CPU < 20 || got[0].CPU > 150 || got[0].Mem < 100<<10 || got[0].Mem > 100<<20 {
		t.Fatalf("a busy shell: %+v", got)
	}
	if got := s.Series("w", "gone"); got != nil {
		t.Errorf("a process that is not there: %+v", got)
	}
	s.mu.Lock()
	s.watched = time.Now().Add(-unwatched)
	s.mu.Unlock()
	for deadline := time.Now().Add(2 * Every); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		s.mu.Lock()
		running := s.running
		s.mu.Unlock()
		if !running {
			return
		}
	}
	t.Error("still sampling with nobody looking")
}

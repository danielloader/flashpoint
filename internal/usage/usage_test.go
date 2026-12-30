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
	if got := under(5, []process{{5, 1, 5, 0}, {6, 5, 5, 0}, {7, 1, 5, 0}}); !slices.Equal(got, []int{6}) {
		t.Errorf("a stranger in its own group counts: %v", got)
	}
	all := []process{
		{1, 0, 1, 0}, {10, 1, 10, 0}, // the shim
		{11, 10, 11, 0}, {12, 11, 11, 0}, {13, 12, 13, 0}, // npm, node, and a child with a group of its own
		{14, 1, 11, 0}, // its parent has gone, its group has not
		{20, 1, 20, 0}, {21, 20, 20, 0},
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

func TestRate(t *testing.T) {
	t0 := time.Now()
	was := reading{at: t0, cpu: map[string]time.Duration{"a": time.Second, "gone": time.Minute}, disk: map[string]uint64{"a": 1000, "reset": 500}}
	now := reading{at: t0.Add(2 * time.Second), mem: 7, cpu: map[string]time.Duration{"a": 2 * time.Second, "new": 2 * time.Second},
		disk: map[string]uint64{"a": 5000, "reset": 1}}
	if got := rate(was, now); got.CPU < 149 || got.CPU > 151 || got.Disk != 2000 || got.Mem != 7 {
		t.Errorf("rate %+v, want 150%%, 2000 bytes a second", got)
	}
}

// A container that could not be read, or is only new to us, does not count as
// having used all of its own since the last look.
func TestRateOfWhatWasMissed(t *testing.T) {
	t0 := time.Now()
	was := reading{at: t0, cpu: map[string]time.Duration{"": time.Second}}
	now := reading{at: t0.Add(2 * time.Second), cpu: map[string]time.Duration{"": 2 * time.Second, "old": time.Hour, "new": time.Second},
		disk: map[string]uint64{"old": 1 << 40, "new": 2000}, born: map[string]time.Time{"old": t0.Add(-time.Minute), "new": t0.Add(time.Second)}}
	if got := rate(was, now); got.CPU < 99 || got.CPU > 101 || got.Disk != 1000 {
		t.Errorf("rate %+v, want 100%% and 1000 bytes a second", got)
	}
}

func TestSampleSkipsWhatIsUnsure(t *testing.T) {
	pids := []int{os.Getpid()}
	s := New(func() []Target { return []Target{{Worktree: "w", Name: "api", Pids: pids, Spent: time.Second}} })
	s.sample()
	pids = []int{1 << 30} // it has ended, and is not in Spent yet
	time.Sleep(20 * time.Millisecond)
	s.sample()
	if got := s.Series("w", "api"); len(got) != 0 {
		t.Errorf("a sample without the process: %+v", got)
	}
	pids = []int{os.Getpid()}
	time.Sleep(20 * time.Millisecond)
	s.sample()
	if got := s.Series("w", "api"); len(got) != 1 || got[0].CPU > 2000 {
		t.Errorf("after it: %+v", got)
	}
}

// What a process wrote counts once, also when it ends between two looks.
func TestDiskIsAddedUp(t *testing.T) {
	var r processReader
	k := key{"w", "api"}
	r.add(k, map[int]uint64{1: 100})
	r.add(k, map[int]uint64{1: 150, 2: 40})
	if got := r.add(k, map[int]uint64{2: 60, 3: 5}); got != 215 {
		t.Errorf("%d bytes, want 215", got)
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
		return []Target{{Worktree: "w", Name: "api", Pids: []int{cmd.Process.Pid}}, {Worktree: "w", Name: "gone", Pids: []int{1 << 30}}}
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

// Many short processes, none there when anyone looks, still count: their
// CPU time stays with the shell that waited for them, and their writes are
// seen while they last.
func TestSamplesABuild(t *testing.T) {
	if testing.Short() {
		t.Skip("takes a few seconds")
	}
	dir := t.TempDir()
	cmd := exec.Command("sh", "-c", `
		(while :; do sh -c 'n=0; while [ $n -lt 40000 ]; do n=$((n+1)); done'; done) &
		while :; do dd if=/dev/zero of=$0/f bs=1048576 count=128 conv=fsync 2>/dev/null; done`, dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); cmd.Wait() }()
	s := New(func() []Target {
		return []Target{{Worktree: "w", Name: "api", Pids: []int{cmd.Process.Pid}, Busy: true}}
	})
	s.Watch()
	var got []Sample
	for deadline := time.Now().Add(12 * time.Second); len(got) < 2 && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		got = s.Series("w", "api")
	}
	if len(got) < 2 || got[0].CPU+got[1].CPU < 15 || got[0].Disk+got[1].Disk < 1e6 {
		t.Fatalf("a busy build: %+v", got)
	}
}

// The containers that a run's tests start are its own: testcontainers names
// a session after the process that is the parent of theirs.
func TestSessions(t *testing.T) {
	// As testcontainers-go v0.45.0 has it for go test with pid 4242.
	if got, want := (process{pid: 4242, started: 1767096000123}).session(), "a0408b486ce19ff2b64ba6908a4b2a4cf305bbd3d35cfb2e7fd809dc26e0674c"; got != want {
		t.Errorf("session %s, want %s", got, want)
	}
	cmd := exec.Command("sleep", "30")
	before := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	all := processes()
	i := slices.IndexFunc(all, func(p process) bool { return p.pid == cmd.Process.Pid })
	if i < 0 {
		t.Fatal("not among the processes")
	}
	p := all[i]
	if at := time.UnixMilli(p.started); at.Before(before.Add(-2*time.Second)) || at.After(time.Now().Add(2*time.Second)) {
		t.Errorf("started %v, not %v", at, before)
	}

	var r processReader
	run := Target{Worktree: "w", Name: "[1]", Pids: []int{os.Getpid()}, Tests: true}
	r.read([]Target{run}, newReadings())
	if !slices.Equal(r.sessions[p.session()], []key{{"w", "[1]"}}) {
		t.Errorf("its session is not the run's: %v", r.sessions)
	}
	// The test binary may be the command itself, whose parent is the shim.
	self := all[slices.IndexFunc(all, func(p process) bool { return p.pid == os.Getpid() })]
	outer := Target{Worktree: "w", Name: "[2]", Pids: []int{os.Getpid()}, Tests: true}
	r.read([]Target{run, outer}, newReadings())
	if got := r.sessions[self.session()]; !slices.Contains(got, key{"w", "[1]"}) || !slices.Contains(got, key{"w", "[2]"}) {
		t.Errorf("the session of the command itself, and of a run around it: %v", got)
	}
	r.read([]Target{{Worktree: "w", Name: "api", Pids: []int{os.Getpid()}}}, newReadings())
	if len(r.sessions) != 0 {
		t.Errorf("sessions of a run that is over: %v", r.sessions)
	}
}

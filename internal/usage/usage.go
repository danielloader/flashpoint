// Package usage samples the CPU, memory and disk that worktrees' components and
// containers use, while someone is looking.
package usage

import (
	"context"
	"sync"
	"time"
)

const (
	// Every is the time between samples, and Window how long they are kept.
	Every  = 3 * time.Second
	Window = 5 * time.Minute
	// unwatched is how long after the last look the sampling stops.
	unwatched = 10 * time.Second
	// scan is the time between looks at the disk use of processes that come
	// and go, as a build's do: macOS forgets it with them.
	scan = 100 * time.Millisecond
)

// Target is something to measure: a component, by the process it runs
// under, or a compose service.
type Target struct {
	Worktree, Name string
	Pids           []int  // whose descendants are the component
	Project        string // the compose project of the service Name
	// Spent and SpentDisk are what those that have ended used.
	Spent     time.Duration
	SpentDisk uint64
	// Busy is whether many processes come and go.
	Busy bool
}

// Sample is one measurement.
type Sample struct {
	At   time.Time
	CPU  float64 // percent of one core, since the sample before
	Mem  uint64  // bytes
	Disk float64 // bytes a second read and written, since the sample before
}

// reading is what a target had used by some time.
type reading struct {
	at  time.Time
	cpu map[string]time.Duration // by container; all processes are one
	mem uint64
	// disk is bytes read and written, by the same.
	disk map[string]uint64
}

type key struct{ worktree, name string }

// Sampler measures targets while it is watched.
type Sampler struct {
	targets func() []Target
	docker  docker
	procs   processReader

	mu      sync.Mutex
	watched time.Time
	running bool
	last    map[key]reading
	series  map[key][]Sample
}

// New returns a sampler of what targets lists at each sample.
func New(targets func() []Target) *Sampler {
	return &Sampler{targets: targets, last: map[key]reading{}, series: map[key][]Sample{}}
}

// Watch keeps the sampling going a little longer, starting it if need be.
func (s *Sampler) Watch() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.watched = time.Now()
	if !s.running {
		s.running = true
		go s.run()
	}
}

func (s *Sampler) run() {
	// CPU is a difference, so the first two samples come quickly.
	for wait := time.Second; ; wait = Every {
		s.sample()
		for next := time.Now().Add(wait); time.Now().Before(next); {
			time.Sleep(min(scan, max(0, time.Until(next))))
			s.procs.scan(s.targets())
		}
		s.mu.Lock()
		if time.Since(s.watched) > unwatched {
			s.running = false
			s.last = map[key]reading{}
			s.procs = processReader{}
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
	}
}

// Series is the target's samples of the last Window, oldest first.
func (s *Sampler) Series(worktree, name string) []Sample {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Sample(nil), s.series[key{worktree, name}]...)
}

func (s *Sampler) sample() {
	targets := s.targets()
	now := map[key]reading{}
	s.procs.read(targets, now)
	ctx, cancel := context.WithTimeout(context.Background(), Every)
	defer cancel()
	s.docker.read(ctx, targets, now)

	s.mu.Lock()
	defer s.mu.Unlock()
	for k, r := range now {
		if was, ok := s.last[k]; ok && r.at.After(was.at) {
			s.series[k] = append(s.series[k], rate(was, r))
		}
	}
	s.last = now
	for k, l := range s.series {
		for len(l) > 0 && time.Since(l[0].At) > Window {
			l = l[1:]
		}
		if s.series[k] = l; len(l) == 0 {
			delete(s.series, k)
		}
	}
}

// rate is the use from one reading to the next. What is new since then has
// used all of its own in between.
func rate(was, now reading) Sample {
	var cpu time.Duration
	for id, t := range now.cpu {
		cpu += max(0, t-was.cpu[id])
	}
	var disk uint64
	for id, n := range now.disk {
		if before := was.disk[id]; n > before {
			disk += n - before
		}
	}
	secs := now.at.Sub(was.at).Seconds()
	return Sample{At: now.at, CPU: 100 * cpu.Seconds() / secs, Mem: now.mem, Disk: float64(disk) / secs}
}

// process is one process and where it belongs.
type process struct{ pid, parent, group int }

// under is the processes that descend from pid, which is not itself one of
// them, and any other in the same group as one of its children: npm's
// grandchild whose parent has gone, say.
func under(pid int, all []process) []int {
	children := map[int][]process{}
	groups := map[int]bool{}
	own := 0
	for _, p := range all {
		children[p.parent] = append(children[p.parent], p)
		if p.pid == pid {
			own = p.group
		}
	}
	for _, p := range children[pid] {
		// Not the group that pid itself is in, with whatever else is.
		if p.group != own {
			groups[p.group] = true
		}
	}
	seen := map[int]bool{pid: true}
	var out []int
	var add func(p process)
	add = func(p process) {
		if seen[p.pid] {
			return
		}
		seen[p.pid] = true
		out = append(out, p.pid)
		for _, c := range children[p.pid] {
			add(c)
		}
	}
	for _, p := range all {
		if p.parent == pid || groups[p.group] {
			add(p)
		}
	}
	return out
}

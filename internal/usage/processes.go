//go:build darwin || linux

package usage

import (
	"slices"
	"time"
)

// counters are what a process has used: by itself and, in reaped, by the
// children it has waited for, theirs included.
type counters struct {
	cpu, reaped time.Duration
	mem         uint64
	disk        uint64
}

// processReader reads the targets that are processes.
type processReader struct {
	// Where the system forgets the disk use of a process that ends
	// (forgetsDisk), seen is the last word of each, and disk the sum.
	seen map[key]map[int]uint64
	disk map[key]uint64
	// sessions is whose containers those of a testcontainers session are.
	// Those of a run inside another run's are both's.
	sessions map[string][]key
}

func (r *processReader) read(targets []Target, now readings) {
	if !slices.ContainsFunc(targets, func(t Target) bool { return len(t.Pids) > 0 }) {
		return
	}
	all := processes()
	byPid := make(map[int]process, len(all))
	for _, p := range all {
		byPid[p.pid] = p
	}
	r.forget(targets)
	for _, t := range targets {
		if t.Project != "" || len(t.Pids) == 0 && t.Spent == 0 {
			continue
		}
		cpu, disk, mem := t.Spent, t.SpentDisk, uint64(0)
		k := key{t.Worktree, t.Name}
		pids := map[int]uint64{}
		for _, shim := range t.Pids {
			// The shim itself has what those that have ended used.
			c, ok := used(shim)
			if !ok {
				// It has just ended, and is not in Spent yet.
				now.unsure[k] = true
				break
			}
			cpu += c.cpu + c.reaped
			disk += c.disk
			tree := under(shim, all)
			if t.Tests {
				// The shim too: its child may be the tests themselves.
				for _, pid := range append(tree, shim) {
					r.owns(byPid[pid].session(), k)
				}
			}
			for _, pid := range tree {
				if c, ok := used(pid); ok {
					cpu += c.cpu + c.reaped
					mem += c.mem
					disk += c.disk
					pids[pid] = c.disk
				}
			}
		}
		if now.unsure[k] {
			continue
		}
		if forgetsDisk {
			disk = r.add(k, pids)
		}
		now.of[k] = reading{at: time.Now(), cpu: map[string]time.Duration{"": cpu}, mem: mem, disk: map[string]uint64{"": disk}}
	}
}

// forget drops the sessions of runs that are over.
func (r *processReader) forget(targets []Target) {
	if r.sessions == nil {
		r.sessions = map[string][]key{}
	}
	for id, keys := range r.sessions {
		keys = slices.DeleteFunc(keys, func(k key) bool {
			return !slices.ContainsFunc(targets, func(t Target) bool { return t.Tests && k == key{t.Worktree, t.Name} })
		})
		if r.sessions[id] = keys; len(keys) == 0 {
			delete(r.sessions, id)
		}
	}
}

func (r *processReader) owns(session string, k key) {
	if !slices.Contains(r.sessions[session], k) {
		r.sessions[session] = append(r.sessions[session], k)
	}
}

// add counts what each process has read and written since the last look, and
// returns the sum of all looks.
func (r *processReader) add(k key, pids map[int]uint64) uint64 {
	if r.seen == nil {
		r.seen, r.disk = map[key]map[int]uint64{}, map[key]uint64{}
	}
	for pid, n := range pids {
		if before := r.seen[k][pid]; n > before {
			r.disk[k] += n - before
		}
	}
	r.seen[k] = pids
	return r.disk[k]
}

// scan looks at the disk use of what is busy, between two samples.
func (r *processReader) scan(targets []Target) {
	targets = slices.DeleteFunc(targets, func(t Target) bool { return !t.Busy })
	if forgetsDisk && len(targets) > 0 {
		r.read(targets, newReadings())
	}
}

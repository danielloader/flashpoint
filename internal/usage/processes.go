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
}

func (r *processReader) read(targets []Target, now map[key]reading) {
	if !slices.ContainsFunc(targets, func(t Target) bool { return len(t.Pids) > 0 }) {
		return
	}
	all := processes()
	for _, t := range targets {
		if t.Project != "" || len(t.Pids) == 0 && t.Spent == 0 {
			continue
		}
		cpu, disk, mem := t.Spent, t.SpentDisk, uint64(0)
		pids := map[int]uint64{}
		there := t.Spent > 0
		for _, shim := range t.Pids {
			// The shim itself has what those that have ended used.
			if c, ok := used(shim); ok {
				there = true
				cpu += c.cpu + c.reaped
				disk += c.disk
			}
			for _, pid := range under(shim, all) {
				if c, ok := used(pid); ok {
					cpu += c.cpu + c.reaped
					mem += c.mem
					disk += c.disk
					pids[pid] = c.disk
				}
			}
		}
		if !there {
			continue
		}
		k := key{t.Worktree, t.Name}
		if forgetsDisk {
			disk = r.add(k, pids)
		}
		now[k] = reading{at: time.Now(), cpu: map[string]time.Duration{"": cpu}, mem: mem, disk: map[string]uint64{"": disk}}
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
		r.read(targets, map[key]reading{})
	}
}

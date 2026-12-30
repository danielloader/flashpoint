//go:build darwin || linux

package usage

import (
	"slices"
	"strconv"
	"time"
)

// components reads the targets that are processes into now.
func components(targets []Target, now map[key]reading) {
	if !slices.ContainsFunc(targets, func(t Target) bool { return t.Pid > 0 }) {
		return
	}
	all := processes()
	for _, t := range targets {
		if t.Pid <= 0 {
			continue
		}
		r := reading{at: time.Now(), cpu: map[string]time.Duration{}}
		for _, pid := range under(t.Pid, all) {
			if cpu, mem, ok := used(pid); ok {
				r.cpu[strconv.Itoa(pid)] = cpu
				r.mem += mem
			}
		}
		if len(r.cpu) > 0 {
			now[key{t.Worktree, t.Name}] = r
		}
	}
}

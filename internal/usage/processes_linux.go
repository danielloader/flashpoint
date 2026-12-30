package usage

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func processes() []process {
	dirs, _ := filepath.Glob("/proc/[0-9]*")
	var out []process
	for _, d := range dirs {
		pid, _ := strconv.Atoi(filepath.Base(d))
		if f := stat(pid); f != nil {
			parent, _ := strconv.Atoi(f[1])
			group, _ := strconv.Atoi(f[2])
			out = append(out, process{pid, parent, group})
		}
	}
	return out
}

// stat is the fields of /proc/<pid>/stat after the command, which may hold
// spaces and brackets; the first is the state.
func stat(pid int) []string {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return nil
	}
	f := strings.Fields(string(b[strings.LastIndexByte(string(b), ')')+1:]))
	if len(f) < 13 {
		return nil
	}
	return f
}

// used counts the memory that is the process's own, not what it shares with
// others, such as libraries, so that several can be added up.
func used(pid int) (cpu time.Duration, mem uint64, ok bool) {
	f := stat(pid)
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/statm")
	if f == nil || err != nil {
		return 0, 0, false
	}
	const tick = 10 * time.Millisecond // USER_HZ is 100 on all that Go runs on
	user, _ := strconv.ParseInt(f[11], 10, 64)
	system, _ := strconv.ParseInt(f[12], 10, 64)
	var pages [3]uint64 // size, resident, shared
	for i, v := range strings.Fields(string(b)) {
		if i < len(pages) {
			pages[i], _ = strconv.ParseUint(v, 10, 64)
		}
	}
	if pages[1] > pages[2] {
		mem = (pages[1] - pages[2]) * uint64(os.Getpagesize())
	}
	return time.Duration(user+system) * tick, mem, true
}

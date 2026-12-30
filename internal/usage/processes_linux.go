package usage

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// booted is when the machine started, in seconds since 1970. It moves when
// the clock is set, and testcontainers goes by what it is now.
func booted() int64 {
	b, _ := os.ReadFile("/proc/stat")
	for l := range strings.Lines(string(b)) {
		if t, ok := strings.CutPrefix(l, "btime "); ok {
			n, _ := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
			return n
		}
	}
	return 0
}

func processes() []process {
	dirs, _ := filepath.Glob("/proc/[0-9]*")
	var out []process
	boot := booted()
	for _, d := range dirs {
		pid, _ := strconv.Atoi(filepath.Base(d))
		if f := stat(pid); f != nil {
			parent, _ := strconv.Atoi(f[1])
			group, _ := strconv.Atoi(f[2])
			ticks, _ := strconv.ParseInt(f[19], 10, 64) // since boot, 100 a second
			out = append(out, process{pid, parent, group, boot*1000 + ticks*10})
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
	if len(f) < 20 {
		return nil
	}
	return f
}

// forgetsDisk: a process has the disk use of the children it has waited for.
const forgetsDisk = false

// used counts the memory that is the process's own, not what it shares with
// others, such as libraries, so that several can be added up.
func used(pid int) (c counters, ok bool) {
	f := stat(pid)
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/statm")
	if f == nil || err != nil {
		return c, false
	}
	ticks := func(i int) time.Duration {
		n, _ := strconv.ParseInt(f[i], 10, 64)
		return time.Duration(n) * 10 * time.Millisecond // USER_HZ is 100 on all that Go runs on
	}
	c.cpu, c.reaped = ticks(11)+ticks(12), ticks(13)+ticks(14)
	var pages [3]uint64 // size, resident, shared
	for i, v := range strings.Fields(string(b)) {
		if i < len(pages) {
			pages[i], _ = strconv.ParseUint(v, 10, 64)
		}
	}
	if pages[1] > pages[2] {
		c.mem = (pages[1] - pages[2]) * uint64(os.Getpagesize())
	}
	io, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/io")
	for l := range strings.Lines(string(io)) {
		if k, v, _ := strings.Cut(strings.TrimSpace(l), ": "); k == "read_bytes" || k == "write_bytes" {
			n, _ := strconv.ParseUint(v, 10, 64)
			c.disk += n
		}
	}
	return c, true
}

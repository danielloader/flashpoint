package usage

import (
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func processes() []process {
	all, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil
	}
	out := make([]process, len(all))
	for i, p := range all {
		out[i] = process{int(p.Proc.P_pid), int(p.Eproc.Ppid), int(p.Eproc.Pgid), p.Proc.P_starttime.Sec*1000 + int64(p.Proc.P_starttime.Usec)/1000}
	}
	return out
}

// rusageInfo is rusage_info_v2 of <sys/resource.h>. Times are in ticks.
type rusageInfo struct {
	_                         [16]byte // the executable's UUID
	user, system              uint64
	_, _, _, _, _             uint64 // wakeups, pageins, wired and resident size
	footprint, started, ended uint64
	childUser, childSystem    uint64 // of children that have ended
	_, _, _, _                uint64 // their wakeups, pageins and time
	diskRead, diskWritten     uint64
}

// forgetsDisk: a process's disk use is not added to its parent's.
const forgetsDisk = true

// ticks is how many of the kernel's ticks a second has.
var ticks = sync.OnceValue(func() float64 {
	if n, err := unix.SysctlUint64("hw.tbfrequency"); err == nil && n > 0 {
		return float64(n)
	}
	return 1e9
})

// used is what libproc's proc_pid_rusage says, which needs cgo: the memory
// is the footprint that Activity Monitor shows.
func used(pid int) (c counters, ok bool) {
	const (
		sysProcInfo       = 336
		callPidRusage     = 9
		rusageInfoVersion = 2
	)
	var r rusageInfo
	if _, _, errno := syscall.Syscall6(sysProcInfo, callPidRusage, uintptr(pid), rusageInfoVersion, 0, uintptr(unsafe.Pointer(&r)), 0); errno != 0 {
		return c, false
	}
	span := func(t uint64) time.Duration { return time.Duration(float64(t) / ticks() * 1e9) }
	return counters{cpu: span(r.user + r.system), reaped: span(r.childUser + r.childSystem), mem: r.footprint, disk: r.diskRead + r.diskWritten}, true
}

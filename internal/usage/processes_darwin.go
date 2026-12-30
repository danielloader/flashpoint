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
		out[i] = process{int(p.Proc.P_pid), int(p.Eproc.Ppid), int(p.Eproc.Pgid)}
	}
	return out
}

// rusageInfo is rusage_info_v0 of <sys/resource.h>. Times are in ticks.
type rusageInfo struct {
	_                         [16]byte // the executable's UUID
	user, system              uint64
	_, _, _, _, _             uint64 // wakeups, pageins, wired and resident size
	footprint, started, ended uint64
}

// ticks is how many of the kernel's ticks a second has.
var ticks = sync.OnceValue(func() float64 {
	if n, err := unix.SysctlUint64("hw.tbfrequency"); err == nil && n > 0 {
		return float64(n)
	}
	return 1e9
})

// used is what libproc's proc_pid_rusage says, which needs cgo: the memory
// is the footprint that Activity Monitor shows.
func used(pid int) (cpu time.Duration, mem uint64, ok bool) {
	const (
		sysProcInfo       = 336
		callPidRusage     = 9
		rusageInfoVersion = 0
	)
	var r rusageInfo
	if _, _, errno := syscall.Syscall6(sysProcInfo, callPidRusage, uintptr(pid), rusageInfoVersion, 0, uintptr(unsafe.Pointer(&r)), 0); errno != 0 {
		return 0, 0, false
	}
	return time.Duration(float64(r.user+r.system) / ticks() * 1e9), r.footprint, true
}

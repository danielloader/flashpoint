package proc

import (
	"os"
	"syscall"
)

// diskSpent: Linux counts blocks of 512 bytes, children included.
func diskSpent(st *os.ProcessState) uint64 {
	if ru, ok := st.SysUsage().(*syscall.Rusage); ok {
		return uint64(ru.Inblock+ru.Oublock) * 512
	}
	return 0
}

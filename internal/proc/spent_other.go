//go:build !linux

package proc

import "os"

// diskSpent: elsewhere the system counts operations, not bytes.
func diskSpent(*os.ProcessState) uint64 { return 0 }

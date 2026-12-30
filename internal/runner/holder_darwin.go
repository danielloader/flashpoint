//go:build darwin

package runner

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// The records of the net.inet.tcp.pcblist_n sysctl, which netstat reads
// (xnu's bsd/netinet/in_pcblist.c). Each is a length, a kind and a body;
// a socket's inpcb record comes before its socket record.
const (
	xsoSocket    = 0x001
	xsoInpcb     = 0x010
	soAcceptConn = 0x0002 // so_options: listening
)

// holder names the process listening on port: "node (pid 4242)", or "".
// It reads the kernel's TCP socket list, as netstat does, rather than
// running lsof.
func holder(port int) string {
	b, err := unix.SysctlRaw("net.inet.tcp.pcblist_n")
	if err != nil || len(b) < 4 {
		return ""
	}
	le := binary.LittleEndian
	off := int(le.Uint32(b)) // past the leading xinpgen
	lport := -1
	for off+8 <= len(b) {
		n, kind := int(le.Uint32(b[off:])), le.Uint32(b[off+4:])
		if n < 8 || off+n > len(b) {
			break
		}
		r := b[off : off+n]
		switch kind {
		case xsoInpcb:
			if n >= 20 {
				lport = int(binary.BigEndian.Uint16(r[18:])) // inp_lport, network order
			}
		case xsoSocket:
			// so_options at 20, so_last_pid at 68 in struct xsocket_n.
			if lport == port && n >= 72 && le.Uint32(r[20:])&soAcceptConn != 0 {
				return procName(int(le.Uint32(r[68:])))
			}
		}
		off += (n + 7) &^ 7
	}
	return ""
}

// procName is the process's executable name: from kern.procargs2 (argc,
// then the executable's path), which has it in full for this user's
// processes, else p_comm, which the kernel cuts to 16 bytes.
func procName(pid int) string {
	if b, err := unix.SysctlRaw("kern.procargs2", pid); err == nil && len(b) > 4 {
		if path, _, ok := bytes.Cut(b[4:], []byte{0}); ok && len(path) > 0 {
			return fmt.Sprintf("%s (pid %d)", filepath.Base(string(path)), pid)
		}
	}
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || kp.Proc.P_pid != int32(pid) {
		return fmt.Sprintf("pid %d", pid)
	}
	name, _, _ := bytes.Cut(kp.Proc.P_comm[:], []byte{0})
	return fmt.Sprintf("%s (pid %d)", name, pid)
}

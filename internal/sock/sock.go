//go:build unix

// Package sock places flashpoint's unix sockets where only their owner can
// reach them, and checks a socket before a client trusts it.
package sock

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// maxPath is below the shortest sun_path limit (104 bytes on macOS).
const maxPath = 100

// Path is dir/name, or, when that is too long for a unix socket, a name
// derived from it in a private per-user directory under the temp dir. A
// shared directory such as /tmp is never used directly: another user could
// create the socket first and receive what clients send.
func Path(dir, name string) (string, error) {
	p := filepath.Join(dir, name)
	if len(p) < maxPath {
		return p, nil
	}
	priv, err := privateDir()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(p))
	return filepath.Join(priv, hex.EncodeToString(sum[:])[:16]+".sock"), nil
}

// privateDir is <tmp>/flashpoint-<uid>, created 0700 and checked to be this
// user's own directory.
func privateDir() (string, error) {
	dir := filepath.Join(os.TempDir(), "flashpoint-"+strconv.Itoa(os.Getuid()))
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return "", err
	}
	if err := private(dir); err != nil {
		return "", err
	}
	return dir, nil
}

// private fails unless path is this user's own, is not a symlink, and no
// one else can write to it.
func private(path string) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	switch {
	case st.Mode()&os.ModeSymlink != 0:
		return fmt.Errorf("%s is a symlink; refusing to use it for a socket", path)
	case !ok || int(sys.Uid) != os.Getuid():
		return fmt.Errorf("%s belongs to another user; refusing to use it", path)
	case st.Mode().Perm()&0o022 != 0:
		return fmt.Errorf("%s can be written by other users; refusing to use it", path)
	}
	return nil
}

// Check fails unless the socket and its directory are this user's own and
// no one else can write to them. Call it before sending anything.
func Check(path string) error {
	if err := private(filepath.Dir(path)); err != nil {
		return err
	}
	return private(path)
}

// Listen creates a unix socket that only this user can connect to, with no
// moment when it is open to others.
func Listen(path string) (net.Listener, error) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	os.Remove(path)
	return net.Listen("unix", path)
}

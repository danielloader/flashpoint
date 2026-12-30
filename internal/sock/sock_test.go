//go:build unix

package sock

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPathFallsBackToAPrivateDirectory(t *testing.T) {
	short := t.TempDir()
	if p, err := Path(short, "s"); err != nil || len(short) < maxPath-2 && p != filepath.Join(short, "s") {
		t.Fatalf("%q, %v", p, err)
	}
	long := filepath.Join(t.TempDir(), strings.Repeat("d", 120))
	p, err := Path(long, "daemon.sock")
	if err != nil {
		t.Fatal(err)
	}
	if len(p) >= maxPath || filepath.Dir(p) == os.TempDir() {
		t.Fatalf("fallback %q is too long or in the shared temp dir", p)
	}
	st, err := os.Stat(filepath.Dir(p))
	if err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("private dir %v, %v", st.Mode(), err)
	}
	if again, _ := Path(long, "daemon.sock"); again != p {
		t.Fatal("the fallback must be stable, so clients find the server")
	}
}

// shortDir is a temp dir short enough for a socket path, unlike
// t.TempDir's, which carries the test's name.
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "fp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func TestListenIsPrivateAndCheckPasses(t *testing.T) {
	p := filepath.Join(shortDir(t), "s.sock")
	ln, err := Listen(p)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	st, _ := os.Lstat(p)
	if st.Mode().Perm()&0o077 != 0 {
		t.Fatalf("socket mode %v", st.Mode())
	}
	if err := Check(p); err != nil {
		t.Fatal(err)
	}
}

func TestCheckRefusesWhatOthersCouldHavePlaced(t *testing.T) {
	shared := shortDir(t)
	os.Chmod(shared, 0o777)
	p := filepath.Join(shared, "s.sock")
	ln, err := Listen(p)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := Check(p); err == nil || !strings.Contains(err.Error(), "written by other users") {
		t.Fatalf("world-writable dir: %v", err)
	}

	dir := shortDir(t)
	real := filepath.Join(dir, "real.sock")
	ln2, err := Listen(real)
	if err != nil {
		t.Fatal(err)
	}
	defer ln2.Close()
	link := filepath.Join(dir, "link.sock")
	os.Symlink(real, link)
	if err := Check(link); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlink: %v", err)
	}
}

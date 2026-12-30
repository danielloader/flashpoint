package daemon

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/danielloader/flashpoint/internal/sock"

	"golang.org/x/sys/unix"
)

// ErrNoDaemon means no daemon is listening.
var ErrNoDaemon = errors.New("the flashpoint daemon is not running")

// Client talks to the daemon over its socket.
type Client struct {
	http *http.Client
}

// Connect returns a client for a running daemon, or ErrNoDaemon. It
// refuses a socket that another user could have put there, because up sends
// the caller's environment, secrets and all.
func Connect(stateDir string) (*Client, error) {
	path, err := SocketPath(stateDir)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(path); err != nil {
		return nil, ErrNoDaemon
	}
	if err := sock.Check(path); err != nil {
		return nil, err
	}
	c, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		return nil, ErrNoDaemon
	}
	c.Close()
	return &Client{http: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
	}}}, nil
}

// Ensure connects to the daemon, starting it in the background first if
// it is not running. exe is the flashpoint binary; its output goes to
// daemon.log in stateDir.
func Ensure(stateDir, exe string) (*Client, error) {
	if c, err := Connect(stateDir); err == nil {
		return c, nil
	} else if !errors.Is(err, ErrNoDaemon) {
		return nil, err
	}
	logf, err := os.OpenFile(filepath.Join(stateDir, "daemon.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	defer logf.Close()
	cmd := exec.Command(exe, "daemon")
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.Env = append(os.Environ(), "FLASHPOINT_STATE_DIR="+stateDir)
	// Its own session, so closing this terminal does not stop it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	ended := make(chan struct{})
	go func() { cmd.Wait(); close(ended) }()
	// It first waits for a daemon that is still stopping its stacks. If it
	// ends itself, another may have been quicker.
	deadline := time.Now().Add(LockWait + 5*time.Second)
	for time.Now().Before(deadline) {
		if c, err := Connect(stateDir); err == nil {
			return c, nil
		}
		select {
		case <-ended:
			ended = nil
			deadline = time.Now().Add(time.Second)
		case <-time.After(50 * time.Millisecond):
		}
	}
	return nil, fmt.Errorf("the daemon did not start; see %s", filepath.Join(stateDir, "daemon.log"))
}

// APIError is an error the daemon reported.
type APIError struct {
	Status int
	Code   string `json:"code"`
	Msg    string `json:"error"`
}

func (e *APIError) Error() string { return e.Msg }

func (c *Client) do(method, path string, body, out any) error {
	var rd *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, "http://flashpoint"+path, rd)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		e := &APIError{Status: resp.StatusCode}
		if json.NewDecoder(resp.Body).Decode(e) != nil || e.Msg == "" {
			e.Msg = resp.Status
		}
		return e
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

// Up registers a worktree and starts its stack.
func (c *Client) Up(r UpRequest) (Info, error) {
	var in Info
	return in, c.do("POST", "/worktrees", r, &in)
}

// Down stops a worktree's stack and unregisters it; with purge, its compose
// containers and volumes go too.
func (c *Client) Down(name string, purge bool) error {
	path := "/worktrees/" + url.PathEscape(name)
	if purge {
		path += "?purge=1"
	}
	return c.do("DELETE", path, nil, nil)
}

// Suspend stops a worktree's stack and keeps it registered.
func (c *Client) Suspend(name string) error {
	return c.do("POST", "/worktrees/"+url.PathEscape(name)+"/suspend", nil, nil)
}

// Resume starts a suspended worktree's stack.
func (c *Client) Resume(name string) error {
	return c.do("POST", "/worktrees/"+url.PathEscape(name)+"/resume", nil, nil)
}

// List describes every registered worktree.
func (c *Client) List() ([]Info, error) {
	var out []Info
	return out, c.do("GET", "/worktrees", nil, &out)
}

// ListUsage is List with the CPU and memory that everything uses, which the
// daemon measures while it keeps being asked.
func (c *Client) ListUsage() ([]Info, error) {
	var out []Info
	return out, c.do("GET", "/worktrees?usage=1", nil, &out)
}

// Get describes one worktree.
func (c *Client) Get(name string) (Info, error) {
	var in Info
	return in, c.do("GET", "/worktrees/"+url.PathEscape(name), nil, &in)
}

// Reload rebuilds the named components of a worktree, or without names
// every one flashpoint rebuilds.
func (c *Client) Reload(name string, components ...string) error {
	q := url.Values{"component": components}
	return c.do("POST", "/worktrees/"+url.PathEscape(name)+"/reload?"+q.Encode(), nil, nil)
}

// Shutdown stops the daemon and every stack it runs.
func (c *Client) Shutdown() error { return c.do("POST", "/shutdown", nil, nil) }

// Events streams events: the backlog of up to n lines per worktree, then,
// with follow, what happens next until ctx ends or the daemon stops. wt ""
// means every worktree. The channel closes at the end.
func (c *Client) Events(ctx context.Context, wt string, n int, follow bool) (<-chan Event, error) {
	return c.events(ctx, url.Values{"n": {strconv.Itoa(n)}, "wt": {wt}}, follow)
}

// Lines is Events of every worktree, with the last n lines each has from
// source, or from all of them when it is "".
func (c *Client) Lines(ctx context.Context, source string, n int, follow bool) (<-chan Event, error) {
	return c.events(ctx, url.Values{"n": {strconv.Itoa(n)}, "source": {source}}, follow)
}

func (c *Client) events(ctx context.Context, q url.Values, follow bool) (<-chan Event, error) {
	if follow {
		q.Set("follow", "1")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", "http://flashpoint/events?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("events: %s", resp.Status)
	}
	out := make(chan Event, 256)
	go func() {
		defer close(out)
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var e Event
			if json.Unmarshal(sc.Bytes(), &e) != nil {
				continue
			}
			select {
			case out <- e:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

func pidPath(stateDir string) string { return filepath.Join(stateDir, "daemon.pid") }

// LockWait is how long a new daemon waits for the one before it to stop.
const LockWait = 2 * time.Minute

// LockState makes this process the only daemon for stateDir until it ends or
// calls unlock. If a daemon already answers it fails; if one holds the lock
// but does not answer, it is starting or stopping, and LockState waits.
func LockState(stateDir string, wait time.Duration) (unlock func(), err error) {
	f, err := os.OpenFile(filepath.Join(stateDir, "daemon.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for deadline := time.Now().Add(wait); ; time.Sleep(50 * time.Millisecond) {
		// The kernel drops the lock with the process, however it ends.
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			// A daemon from before there was a lock.
			if _, err := Connect(stateDir); err == nil {
				f.Close()
				return nil, ErrRunning
			} else if !errors.Is(err, ErrNoDaemon) {
				f.Close()
				return nil, err
			}
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			f.Close()
			return nil, err
		}
		if _, err := Connect(stateDir); err == nil {
			f.Close()
			return nil, ErrRunning
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, errors.New("another daemon is starting or stopping, and has not finished")
		}
	}
}

// ErrRunning means a daemon already runs for the state directory.
var ErrRunning = errors.New("the daemon is already running")

// WritePid records this process as the daemon for stateDir.
func WritePid(stateDir string) error {
	return os.WriteFile(pidPath(stateDir), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600)
}

// RemovePid removes the record, if it is this process's.
func RemovePid(stateDir string) {
	if Pid(stateDir) == os.Getpid() {
		os.Remove(pidPath(stateDir))
	}
}

// Pid is the running daemon's pid for stateDir, or 0.
func Pid(stateDir string) int {
	b, err := os.ReadFile(pidPath(stateDir))
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if pid <= 0 || !alive(pid) {
		return 0
	}
	return pid
}

// WaitExit waits up to timeout for pid to exit; true once it has (or for
// pid 0).
func WaitExit(pid int, timeout time.Duration) bool {
	for deadline := time.Now().Add(timeout); pid > 0 && alive(pid); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			return false
		}
	}
	return true
}

func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// BuildInfo names a flashpoint build: its version, which development
// builds share, and a hash of the binary, which tells them apart.
type BuildInfo struct {
	Version string `json:"version"`
	Binary  string `json:"binary"`
}

// BinaryID hashes the running executable; "" if it can't be read.
func BinaryID() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	f, err := os.Open(exe)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// Build is the daemon's BuildInfo.
func (c *Client) Build() (BuildInfo, error) {
	var b BuildInfo
	return b, c.do("GET", "/build", nil, &b)
}

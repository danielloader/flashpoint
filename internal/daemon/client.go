package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/danielloader/flashpoint/internal/sock"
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
	go cmd.Wait()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := Connect(stateDir); err == nil {
			return c, nil
		}
		time.Sleep(50 * time.Millisecond)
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

// Down stops a worktree's stack and unregisters it.
func (c *Client) Down(name string) error {
	return c.do("DELETE", "/worktrees/"+url.PathEscape(name), nil, nil)
}

// List describes every registered worktree.
func (c *Client) List() ([]Info, error) {
	var out []Info
	return out, c.do("GET", "/worktrees", nil, &out)
}

// Get describes one worktree.
func (c *Client) Get(name string) (Info, error) {
	var in Info
	return in, c.do("GET", "/worktrees/"+url.PathEscape(name), nil, &in)
}

// Reload rebuilds a worktree's API.
func (c *Client) Reload(name string) error {
	return c.do("POST", "/worktrees/"+url.PathEscape(name)+"/reload", nil, nil)
}

// RestartWeb restarts a worktree's web dev server.
func (c *Client) RestartWeb(name string) error {
	return c.do("POST", "/worktrees/"+url.PathEscape(name)+"/restart-web", nil, nil)
}

// Shutdown stops the daemon and every stack it runs.
func (c *Client) Shutdown() error { return c.do("POST", "/shutdown", nil, nil) }

// Events streams events: the backlog of up to n lines per worktree, then,
// with follow, what happens next until ctx ends or the daemon stops. wt ""
// means every worktree. The channel closes at the end.
func (c *Client) Events(ctx context.Context, wt string, n int, follow bool) (<-chan Event, error) {
	q := url.Values{"n": {strconv.Itoa(n)}}
	if wt != "" {
		q.Set("wt", wt)
	}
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

package runner

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/danielloader/flashpoint/internal/event"
)

// PortError is a port something else already holds. flashpoint never kills
// the holder.
type PortError struct {
	For    string // what wanted it
	Port   int
	Holder string // "nginx (pid 4242)", when the kernel says
	Err    error
}

func (e *PortError) Error() string {
	return fmt.Sprintf("%s needs port %d, which %s holds; stop that first", e.For, e.Port, e.By())
}

// By is Holder, or "something".
func (e *PortError) By() string {
	if e.Holder == "" {
		return "something"
	}
	return e.Holder
}

// CheckFree fails with a PortError if anything answers on port or holds it.
func CheckFree(what string, port int) error {
	if err := inUse(port); err != nil {
		return &PortError{For: what, Port: port, Holder: holder(port), Err: err}
	}
	return nil
}

// PortFree reports whether nothing listens on port or holds it, on any
// loopback address.
func PortFree(port int) bool { return inUse(port) == nil }

// inUse fails if anything answers on port or holds it. A bind alone is not
// proof: with SO_REUSEADDR, BSD lets a wildcard bind share a port that a
// process holds on 127.0.0.1 or ::1, which is how Vite and Docker's port
// forwards bind.
func inUse(port int) error {
	for _, host := range []string{"127.0.0.1", "::1"} {
		c, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 200*time.Millisecond)
		if err == nil {
			c.Close()
			return errors.New("something answers on it")
		}
	}
	ln, err := net.Listen("tcp", ":"+strconv.Itoa(port))
	if errors.Is(err, syscall.EACCES) {
		// Linux keeps ports under 1024 from ordinary programs. Nothing
		// answered, and Docker, which will bind it, may.
		return nil
	}
	if err != nil {
		return err
	}
	return ln.Close()
}

// captureToggled logs each switch, so the log shows when capture ran, and
// puts it in the status, so ls, status and the dashboard show it. then
// returns once the gateway acts on it.
func captureToggled(log *logger, then func(bool)) func([]string) {
	return func(names []string) {
		on := len(names) > 0
		if then != nil {
			then(on)
		}
		state, what := event.HTTPOff, "off"
		if on {
			state, what = event.HTTPOn, "on for "+strings.Join(names, ", ")
		}
		log.infof(event.System, "http capture %s", what)
		log.update(func(s *event.Status) { s.HTTP = state })
	}
}

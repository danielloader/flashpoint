package runner

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/danielloader/flashpoint/internal/event"
)

// PortError is a port something else already holds. flashpoint never kills
// the holder: it might be another checkout's dev stack.
type PortError struct {
	Name   string
	Port   int
	Holder string // "node (pid 4242)", when the kernel says
	Err    error
}

func (e *PortError) Error() string {
	flag := "--api-port"
	if e.Name == "web" {
		flag = "--web-port"
	}
	by := ""
	if e.Holder != "" {
		by = " by " + e.Holder
	}
	return fmt.Sprintf("%s port %d is already in use%s\n  stop it, or move your app to another port and pass that with %s", e.Name, e.Port, by, flag)
}

// checkFree fails with a PortError if anything answers on port or holds it.
func checkFree(name string, port int) error {
	if err := inUse(port); err != nil {
		return &PortError{Name: name, Port: port, Holder: holder(port), Err: err}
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
	if err != nil {
		return err
	}
	return ln.Close()
}

// captureToggled logs each switch, so the API log shows when capture ran,
// and puts it in the status, so ls, status and the dashboard show it. then
// returns once the gateway acts on it.
func captureToggled(log *logger, then func(bool)) func(bool) {
	return func(on bool) {
		state := event.HTTPOff
		if on {
			state = event.HTTPOn
		}
		if then != nil {
			then(on)
		}
		log.infof(event.API, "http capture %s", state)
		log.update(func(s *event.Status) { s.HTTP = state })
	}
}

// Package event is what the runner tells a front end: log lines and status.
package event

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// Source is whose line it is: a component's name, or System.
type Source string

// System is flashpoint itself.
const System Source = "flashpoint"

// Kind separates a child's own output from what flashpoint says about it.
type Kind int

const (
	Output     Kind = iota // a line the child wrote
	Info                   // flashpoint's own note, e.g. "ready in 1.2s"
	Error                  // flashpoint's note about a failure
	Diagnostic             // compiler output from a failed build
	Marker                 // "--- build #3 started": for log files, not screens
)

// Line is one line of log.
type Line struct {
	Seq    uint64
	Time   time.Time
	Source Source
	Kind   Kind
	Text   string
}

// State is a component's state.
type State int

const (
	Starting    State = iota
	Building          // a build is running; what ran before, if anything, still does
	Ready             // running, or built when there is nothing to run
	Offline           // not running, or not listening where it should
	Crashed           // exited on its own
	BuildFailed       // the last build failed
	Queued            // a build is waiting for a free build slot
)

func (s State) String() string {
	return [...]string{"starting", "building", "ready", "offline", "crashed", "build failed", "queued"}[s]
}

// Failed reports a state that needs someone's attention.
func (s State) Failed() bool { return s == BuildFailed || s == Crashed || s == Offline }

// HTTPState is whether HTTP exchanges are recorded.
type HTTPState int

const (
	HTTPNone HTTPState = iota // nothing can record them
	HTTPOff
	HTTPOn
)

func (s HTTPState) String() string { return [...]string{"none", "off", "on"}[s] }

// Component is a snapshot of one component.
type Component struct {
	Name   string
	State  State
	Detail string // the error summary for a failed build or a crash
	// Serving is true while some build of it runs, which a failed build
	// does not change.
	Serving bool
	// Rebuilt is whether flashpoint builds or restarts it on a change.
	Rebuilt   bool
	LastBuild time.Duration
	LastReady time.Duration // save to serving, for the last restart
	// ErrorSeq is the first line of the last failed build's output.
	ErrorSeq uint64
	// URL is where a person reaches it, and Local its own port; "" for one
	// without an address.
	URL   string
	Local string
}

// Status is a snapshot of a worktree's stack.
type Status struct {
	Components []Component
	// Services are the compose stack's addresses.
	Services []Service
	HTTP     HTTPState
	// ProbeDials counts the connections flashpoint has opened to check
	// readiness, for GET /status; it should stay flat while idle.
	ProbeDials int64
}

// Clone returns a copy that shares nothing with s.
func (s Status) Clone() Status {
	s.Components = slices.Clone(s.Components)
	s.Services = slices.Clone(s.Services)
	return s
}

// Overall is the state of the whole stack, and the component it is down to:
// a failure first, then whatever is still on its way.
func (s Status) Overall() (State, Component) {
	if len(s.Components) == 0 {
		return Starting, Component{}
	}
	rank := func(st State) int {
		return slices.Index([]State{Ready, Queued, Building, Starting, Offline, Crashed, BuildFailed}, st)
	}
	worst := s.Components[0]
	for _, c := range s.Components[1:] {
		if rank(c.State) > rank(worst.State) {
			worst = c
		}
	}
	return worst.State, worst
}

// Sink receives events. Its methods may be called from any goroutine.
type Sink interface {
	Line(Line)
	Status(Status)
}

// Seconds formats a duration the way the log lines do: 1.4s, or 85ms.
func Seconds(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}

// Service is one port of a compose service.
type Service struct {
	Name string `json:"name"`
	// Service is the compose service, which has the name's log.
	Service string `json:"service"`
	// State is its container's: "ready", "starting", "restarting",
	// "unhealthy", "paused" or "stopped".
	State string `json:"state"`
	// Address is where a person reaches it: a URL, or host:port.
	Address string `json:"address"`
	// Local is its own port on this machine, which needs no name lookup.
	Local string `json:"local"`
}

// Link reports whether Address is a URL.
func (s Service) Link() bool { return strings.Contains(s.Address, "://") }

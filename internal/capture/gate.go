package capture

import (
	"context"
	"sync/atomic"
	"time"
)

const (
	stateReady = iota
	stateHold
	stateOffline
)

// gate is whether requests go through to the app, wait for it, or get a
// 503. It is one atomic load on the way through while the app is ready.
type gate struct{ cur atomic.Pointer[gateState] }

type gateState struct {
	state   int
	body    string
	changed chan struct{} // closed when the state changes
}

func (g *gate) set(state int, body string) {
	next := &gateState{state: state, body: body, changed: make(chan struct{})}
	if old := g.cur.Swap(next); old != nil {
		close(old.changed)
	}
}

// wait returns true once requests may go through. It returns false with
// the body to answer with when the app is offline or the hold runs out,
// or when ctx ends.
func (g *gate) wait(ctx context.Context, hold time.Duration) (bool, string) {
	var timeout <-chan time.Time
	for {
		s := g.cur.Load()
		switch s.state {
		case stateReady:
			return true, ""
		case stateOffline:
			return false, s.body
		}
		if timeout == nil {
			t := time.NewTimer(hold)
			defer t.Stop()
			timeout = t.C
		}
		select {
		case <-s.changed:
		case <-timeout:
			return false, "flashpoint: the API is restarting and was not ready within " + hold.String() + "; try again\n"
		case <-ctx.Done():
			return false, ""
		}
	}
}

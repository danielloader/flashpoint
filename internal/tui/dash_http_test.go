package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/danielloader/flashpoint/internal/capture"
	"github.com/danielloader/flashpoint/internal/daemon"
	"github.com/danielloader/flashpoint/internal/event"
)

type fakeCapture struct {
	on   bool
	ch   chan capture.Exchange
	sets []bool
}

func (f *fakeCapture) Status() (capture.Status, error) {
	st := capture.Status{}
	if f.on {
		st.On = []string{"api"}
	}
	return st, nil
}
func (f *fakeCapture) Set(on bool, _ ...string) (capture.Status, error) {
	f.on = on
	f.sets = append(f.sets, on)
	return f.Status()
}
func (f *fakeCapture) Follow(context.Context, int) (<-chan capture.Exchange, error) { return f.ch, nil }

// httpDash opens feat-auth's HTTP tab on a fake capture, running the
// tab's commands as the program would.
func httpDash(t *testing.T, f *fakeCapture) *dashModel {
	t.Helper()
	d, _, _ := testDash()
	d.capture = func(string) (capturer, error) { return f, nil }
	d.Update(dashListMsg{list: []daemon.Info{{Name: "feat-auth", Root: "/src/feat-auth"}}})
	dashPress(d, "enter") // feat-auth's logs
	_, cmd := d.Update(tea.KeyPressMsg{Code: 'H', Text: "H"})
	_, next := d.Update(cmd()) // opened; the next batch is pending
	if d.view != viewHTTP || d.http == nil {
		t.Fatalf("not in the HTTP tab: view %d", d.view)
	}
	d.httpNext = next
	return d
}

// feed delivers exchanges as the stream would.
func feed(d *dashModel, f *fakeCapture, ex ...capture.Exchange) {
	for _, e := range ex {
		f.ch <- e
	}
	_, d.httpNext = d.Update(d.httpNext())
}

func TestDashHTTPTabShowsLiveExchanges(t *testing.T) {
	f := &fakeCapture{ch: make(chan capture.Exchange, 8)}
	d := httpDash(t, f)
	if s := dashScreen(d); !strings.Contains(s, "capture off") || !strings.Contains(s, "Nothing recorded yet") {
		t.Fatalf("empty tab:\n%s", s)
	}
	feed(d, f,
		capture.Exchange{ID: 1, Method: "GET", URL: "/api/ok", Status: 200},
		capture.Exchange{ID: 2, Method: "POST", URL: "/api/orders", Status: 422,
			Response: capture.Message{Body: `{"error":"qty"}`, ContentType: "application/json"}},
	)
	s := dashScreen(d)
	if !strings.Contains(s, "/api/ok") || !strings.Contains(s, "▸ #2") || !strings.Contains(s, "2 shown of 2 kept") {
		t.Fatalf("list:\n%s", s)
	}
	// f: failed only.
	dashPress(d, "f")
	if s := dashScreen(d); strings.Contains(s, "/api/ok") || !strings.Contains(s, "/api/orders") || !strings.Contains(s, "failed only") {
		t.Fatalf("failed only:\n%s", s)
	}
	// enter: the exchange in full; esc: back to the list.
	dashPress(d, "enter")
	if s := dashScreen(d); !strings.Contains(s, "POST /api/orders") || !strings.Contains(s, "HTTP 422") || !strings.Contains(s, `"error": "qty"`) {
		t.Fatalf("detail:\n%s", s)
	}
	// It stays put as others arrive, and in a window too short for it.
	feed(d, f, capture.Exchange{ID: 3, Method: "GET", URL: "/api/later", Status: 500})
	if s := dashScreen(d); !strings.Contains(s, "POST /api/orders") {
		t.Fatalf("the detail moved on:\n%s", s)
	}
	d.Update(tea.WindowSizeMsg{Width: 80, Height: 1})
	dashScreen(d)
	d.Update(tea.WindowSizeMsg{Width: 120, Height: 20})
	dashPress(d, "esc", "k")
	if s := dashScreen(d); !strings.Contains(s, "▸ #2") {
		t.Fatalf("back to the list:\n%s", s)
	}
}

func TestDashHTTPTabTogglesCapture(t *testing.T) {
	f := &fakeCapture{ch: make(chan capture.Exchange, 1)}
	d := httpDash(t, f)
	_, cmd := d.Update(tea.KeyPressMsg{Code: 'c', Text: "c"})
	d.Update(cmd())
	if len(f.sets) != 1 || !f.sets[0] || !strings.Contains(dashScreen(d), "● capture on for api") {
		t.Fatalf("sets %v:\n%s", f.sets, dashScreen(d))
	}
}

// An agent turned it on since the tab opened: c turns it off.
func TestDashHTTPToggleGoesByTheStateNow(t *testing.T) {
	f := &fakeCapture{ch: make(chan capture.Exchange, 1)}
	d := httpDash(t, f)
	f.on = true
	st := stack(event.Ready, "")
	st.HTTP = event.HTTPOn
	if _, cmd := d.Update(dashEventsMsg{{Worktree: "feat-auth", Status: &st}}); cmd == nil {
		t.Error("the tab did not look again")
	} else if d.Update(cmd()); !strings.Contains(dashScreen(d), "● capture on for api") {
		t.Errorf("header:\n%s", dashScreen(d))
	}
	_, cmd := d.Update(tea.KeyPressMsg{Code: 'c', Text: "c"})
	d.Update(cmd())
	if len(f.sets) != 1 || f.sets[0] {
		t.Errorf("sets %v, want one, off", f.sets)
	}
}

func TestDashHTTPTabWithoutAGateway(t *testing.T) {
	d, _, _ := testDash()
	d.capture = func(string) (capturer, error) { return nil, capture.ErrNoGateway }
	dashPress(d, "enter")
	_, cmd := d.Update(tea.KeyPressMsg{Code: 'H', Text: "H"})
	d.Update(cmd())
	if s := dashScreen(d); !strings.Contains(s, "flashpoint up") {
		t.Fatalf("no gateway:\n%s", s)
	}
	// H goes back to the logs; esc goes to the overview.
	dashPress(d, "H")
	if d.view != viewWorktree || d.http != nil {
		t.Fatalf("view %d, http %v", d.view, d.http)
	}
}

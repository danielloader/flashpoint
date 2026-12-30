package tui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/danielloader/flashpoint/internal/daemon"
	"github.com/danielloader/flashpoint/internal/event"
)

type fakeClient struct{ calls []string }

func (f *fakeClient) Events(context.Context, string, int, bool) (<-chan daemon.Event, error) {
	return nil, nil
}
func (f *fakeClient) ListUsage() ([]daemon.Info, error) { return nil, nil }
func (f *fakeClient) Tests() (daemon.TestQueue, error)  { return daemon.TestQueue{}, nil }
func (f *fakeClient) Reload(n string, only ...string) error {
	f.calls = append(f.calls, strings.Join(append([]string{"reload", n}, only...), " "))
	return nil
}
func (f *fakeClient) Down(n string, _ bool) error { f.calls = append(f.calls, "down "+n); return nil }

func (f *fakeClient) Suspend(n string) error {
	f.calls = append(f.calls, "suspend "+n)
	return nil
}
func (f *fakeClient) Resume(n string) error {
	f.calls = append(f.calls, "resume "+n)
	return nil
}

func testDash() (*dashModel, *fakeClient, *bool) {
	c := &fakeClient{}
	cancelled := false
	d := newDash(c, "v0", func(string) {}, func() { cancelled = true })
	d.Update(tea.WindowSizeMsg{Width: 120, Height: 20})
	st := func(api event.State, detail string) *event.Status {
		s := stack(api, detail)
		return &s
	}
	d.Update(dashEventsMsg{
		{Worktree: "feat-auth", Status: st(event.Ready, "")},
		{Worktree: "spike-search", Status: st(event.BuildFailed, "./search/index.go:41:2: undefined: tokenizer")},
		{Worktree: "fix-cart", Status: st(event.Queued, "")},
		{Worktree: "feat-auth", Line: &event.Line{Seq: 1, Source: "api", Text: "listening on :41001"}},
		{Worktree: "fix-cart", Line: &event.Line{Seq: 1, Source: "api", Text: "waiting for a build slot"}},
	})
	return d, c, &cancelled
}

func dashScreen(d *dashModel) string { return ansi.Strip(d.render()) }

// run executes a command the way the program would, feeding its message back.
func run(d *dashModel, cmd tea.Cmd) {
	if cmd != nil {
		if msg := cmd(); msg != nil {
			d.Update(msg)
		}
	}
}

func dashPress(d *dashModel, keys ...string) {
	for _, k := range keys {
		var msg tea.KeyPressMsg
		switch k {
		case "enter":
			msg = tea.KeyPressMsg{Code: tea.KeyEnter}
		case "esc":
			msg = tea.KeyPressMsg{Code: tea.KeyEscape}
		case "down":
			msg = tea.KeyPressMsg{Code: tea.KeyDown}
		default:
			r := []rune(k)[0]
			msg = tea.KeyPressMsg{Code: r, Text: k}
		}
		_, cmd := d.Update(msg)
		if k != "q" {
			run(d, cmd)
		}
	}
}

func TestDashOverview(t *testing.T) {
	d, _, _ := testDash()
	s := dashScreen(d)
	for _, want := range []string{
		"3 worktrees · builds 0 running, 1 queued",
		"feat-auth", "● api  ● web",
		"spike-search", "● api build failed", "api: ./search/index.go:41:2: undefined: tokenizer",
		"fix-cart", "● api queued",
		"q detach",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("no %q in:\n%s", want, s)
		}
	}
	// Sorted by name, the first selected.
	if strings.Index(s, "feat-auth") > strings.Index(s, "fix-cart") || !strings.Contains(s, "▸ feat-auth") {
		t.Errorf("order or selection:\n%s", s)
	}
}

func TestDashOpensAWorktreeAndGoesBack(t *testing.T) {
	d, c, _ := testDash()
	dashPress(d, "down", "enter")
	s := dashScreen(d)
	if !strings.Contains(s, "◂ esc  fix-cart") || !strings.Contains(s, "waiting for a build slot") || strings.Contains(s, "listening on") {
		t.Fatalf("worktree view:\n%s", s)
	}
	if !strings.Contains(s, "q detach") {
		t.Fatalf("hints should say detach:\n%s", s)
	}
	// r rebuilds everything, or on a component's tab just that.
	dashPress(d, "r", "2", "r", "]")
	if want := []string{"reload fix-cart", "reload fix-cart api"}; !slices.Equal(c.calls, want) {
		t.Fatalf("calls %q, want %q", c.calls, want)
	}
	if s := dashScreen(d); !strings.Contains(s, "◂ esc  spike-search") {
		t.Fatalf("] should move to the next worktree:\n%s", s)
	}
	dashPress(d, "esc")
	if s := dashScreen(d); !strings.Contains(s, "3 worktrees") {
		t.Fatalf("esc should go back:\n%s", s)
	}
}

func TestDashAllLogsAreLabelled(t *testing.T) {
	d, _, _ := testDash()
	dashPress(d, "a")
	s := dashScreen(d)
	if !strings.Contains(s, "feat-auth listening on :41001") || !strings.Contains(s, "fix-cart waiting for a build slot") {
		t.Fatalf("all view:\n%s", s)
	}
}

func TestDashDownNeedsASecondPress(t *testing.T) {
	d, c, _ := testDash()
	dashPress(d, "d")
	if len(c.calls) != 0 || !strings.Contains(dashScreen(d), "press d again to stop feat-auth") {
		t.Fatalf("first d: %q\n%s", c.calls, dashScreen(d))
	}
	dashPress(d, "d")
	if len(c.calls) != 1 || c.calls[0] != "down feat-auth" {
		t.Fatalf("calls %q", c.calls)
	}
	// Another key in between cancels.
	dashPress(d, "down", "d", "j", "d")
	if len(c.calls) != 1 {
		t.Fatalf("calls %q", c.calls)
	}
}

func TestDashSuspendsAndResumes(t *testing.T) {
	d, c, _ := testDash()
	dashPress(d, "s")
	d.Update(dashEventsMsg{{Worktree: "feat-auth", Gone: true, Reason: daemon.Suspended}})
	in := daemon.Info{Name: "feat-auth"}
	in.Status.State = "suspended"
	d.Update(dashListMsg{asked: time.Now(), list: []daemon.Info{in, {Name: "fix-cart"}, {Name: "spike-search"}}})
	if s := dashScreen(d); !strings.Contains(s, "▸ feat-auth     suspended") {
		t.Fatalf("no suspended worktree in:\n%s", s)
	}
	dashPress(d, "s")
	if !slices.Equal(c.calls, []string{"suspend feat-auth", "resume feat-auth"}) {
		t.Fatalf("calls %q", c.calls)
	}
}

func TestDashShowsWhatAWorktreeUses(t *testing.T) {
	d, _, _ := testDash()
	in := daemon.Info{Name: "feat-auth", Usage: map[string]daemon.Usage{"api": {CPU: 12, Mem: 100 << 20}, "db": {CPU: 3.4, Mem: 50 << 20}}}
	d.Update(dashListMsg{asked: time.Now(), list: []daemon.Info{in, {Name: "fix-cart"}, {Name: "spike-search"}}})
	if s := dashScreen(d); strings.Contains(s, "MEMORY") {
		t.Errorf("no room for it at 120 columns:\n%s", s)
	}
	d.Update(tea.WindowSizeMsg{Width: 150, Height: 20})
	if s := dashScreen(d); !strings.Contains(s, "CPU  MEMORY") || !strings.Contains(s, "15%  150 MB") {
		t.Errorf("no usage in:\n%s", s)
	}
}

func TestDashGoneWorktreeLeavesItsView(t *testing.T) {
	d, _, _ := testDash()
	dashPress(d, "enter")
	d.Update(dashEventsMsg{{Worktree: "feat-auth", Gone: true}})
	s := dashScreen(d)
	if !strings.Contains(s, "2 worktrees") || !strings.Contains(s, "feat-auth is down") {
		t.Fatalf("after gone:\n%s", s)
	}
}

func TestDashQDetaches(t *testing.T) {
	d, _, cancelled := testDash()
	dashPress(d, "enter", "q")
	if !*cancelled {
		t.Fatal("q should detach")
	}
}

func TestDashShowsTheTestQueue(t *testing.T) {
	d, _, _ := testDash()
	now := time.Now()
	d.Update(dashListMsg{tests: daemon.TestQueue{Slots: 2,
		Running: []daemon.TestHolder{{Worktree: "feat-auth", Since: now.Add(-90 * time.Second)}},
		Waiting: []daemon.TestHolder{{Worktree: "fix-cart", Since: now}}}})
	s := dashScreen(d)
	for _, want := range []string{"tests 1/2 running, 1 queued", "running 90.", "queued #1"} {
		if !strings.Contains(s, want) {
			t.Errorf("no %q in:\n%s", want, s)
		}
	}
}

func TestDashClickReachesTheTabUnderIt(t *testing.T) {
	d, _, _ := testDash()
	dashPress(d, "enter")
	d.render()
	l := d.shown()
	x := l.tabZones[1].x0 + 1
	d.Update(tea.MouseClickMsg{X: x, Y: 0, Button: tea.MouseLeft})
	if l.tab != tabAll {
		t.Errorf("a click on the crumb went to tab %q", l.tab)
	}
	d.Update(tea.MouseClickMsg{X: x, Y: 1, Button: tea.MouseLeft})
	if l.tab != "api" {
		t.Errorf("a click on api's tab went to %q", l.tab)
	}
}

// A list made while a worktree was going does not bring it back, and one
// made since forgets what it lacks.
func TestDashListAndGoneWorktrees(t *testing.T) {
	d, _, _ := testDash()
	asked := time.Now()
	d.Update(dashEventsMsg{{Worktree: "feat-auth", Gone: true}})
	d.Update(dashListMsg{asked: asked, list: []daemon.Info{{Name: "feat-auth"}, {Name: "fix-cart"}, {Name: "spike-search"}}})
	if d.wts["feat-auth"] != nil {
		t.Error("a stale list brought it back")
	}
	d.Update(dashListMsg{asked: time.Now(), list: []daemon.Info{{Name: "fix-cart"}}})
	if len(d.names) != 1 {
		t.Errorf("still there: %q", d.names)
	}
}

func TestDashKeepsAskingAfterAFailure(t *testing.T) {
	d, _, _ := testDash()
	_, cmd := d.Update(dashListMsg{err: errors.New("too many open files")})
	if cmd == nil || len(d.names) != 3 || !strings.Contains(dashScreen(d), "too many open files") {
		t.Fatalf("asks again: %v, %d worktrees\n%s", cmd != nil, len(d.names), dashScreen(d))
	}
}

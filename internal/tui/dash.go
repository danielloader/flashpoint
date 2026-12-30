package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/danielloader/flashpoint/internal/daemon"
	"github.com/danielloader/flashpoint/internal/event"
	"github.com/danielloader/flashpoint/internal/gitstate"
)

// DashClient is what the dashboard needs from the daemon.
type DashClient interface {
	Events(ctx context.Context, wt string, n int, follow bool) (<-chan daemon.Event, error)
	ListUsage() ([]daemon.Info, error)
	Queues() (daemon.QueueList, error)
	Reload(name string, components ...string) error
	Down(name string, purge bool) error
	Suspend(name string) error
	Resume(name string) error
}

type dashView int

const (
	viewOverview dashView = iota
	viewWorktree
	viewAll
	viewHTTP // the captured requests of the worktree d.cur
)

type (
	dashEventsMsg []daemon.Event
	dashListMsg   struct {
		asked  time.Time
		list   []daemon.Info
		queues []daemon.Queue
		err    error
	}
	dashClosedMsg struct{}
	dashFlashMsg  string
	dashListTick  struct{}
)

// wtView is one worktree as the dashboard knows it.
type wtView struct {
	name   string
	since  time.Time // when the dashboard first heard of it
	info   daemon.Info
	status event.Status
	log    *model
}

type dashModel struct {
	width, height int

	client  DashClient
	version string
	open    func(string)
	cancel  func()

	wts   map[string]*wtView
	names []string             // sorted
	gone  map[string]time.Time // when each that is no more went
	sel   int
	view  dashView
	cur   string // the worktree shown in viewWorktree
	all   *model // every worktree's lines, labelled

	queues  []daemon.Queue
	http    *httpPane // the HTTP tab, while it is open
	recheck bool      // its capture state may have changed
	// httpNext is the tab's pending read; tests run it by hand.
	httpNext tea.Cmd
	// capture reaches a worktree's capture; tests replace it.
	capture func(root string) (capturer, error)
	confirm string // a worktree awaiting a second d
	flash   string
	closed  bool
	now     time.Time
}

func newDash(c DashClient, version string, open func(string), cancel func()) *dashModel {
	d := &dashModel{client: c, version: version, open: open, cancel: cancel, wts: map[string]*wtView{}, gone: map[string]time.Time{}, now: time.Now(), capture: openCapture}
	d.all = d.newLog()
	return d
}

func (d *dashModel) newLog() *model {
	m := newModel(d.version, d.open)
	if d.width > 0 {
		m.Update(tea.WindowSizeMsg{Width: d.width, Height: d.height - 1})
	}
	return m
}

// RunDash shows the dashboard for the daemon's worktrees until q, ctrl+c
// or the daemon stopping. start, if set, opens on that worktree.
func RunDash(ctx context.Context, c DashClient, version, start string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	events, err := c.Events(ctx, "", 1000, true)
	if err != nil {
		return err
	}
	d := newDash(c, version, openURL, cancel)
	if start != "" {
		d.view, d.cur = viewWorktree, start
	}
	p := tea.NewProgram(d, tea.WithContext(context.WithoutCancel(ctx)))
	go forward(ctx, p, events)
	if _, err := p.Run(); err != nil {
		return err
	}
	if d.closed {
		return errors.New("the daemon stopped")
	}
	return nil
}

// forward batches events so a chatty worktree costs one render per 50ms.
func forward(ctx context.Context, p *tea.Program, events <-chan daemon.Event) {
	var (
		mu  sync.Mutex
		buf []daemon.Event
	)
	flush := func() {
		mu.Lock()
		b := buf
		buf = nil
		mu.Unlock()
		if len(b) > 0 {
			p.Send(dashEventsMsg(b))
		}
	}
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			flush()
		case e, ok := <-events:
			if !ok {
				flush()
				if ctx.Err() == nil {
					p.Send(dashClosedMsg{})
				}
				return
			}
			mu.Lock()
			buf = append(buf, e)
			mu.Unlock()
		}
	}
}

func (d *dashModel) Init() tea.Cmd { return tea.Batch(tick(), d.list()) }

func (d *dashModel) list() tea.Cmd {
	return func() tea.Msg {
		asked := time.Now()
		l, err := d.client.ListUsage()
		if err != nil {
			return dashListMsg{err: err}
		}
		q, _ := d.client.Queues()
		return dashListMsg{asked: asked, list: l, queues: q.Queues}
	}
}

func (d *dashModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		d.width, d.height = msg.Width, msg.Height
		sub := tea.WindowSizeMsg{Width: msg.Width, Height: msg.Height - 1}
		d.all.Update(sub)
		for _, w := range d.wts {
			w.log.Update(sub)
		}
	case tickMsg:
		d.now = time.Time(msg)
		d.all.Update(msg)
		for _, w := range d.wts {
			w.log.Update(msg)
		}
		return d, tick()
	case dashListTick:
		return d, d.list()
	case dashListMsg:
		again := tea.Tick(2*time.Second, func(time.Time) tea.Msg { return dashListTick{} })
		if msg.err != nil {
			d.flash = msg.err.Error()
			return d, again
		}
		listed := map[string]bool{}
		for _, in := range msg.list {
			listed[in.Name] = true
			if d.gone[in.Name].After(msg.asked) {
				continue // it went while the list was being made
			}
			w := d.ensure(in.Name)
			w.info, w.log.url = in, in.URL
		}
		for _, name := range slices.Clone(d.names) {
			if !listed[name] && d.wts[name].since.Before(msg.asked) {
				d.remove(name)
			}
		}
		d.queues = msg.queues
		return d, again
	case dashEventsMsg:
		d.apply(msg)
		if d.recheck {
			d.recheck = false
			return d, d.http.check()
		}
	case dashFlashMsg:
		d.flash = string(msg)
	case dashClosedMsg:
		d.closed = true
		return d, tea.Quit
	case httpOpenedMsg, httpBatchMsg, httpStatusMsg:
		return d, d.httpUpdate(msg)
	case tea.KeyPressMsg:
		return d, d.key(msg)
	case tea.MouseMsg:
		if l := d.shown(); l != nil {
			// The log view starts one row down, under the crumb.
			switch msg := msg.(type) {
			case tea.MouseClickMsg:
				if msg.Y > 0 {
					msg.Y--
					l.Update(msg)
				}
			case tea.MouseWheelMsg:
				l.Update(msg)
			}
		}
	}
	return d, nil
}

func (d *dashModel) ensure(name string) *wtView {
	w := d.wts[name]
	if w == nil {
		w = &wtView{name: name, log: d.newLog(), since: time.Now()}
		d.wts[name] = w
		d.names = append(d.names, name)
		slices.Sort(d.names)
	}
	return w
}

func (d *dashModel) apply(events []daemon.Event) {
	lines := map[string][]event.Line{}
	var all []event.Line
	for _, e := range events {
		switch {
		case e.Gone:
			d.remove(e.Worktree)
			if e.Reason != "" {
				d.flash = e.Worktree + ": " + e.Reason
			}
			delete(lines, e.Worktree)
		case e.Status != nil:
			w := d.ensure(e.Worktree)
			if h := d.http; h != nil && h.wt == e.Worktree && w.status.HTTP != e.Status.HTTP {
				d.recheck = true // someone switched its capture
			}
			w.status = *e.Status
			w.log.Update(statusMsg(w.status))
		case e.Line != nil:
			d.ensure(e.Worktree)
			lines[e.Worktree] = append(lines[e.Worktree], *e.Line)
			l := *e.Line
			l.Text = sDim.Render(e.Worktree) + " " + l.Text
			all = append(all, l)
		case e.Dropped > 0:
			d.flash = fmt.Sprintf("%d events dropped: the dashboard fell behind", e.Dropped)
		}
	}
	for name, ls := range lines {
		if w := d.wts[name]; w != nil {
			w.log.Update(linesMsg(ls))
		}
	}
	if len(all) > 0 {
		d.all.Update(linesMsg(all))
	}
}

func (d *dashModel) remove(name string) {
	d.gone[name] = time.Now()
	delete(d.wts, name)
	if i := slices.Index(d.names, name); i >= 0 {
		d.names = slices.Delete(d.names, i, i+1)
	}
	d.sel = min(d.sel, max(0, len(d.names)-1))
	if (d.view == viewWorktree || d.view == viewHTTP) && d.cur == name {
		d.closeHTTP()
		d.view = viewOverview
		d.flash = name + " is down"
	}
}

func (d *dashModel) selected() *wtView {
	if d.sel < len(d.names) {
		return d.wts[d.names[d.sel]]
	}
	return nil
}

// shown is the log view on screen, if any.
func (d *dashModel) shown() *model {
	switch d.view {
	case viewWorktree:
		if w := d.wts[d.cur]; w != nil {
			return w.log
		}
	case viewAll:
		return d.all
	}
	return nil
}

// act runs a daemon call off the UI goroutine and reports its outcome.
func (d *dashModel) act(done string, f func() error) tea.Cmd {
	return func() tea.Msg {
		if err := f(); err != nil {
			return dashFlashMsg(err.Error())
		}
		return dashFlashMsg(done)
	}
}

func (d *dashModel) quit() tea.Cmd {
	d.closeHTTP()
	d.cancel()
	return tea.Quit
}

func (d *dashModel) key(k tea.KeyPressMsg) tea.Cmd {
	s := k.String()
	if s == "ctrl+c" {
		return d.quit()
	}
	if d.view == viewHTTP && d.http != nil {
		return d.httpKey(s)
	}
	if l := d.shown(); l != nil {
		return d.logKey(l, k, s)
	}
	pending := d.confirm
	d.confirm = ""
	d.flash = ""
	w := d.selected()
	switch s {
	case "q":
		return d.quit()
	case "up", "k":
		d.sel = max(0, d.sel-1)
	case "down", "j":
		d.sel = min(max(0, len(d.names)-1), d.sel+1)
	case "enter", "right", "l":
		if w != nil {
			d.view, d.cur = viewWorktree, w.name
		}
	case "a":
		d.view = viewAll
	case "r":
		if w != nil {
			return d.act("rebuilding "+w.name, func() error { return d.client.Reload(w.name) })
		}
	case "o":
		if w != nil && w.info.URL != "" {
			d.open(w.info.URL)
		}
	case "s":
		switch {
		case w == nil:
		case w.info.Status.State == "suspended":
			d.flash = "resuming " + w.name
			return d.act(w.name+" resumed", func() error { return d.client.Resume(w.name) })
		default:
			d.flash = "suspending " + w.name
			return d.act(w.name+" suspended; s resumes it", func() error { return d.client.Suspend(w.name) })
		}
	case "d":
		if w == nil {
			break
		}
		if pending == w.name {
			return d.act("stopping "+w.name, func() error { return d.client.Down(w.name, false) })
		}
		d.confirm = w.name
		d.flash = "press d again to stop " + w.name + " and unregister it"
	}
	return nil
}

// logKey handles a key while a log view is shown: the dashboard's own keys
// first, the rest to the view.
func (d *dashModel) logKey(l *model, k tea.KeyPressMsg, s string) tea.Cmd {
	if l.filtering || l.help {
		l.Update(k)
		return nil
	}
	switch s {
	case "q":
		return d.quit()
	case "esc":
		if l.filter != "" {
			l.Update(k)
			return nil
		}
		d.view = viewOverview
		return nil
	case "[", "]":
		if d.view == viewWorktree {
			d.switchWorktree(s)
		}
		return nil
	case "H":
		if d.view == viewWorktree {
			d.view = viewHTTP
			return d.openHTTP()
		}
	case "r":
		if d.view != viewWorktree {
			return nil
		}
		name, what := d.cur, d.cur
		var only []string
		if c, ok := l.component(); ok {
			only, what = []string{c.Name}, c.Name
		}
		return d.act("rebuilding "+what, func() error { return d.client.Reload(name, only...) })
	}
	l.Update(k)
	return nil
}

// switchWorktree moves to the previous ("[") or next ("]") worktree.
func (d *dashModel) switchWorktree(s string) {
	if len(d.names) == 0 {
		return
	}
	i := max(0, slices.Index(d.names, d.cur))
	if s == "]" {
		i = (i + 1) % len(d.names)
	} else {
		i = (i + len(d.names) - 1) % len(d.names)
	}
	d.cur, d.sel = d.names[i], i
}

func (d *dashModel) View() tea.View {
	v := tea.NewView(d.render())
	v.AltScreen = true
	v.WindowTitle = "flashpoint dash"
	if l := d.shown(); l != nil && l.mouse {
		v.MouseMode = tea.MouseModeCellMotion
	}
	return v
}

func (d *dashModel) render() string {
	if d.width == 0 || d.height == 0 {
		return ""
	}
	if d.view == viewHTTP && d.http != nil {
		return d.renderHTTP()
	}
	if l := d.shown(); l != nil {
		return d.crumb() + "\n" + l.render()
	}
	return d.overview()
}

// crumb is the row above a log view: where you are and how to go back.
func (d *dashModel) crumb() string {
	left := " " + sDim.Render("◂ esc  ")
	if d.view == viewAll {
		left += sKey.Render("every worktree")
	} else if w := d.wts[d.cur]; w != nil {
		left += sKey.Render(w.name) + sDim.Render("  "+w.info.Root)
		if w.info.URL != "" {
			left += "  " + sLink.Hyperlink(w.info.URL).Render(strings.TrimPrefix(w.info.URL, "http://"))
		}
	} else {
		left += sKey.Render(d.cur) + sDim.Render("  (not up)")
	}
	right := ""
	if d.flash != "" {
		right = lipgloss.NewStyle().Foreground(amber).Render(d.flash) + " "
	}
	return fill(left, right, d.width)
}

func (d *dashModel) overview() string {
	rows := make([]string, 0, d.height)
	building, queued := 0, 0
	for _, w := range d.wts {
		for _, c := range w.status.Components {
			switch c.State {
			case event.Building:
				building++
			case event.Queued:
				queued++
			}
		}
	}
	running, waiting := 0, 0
	for _, q := range d.queues {
		running, waiting = running+len(q.Running), waiting+len(q.Waiting)
	}
	head := sBrand.Render("⚡ flashpoint") + sDim.Render(fmt.Sprintf("  %d worktrees · builds %d running, %d queued · queues %d running, %d waiting",
		len(d.names), building, queued, running, waiting))
	rows = append(rows, head, sDim.Render(strings.Repeat("─", d.width)))

	nameW, compW := 4, 10
	for _, n := range d.names {
		nameW = max(nameW, len(n))
		compW = max(compW, lipgloss.Width(d.componentCells(d.wts[n])))
	}
	useW := 0
	if d.width >= 130 {
		useW = 16
	}
	compW = min(compW, max(20, d.width-nameW-66-useW))
	rows = append(rows, sDim.Render(fmt.Sprintf("  %-*s  %-*s  %-9s  %-6s  %-14s  %-14s  %-*s%s", nameW, "NAME", compW, "COMPONENTS", "GIT", "HTTP", "RELOAD", "QUEUES", useW, "CPU  MEMORY"[:min(11, useW)], "ADDRESS")))
	if len(d.names) == 0 {
		rows = append(rows, "", "  "+sDim.Render("No worktrees are up. Run ")+sKey.Render("flashpoint up")+sDim.Render(" in a worktree and it appears here."))
	}
	for i, n := range d.names {
		w := d.wts[n]
		mark := "  "
		name := fmt.Sprintf("%-*s", nameW, n)
		if i == d.sel {
			mark = lipgloss.NewStyle().Foreground(amber).Render("▸ ")
			name = sKey.Render(name)
		}
		ready := "-"
		if c, ok := lastReload(w.status); ok {
			ready = event.Seconds(c.LastReady) + ", " + event.Ago(d.now.Sub(c.Since))
		}
		row := mark + name + "  " + pad(ansi.Truncate(d.componentCells(w), compW, "…"), compW) + "  " + pad(gitCell(w.info.Git), 9) + "  " + pad(httpCell(w.status.HTTP), 6) + "  " + pad(ready, 14) + "  " + pad(ansi.Truncate(d.queueCell(n), 14, "…"), 14) + "  " + pad(useCell(w.info, useW), useW) + sLink.Render(strings.TrimPrefix(w.info.URL, "http://"))
		rows = append(rows, ansi.Truncate(row, d.width, "…"))
		if w.info.Problem != "" {
			rows = append(rows, ansi.Truncate(strings.Repeat(" ", nameW+4)+sRed.Render("not running: "+w.info.Problem), d.width, "…"))
		}
		for _, c := range w.status.Components {
			if c.State.Failed() && c.Detail != "" {
				rows = append(rows, ansi.Truncate(strings.Repeat(" ", nameW+4)+sRed.Render(c.Name+": "+c.Detail), d.width, "…"))
			}
		}
	}
	for len(rows) < d.height-2 {
		rows = append(rows, "")
	}
	rows = rows[:max(0, d.height-2)]
	rows = append(rows, sDim.Render(strings.Repeat("─", d.width)), d.hints())
	return strings.Join(rows, "\n")
}

// componentCells is a dot and a name for each component, with its state
// when that is not simply ready.
func (d *dashModel) componentCells(w *wtView) string {
	if len(w.status.Components) == 0 && w.info.Status.State == "suspended" {
		return sDim.Render("suspended")
	}
	var out []string
	for _, c := range w.status.Components {
		st, text := w.log.stateOf(c)
		cell := dot(st) + " " + c.Name
		if c.State != event.Ready {
			cell += " " + st.Render(text)
		}
		out = append(out, cell)
	}
	return strings.Join(out, "  ")
}

func (d *dashModel) hints() string {
	if d.flash != "" {
		return " " + lipgloss.NewStyle().Foreground(amber).Render(d.flash)
	}
	keys := []string{"enter open", "r rebuild", "o browser", "s suspend", "a all logs", "d down", "q detach"}
	for i, k := range keys {
		key, rest, _ := strings.Cut(k, " ")
		keys[i] = sKey.Render(key) + sDim.Render(" "+rest)
	}
	return " " + ansi.Truncate(strings.Join(keys, sDim.Render(" · ")), d.width-1, "")
}

// queueCell is what the worktree runs in a queue, else its place in one: its
// keyword, then how long or #n.
func (d *dashModel) queueCell(name string) string {
	for _, q := range d.queues {
		for _, h := range q.Running {
			if h.Worktree == name {
				return lipgloss.NewStyle().Foreground(amber).Render(q.Key + " " + elapsed(d.now.Sub(h.Since)))
			}
		}
	}
	for _, q := range d.queues {
		for i, h := range q.Waiting {
			if h.Worktree == name {
				return sDim.Render(fmt.Sprintf("%s #%d", q.Key, i+1))
			}
		}
	}
	return "-"
}

// useCell is what everything in a worktree uses together.
func useCell(in daemon.Info, width int) string {
	if width == 0 {
		return ""
	}
	if len(in.Usage) == 0 {
		return "-"
	}
	sum := in.Total()
	return sum.CPUText() + "  " + sum.MemText()
}

// httpCell is the worktree's capture state: "● on", "off", or "-" when
// nothing can record requests.
func httpCell(s event.HTTPState) string {
	switch s {
	case event.HTTPOn:
		return lipgloss.NewStyle().Foreground(amber).Render("● on")
	case event.HTTPOff:
		return sDim.Render("off")
	}
	return "-"
}

// lastReload is the component that last became ready of those flashpoint
// rebuilds.
func lastReload(s event.Status) (last event.Component, ok bool) {
	for _, c := range s.Components {
		if c.Rebuilt && c.State == event.Ready && c.LastReady > 0 && c.Since.After(last.Since) {
			last, ok = c, true
		}
	}
	return last, ok
}

// gitCell is ● and how many files are not committed, ↑ and how many commits
// are not pushed, or ✓.
func gitCell(g *gitstate.State) string {
	if g == nil {
		return "-"
	}
	var out []string
	if g.Changed > 0 {
		out = append(out, lipgloss.NewStyle().Foreground(amber).Render(fmt.Sprintf("●%d", g.Changed)))
	}
	if g.Unpushed > 0 {
		out = append(out, lipgloss.NewStyle().Foreground(pink).Render(fmt.Sprintf("↑%d", g.Unpushed)))
	}
	if len(out) == 0 && !g.Counted {
		return "-" // committed, but no remote has it that we know of
	}
	if len(out) == 0 {
		return sDim.Render("✓")
	}
	return strings.Join(out, " ")
}

// pad pads styled text to n cells.
func pad(s string, n int) string {
	if w := lipgloss.Width(s); w < n {
		return s + strings.Repeat(" ", n-w)
	}
	return s
}

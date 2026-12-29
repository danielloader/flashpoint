package tui

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/danielloader/flashpoint/internal/daemon"
	"github.com/danielloader/flashpoint/internal/event"
	"github.com/danielloader/flashpoint/internal/runner"
)

// DashClient is what the dashboard needs from the daemon.
type DashClient interface {
	Events(ctx context.Context, wt string, n int, follow bool) (<-chan daemon.Event, error)
	List() ([]daemon.Info, error)
	Tests() (daemon.TestQueue, error)
	Reload(name string) error
	RestartWeb(name string) error
	Down(name string, purge bool) error
}

type dashView int

const (
	viewOverview dashView = iota
	viewWorktree
	viewAll
	viewHTTP // the HTTP tab of the worktree d.cur
)

type (
	dashEventsMsg []daemon.Event
	dashListMsg   struct {
		list  []daemon.Info
		tests daemon.TestQueue
	}
	dashClosedMsg struct{}
	dashFlashMsg  string
	dashListTick  struct{}
)

// wtView is one worktree as the dashboard knows it.
type wtView struct {
	name   string
	info   daemon.Info
	status event.Status
	since  time.Time // when the current build started
	ready  time.Time // when it last became ready
	log    *model
}

type dashModel struct {
	width, height int

	client  DashClient
	version string
	open    func(string)
	cancel  func()

	wts   map[string]*wtView
	names []string // sorted
	sel   int
	view  dashView
	cur   string // the worktree shown in viewWorktree
	all   *model // every worktree's lines, labelled

	tests daemon.TestQueue
	http  *httpPane // the HTTP tab, while it is open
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
	d := &dashModel{client: c, version: version, open: open, cancel: cancel, wts: map[string]*wtView{}, now: time.Now(), capture: openCapture}
	d.all = d.newLog(true)
	return d
}

// newLog is a log view whose keys the dashboard handles in part: its
// rebuild and restart keys reach the daemon through the dashboard.
func (d *dashModel) newLog(hasWeb bool) *model {
	m := newModel(d.version, hasWeb, make(chan runner.Control, 64), func() {}, d.open)
	m.attached = true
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
		l, err := d.client.List()
		if err != nil {
			return dashFlashMsg(err.Error())
		}
		q, _ := d.client.Tests()
		return dashListMsg{list: l, tests: q}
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
		for _, in := range msg.list {
			d.ensure(in.Name).info = in
		}
		d.tests = msg.tests
		return d, tea.Tick(2*time.Second, func(time.Time) tea.Msg { return dashListTick{} })
	case dashEventsMsg:
		d.apply(msg)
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
			l.Update(msg)
		}
	}
	return d, nil
}

func (d *dashModel) ensure(name string) *wtView {
	w := d.wts[name]
	if w == nil {
		w = &wtView{name: name, log: d.newLog(false)}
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
			prev := w.status.API
			w.status = *e.Status
			if w.status.API == event.APIBuilding && prev != event.APIBuilding {
				w.since = d.now
			}
			if w.status.API == event.APIReady && prev != event.APIReady && prev != 0 {
				w.ready = d.now
			}
			if hasWeb := w.status.Web != event.WebNone; hasWeb && !w.log.webShown {
				w.log.webShown, w.log.tab = true, tabAll
			}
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
	case "w":
		if w != nil {
			return d.act("restarting "+w.name+"'s web server", func() error { return d.client.RestartWeb(w.name) })
		}
	case "o":
		if w != nil {
			if w.status.WebURL != "" {
				d.open(w.status.WebURL)
			} else if w.status.APIURL != "" {
				d.open(w.status.APIURL)
			}
		}
	case "O":
		if w != nil && w.status.APIURL != "" {
			d.open(w.status.APIURL)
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
	case "4":
		if d.view == viewWorktree {
			d.view = viewHTTP
			return d.openHTTP()
		}
	case "r", "w":
		if d.view != viewWorktree {
			return nil
		}
		name := d.cur
		if s == "r" {
			return d.act("rebuilding "+name, func() error { return d.client.Reload(name) })
		}
		return d.act("restarting "+name+"'s web server", func() error { return d.client.RestartWeb(name) })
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
		if w.info.APIPort > 0 {
			left += sDim.Render(fmt.Sprintf("  api :%d", w.info.APIPort))
		}
		if w.info.WebPort > 0 {
			left += sDim.Render(fmt.Sprintf("  web :%d", w.info.WebPort))
		}
		for _, name := range slices.Sorted(maps.Keys(w.info.Ports)) {
			left += sDim.Render(fmt.Sprintf("  %s :%d", name, w.info.Ports[name]))
		}
		for _, name := range slices.Sorted(maps.Keys(w.info.Addrs)) {
			left += sDim.Render("  " + w.info.Addrs[name])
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
	building, queued, ports := 0, 0, 0
	for _, w := range d.wts {
		switch w.status.API {
		case event.APIBuilding:
			building++
		case event.APIQueued:
			queued++
		}
		if w.info.APIPort > 0 {
			ports++
		}
		if w.info.WebPort > 0 {
			ports++
		}
		ports += len(w.info.Ports)
	}
	head := sBrand.Render("⚡ flashpoint") + sDim.Render(fmt.Sprintf("  %d worktrees · builds %d running, %d queued · tests %d/%d running, %d queued · %d ports",
		len(d.names), building, queued, len(d.tests.Running), d.tests.Slots, len(d.tests.Waiting), ports))
	rows = append(rows, head, sDim.Render(strings.Repeat("─", d.width)))

	nameW := 4
	for _, n := range d.names {
		nameW = max(nameW, len(n))
	}
	cols := fmt.Sprintf("  %-*s  %-16s  %-10s  %-6s  %-14s  %-14s  %s", nameW, "NAME", "API", "WEB", "HTTP", "LAST BUILD", "TESTS", "URL")
	rows = append(rows, sDim.Render(cols))
	if len(d.names) == 0 {
		rows = append(rows, "", "  "+sDim.Render("No worktrees are up. Run ")+sKey.Render("flashpoint up")+sDim.Render(" in a worktree and it appears here."))
	}
	for i, n := range d.names {
		w := d.wts[n]
		mark := "  "
		if i == d.sel {
			mark = lipgloss.NewStyle().Foreground(amber).Render("▸ ")
		}
		apiStyle, apiText := d.apiCell(w)
		webStyle, webText := webState(w.status.Web)
		if w.status.Web == event.WebNone {
			webStyle, webText = sDim, "-"
		}
		build := "-"
		if w.status.LastBuild > 0 {
			build = event.Seconds(w.status.LastBuild)
			if !w.ready.IsZero() {
				build += "  " + ago(d.now.Sub(w.ready))
			}
		}
		url := w.status.WebURL
		if url == "" {
			url = w.status.APIURL
		}
		name := fmt.Sprintf("%-*s", nameW, n)
		if i == d.sel {
			name = sKey.Render(name)
		}
		row := mark + name + "  " + pad(apiStyle.Render("● "+apiText), 16) + "  " + pad(webStyle.Render("● "+webText), 10) + "  " + pad(httpCell(w.status.HTTP), 6) + "  " + pad(build, 14) + "  " + pad(d.testCell(n), 14) + "  " + sLink.Render(url)
		rows = append(rows, ansi.Truncate(row, d.width, "…"))
		if failed(w.status) && w.status.APIDetail != "" {
			rows = append(rows, ansi.Truncate(strings.Repeat(" ", nameW+4)+sRed.Render(w.status.APIDetail), d.width, "…"))
		}
	}
	for len(rows) < d.height-2 {
		rows = append(rows, "")
	}
	rows = rows[:max(0, d.height-2)]
	rows = append(rows, sDim.Render(strings.Repeat("─", d.width)), d.hints())
	return strings.Join(rows, "\n")
}

func (d *dashModel) hints() string {
	if d.flash != "" {
		return " " + lipgloss.NewStyle().Foreground(amber).Render(d.flash)
	}
	keys := []string{"enter open", "r rebuild", "w restart web", "o open in browser", "a all logs", "d down", "q detach"}
	for i, k := range keys {
		key, rest, _ := strings.Cut(k, " ")
		keys[i] = sKey.Render(key) + sDim.Render(" "+rest)
	}
	return " " + ansi.Truncate(strings.Join(keys, sDim.Render(" · ")), d.width-1, "")
}

func (d *dashModel) apiCell(w *wtView) (lipgloss.Style, string) {
	m := model{status: w.status, now: d.now, since: w.since}
	return m.apiState()
}

// testCell is the worktree's place in the test queue: running, queued #n,
// or "-".
func (d *dashModel) testCell(name string) string {
	for _, h := range d.tests.Running {
		if h.Worktree == name {
			return lipgloss.NewStyle().Foreground(amber).Render("running " + elapsed(d.now.Sub(h.Since)))
		}
	}
	for i, h := range d.tests.Waiting {
		if h.Worktree == name {
			return sDim.Render(fmt.Sprintf("queued #%d", i+1))
		}
	}
	return "-"
}

// httpCell is the worktree's capture state: "● on", "off", or "-" without
// a proxy.
func httpCell(s event.HTTPState) string {
	switch s {
	case event.HTTPOn:
		return lipgloss.NewStyle().Foreground(amber).Render("● on")
	case event.HTTPOff:
		return sDim.Render("off")
	}
	return "-"
}

func failed(s event.Status) bool {
	return s.API == event.APIBuildFailed || s.API == event.APICrashed || (s.API == event.APIOffline && s.APIDetail != "")
}

// pad pads styled text to n cells.
func pad(s string, n int) string {
	if w := lipgloss.Width(s); w < n {
		return s + strings.Repeat(" ", n-w)
	}
	return s
}

func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	}
	return fmt.Sprintf("%dh ago", int(d.Hours()))
}

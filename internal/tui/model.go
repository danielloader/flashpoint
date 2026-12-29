// Package tui is the dashboard: every worktree the daemon runs, and for each
// its components' logs, their states and its captured requests.
package tui

import (
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/danielloader/flashpoint/internal/event"
)

// tabAll shows every line; any other tab is a component's name.
const tabAll = ""

const (
	maxLines  = 20000
	wheelStep = 3
)

type entry struct {
	event.Line
	text  string // sanitised, colours kept
	lower string // plain lower-case text, for the filter
}

func (e entry) in(tab string) bool { return tab == tabAll || string(e.Source) == tab }

type (
	linesMsg  []event.Line
	statusMsg event.Status
	tickMsg   time.Time
)

type zone struct {
	x0, x1 int
	tab    string
	url    string
}

// model is a view of logs: one worktree's, or every worktree's. The
// dashboard handles the keys that leave it.
type model struct {
	width, height int

	tab    string
	lines  []entry
	offset map[string]int // entries scrolled up from the bottom, by tab; 0 follows

	filter    string
	filtering bool
	input     string

	status  event.Status
	since   map[string]time.Time // when each component's build started
	help    bool
	mouse   bool
	version string
	now     time.Time
	url     string // the worktree's own page

	open func(url string)

	tabZones  []zone
	linkZones []zone
}

func newModel(version string, open func(string)) *model {
	return &model{version: version, mouse: true, open: open, now: time.Now(), offset: map[string]int{}, since: map[string]time.Time{}}
}

// tabs are the tabs in order: all, then each component.
func (m *model) tabs() []string {
	out := []string{tabAll}
	for _, c := range m.status.Components {
		out = append(out, c.Name)
	}
	return out
}

// component is the one whose tab is shown, if any.
func (m *model) component() (event.Component, bool) {
	for _, c := range m.status.Components {
		if c.Name == m.tab {
			return c, true
		}
	}
	return event.Component{}, false
}

func (m *model) setStatus(st event.Status) {
	was := map[string]event.State{}
	for _, c := range m.status.Components {
		was[c.Name] = c.State
	}
	m.status = st
	for _, c := range st.Components {
		if c.State == event.Building && was[c.Name] != event.Building {
			m.since[c.Name] = time.Now()
		}
	}
}

func (m *model) Init() tea.Cmd { return nil }

func tick() tea.Cmd {
	return tea.Tick(100*time.Millisecond, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case linesMsg:
		m.add(msg)
	case statusMsg:
		m.setStatus(event.Status(msg))
	case tickMsg:
		m.now = time.Time(msg)
	case tea.KeyPressMsg:
		m.key(msg)
	case tea.MouseClickMsg:
		m.click(msg.Mouse())
	case tea.MouseWheelMsg:
		switch msg.Mouse().Button {
		case tea.MouseWheelUp:
			m.scroll(wheelStep)
		case tea.MouseWheelDown:
			m.scroll(-wheelStep)
		}
	}
	return m, nil
}

func (m *model) add(ls []event.Line) {
	for _, l := range ls {
		if l.Kind == event.Marker {
			continue
		}
		text := sanitize(l.Text)
		e := entry{Line: l, text: text, lower: strings.ToLower(ansi.Strip(text))}
		m.lines = append(m.lines, e)
		// Hold the view still for a reader scrolled up.
		for t := range m.offset {
			if m.offset[t] > 0 && e.in(t) && m.matches(e) {
				m.offset[t]++
			}
		}
	}
	if len(m.lines) > maxLines+maxLines/4 {
		m.lines = append([]entry(nil), m.lines[len(m.lines)-maxLines:]...)
	}
}

func (m *model) matches(e entry) bool {
	return m.filter == "" || strings.Contains(e.lower, strings.ToLower(m.filter))
}

// visible is the current tab's lines after the filter.
func (m *model) visible() []entry {
	var out []entry
	for _, e := range m.lines {
		if e.in(m.tab) && m.matches(e) {
			out = append(out, e)
		}
	}
	return out
}

func (m *model) logHeight() int { return max(1, m.height-3) }

func (m *model) scroll(n int) {
	o := m.offset[m.tab] + n
	o = min(o, max(0, len(m.visible())-1))
	m.offset[m.tab] = max(0, o)
}

func (m *model) key(k tea.KeyPressMsg) {
	s := k.String()
	if m.filtering {
		switch s {
		case "enter":
			m.filtering = false
		case "esc":
			m.filtering, m.filter, m.input = false, "", ""
		case "backspace":
			if r := []rune(m.input); len(r) > 0 {
				m.input = string(r[:len(r)-1])
			}
			m.filter = m.input
		default:
			if k.Text != "" {
				m.input += k.Text
				m.filter = m.input
			}
		}
		m.offset[m.tab] = 0
		return
	}
	if m.help {
		m.help = false
		return
	}
	tabs := m.tabs()
	at := max(0, slices.Index(tabs, m.tab))
	if len(s) == 1 && s[0] >= '1' && s[0] <= '9' {
		if i := int(s[0] - '1'); i < len(tabs) {
			m.tab = tabs[i]
		}
		return
	}
	switch s {
	case "?":
		m.help = true
	case "tab", "right", "l":
		m.tab = tabs[(at+1)%len(tabs)]
	case "shift+tab", "left", "h":
		m.tab = tabs[(at+len(tabs)-1)%len(tabs)]
	case "up", "k":
		m.scroll(1)
	case "down", "j":
		m.scroll(-1)
	case "pgup", "ctrl+u", "b":
		m.scroll(m.logHeight() - 1)
	case "pgdown", "ctrl+d", "space":
		m.scroll(-(m.logHeight() - 1))
	case "home", "g":
		m.scroll(len(m.lines))
	case "end", "G", "f":
		m.offset[m.tab] = 0
	case "/":
		m.filtering, m.input = true, m.filter
	case "esc":
		m.filter = ""
	case "c":
		m.clear()
	case "o":
		if c, ok := m.component(); ok && c.URL != "" {
			m.open(c.URL)
		} else if m.url != "" {
			m.open(m.url)
		}
	case "e":
		m.jumpToError()
	case "m":
		m.mouse = !m.mouse
	}
}

func (m *model) clear() {
	kept := m.lines[:0]
	for _, e := range m.lines {
		if !e.in(m.tab) {
			kept = append(kept, e)
		}
	}
	m.lines = kept
	clear(m.offset)
}

// failed is the component to look at: the one shown if it failed, else the
// first that did.
func (m *model) failed() (event.Component, bool) {
	if c, ok := m.component(); ok && c.State.Failed() && c.Detail != "" {
		return c, true
	}
	for _, c := range m.status.Components {
		if c.State.Failed() && c.Detail != "" {
			return c, true
		}
	}
	return event.Component{}, false
}

// jumpToError shows the failed component's tab from the first line of its
// last failed build's output.
func (m *model) jumpToError() {
	c, ok := m.failed()
	if !ok || c.ErrorSeq == 0 {
		return
	}
	m.tab, m.filter = c.Name, ""
	vis := m.visible()
	for i, e := range vis {
		if e.Seq == c.ErrorSeq {
			bottom := min(len(vis)-1, i+m.logHeight()-1)
			m.offset[m.tab] = len(vis) - 1 - bottom
			return
		}
	}
}

func (m *model) click(ms tea.Mouse) {
	if ms.Button != tea.MouseLeft {
		return
	}
	if ms.Y == 0 {
		for _, z := range m.tabZones {
			if ms.X >= z.x0 && ms.X < z.x1 {
				m.tab = z.tab
			}
		}
		return
	}
	if ms.Y == m.height-2 {
		for _, z := range m.linkZones {
			if ms.X >= z.x0 && ms.X < z.x1 {
				m.open(z.url)
			}
		}
	}
}

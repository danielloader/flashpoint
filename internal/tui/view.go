package tui

import (
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/danielloader/flashpoint/internal/event"
)

var (
	amber = lipgloss.Color("#E3A008")
	green = lipgloss.Color("#3FB950")
	red   = lipgloss.Color("#F85149")
	cyan  = lipgloss.Color("#58A6FF")
	pink  = lipgloss.Color("#D2A8FF")
	grey  = lipgloss.Color("#8B949E")

	sDim    = lipgloss.NewStyle().Foreground(grey)
	sRed    = lipgloss.NewStyle().Foreground(red)
	sBrand  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#0D1117")).Background(amber).Padding(0, 1)
	sTab    = lipgloss.NewStyle().Padding(0, 1).Foreground(grey)
	sTabOn  = lipgloss.NewStyle().Padding(0, 1).Bold(true).Foreground(lipgloss.Color("#0D1117")).Background(cyan)
	sLink   = lipgloss.NewStyle().Underline(true)
	sKey    = lipgloss.NewStyle().Bold(true)
	sBorder = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(grey).Padding(1, 3)
)

// palette colours components by their place in the config.
var palette = []lipgloss.Style{
	lipgloss.NewStyle().Foreground(cyan),
	lipgloss.NewStyle().Foreground(pink),
	lipgloss.NewStyle().Foreground(lipgloss.Color("#FFA657")),
	lipgloss.NewStyle().Foreground(lipgloss.Color("#7EE787")),
	lipgloss.NewStyle().Foreground(lipgloss.Color("#79C0FF")),
}

func (m *model) srcStyle(s event.Source) lipgloss.Style {
	for i, c := range m.status.Components {
		if c.Name == string(s) {
			return palette[i%len(palette)]
		}
	}
	return sDim
}

func (m *model) View() tea.View { return tea.NewView(m.render()) }

func (m *model) render() string {
	if m.width == 0 || m.height == 0 {
		return ""
	}
	rows := make([]string, 0, m.height)
	rows = append(rows, m.header())
	body := m.logRows()
	if m.help {
		body = m.helpRows()
	}
	rows = append(rows, body...)
	rows = append(rows, m.statusRow(), m.hintRow())
	return strings.Join(rows, "\n")
}

func (m *model) header() string {
	brand := sBrand.Render("⚡ flashpoint")
	x := lipgloss.Width(brand) + 1
	parts := []string{brand, ""}
	m.tabZones = m.tabZones[:0]
	for i, t := range m.tabs() {
		label := fmt.Sprintf("%d %s", i+1, t)
		if t == tabAll {
			label = fmt.Sprintf("%d all", i+1)
		}
		st := sTab
		if t == m.tab {
			st = sTabOn
		}
		r := st.Render(label)
		w := lipgloss.Width(r)
		m.tabZones = append(m.tabZones, zone{x0: x, x1: x + w, tab: t})
		parts = append(parts, r)
		x += w + 1
	}
	left := strings.Join(parts, " ")
	right := sDim.Render(m.version + "  ? help ")
	return fill(left, right, m.width)
}

// logRows renders the bottom of the current tab's lines, wrapped, from the
// scroll offset up.
func (m *model) logRows() []string {
	h := m.logHeight()
	vis := m.visible()
	end := len(vis) - m.offset[m.tab]
	var rows []string
	for i := end - 1; i >= 0 && len(rows) < h; i-- {
		wrapped := m.renderEntry(vis[i])
		rows = append(wrapped, rows...)
	}
	if len(rows) > h {
		rows = rows[len(rows)-h:]
	}
	if len(vis) == 0 {
		msg := "waiting for output…"
		if m.filter != "" {
			msg = fmt.Sprintf("no lines match %q", m.filter)
		}
		rows = []string{sDim.Render("  " + msg)}
	}
	for len(rows) < h {
		rows = append(rows, "")
	}
	return rows
}

func (m *model) renderEntry(e entry) []string {
	prefix := ""
	if m.tab == tabAll {
		label := string(e.Source)
		if e.Source == event.System {
			label = "fp"
		}
		prefix = m.srcStyle(e.Source).Render(fmt.Sprintf("%-*s", m.labelWidth(), label)) + sDim.Render(" │ ")
	}
	text := e.text
	switch e.Kind {
	case event.Info:
		text = m.srcStyle(e.Source).Render("▸ ") + text
	case event.Error:
		text = sRed.Render("▸ " + ansi.Strip(text))
	case event.Diagnostic:
		text = sRed.Render(ansi.Strip(text))
	}
	pw := lipgloss.Width(prefix)
	width := max(10, m.width-pw)
	lines := strings.Split(ansi.Hardwrap(text, width, true), "\n")
	indent := strings.Repeat(" ", pw)
	for i, l := range lines {
		if i == 0 {
			lines[i] = prefix + l
		} else {
			lines[i] = indent + l
		}
	}
	return lines
}

func dot(c lipgloss.Style) string { return c.Render("●") }

// labelWidth aligns the labels of the tab with every component's lines.
func (m *model) labelWidth() int {
	w := 3
	for _, c := range m.status.Components {
		w = max(w, len(c.Name))
	}
	return w
}

func (m *model) statusRow() string {
	m.linkZones = m.linkZones[:0]
	var b strings.Builder
	x := 0
	put := func(s string) {
		b.WriteString(s)
		x += lipgloss.Width(s)
	}
	link := func(url string) {
		text := strings.TrimPrefix(url, "http://")
		m.linkZones = append(m.linkZones, zone{x0: x, x1: x + len(text), url: url})
		put(sLink.Hyperlink(url).Render(text))
	}
	put(" ")
	if c, ok := m.component(); ok {
		st, text := m.stateOf(c)
		put(dot(st) + " " + c.Name + " " + st.Render(text) + "  ")
		if c.URL != "" {
			link(c.URL)
		}
		switch {
		case c.State == event.Building && c.Serving:
			put(sDim.Render("  the last build still runs"))
		case c.LastReady > 0 && c.State == event.Ready && c.Rebuilt:
			put(sDim.Render("  rebuilt in " + event.Seconds(c.LastReady)))
		}
	} else {
		for i, c := range m.status.Components {
			if i > 0 {
				put(sDim.Render("  │  "))
			}
			st, text := m.stateOf(c)
			put(dot(st) + " " + c.Name + " " + st.Render(text))
		}
	}

	var right string
	if o := m.offset[m.tab]; o > 0 {
		right = sDim.Render(fmt.Sprintf("↑ %d more  G follow ", o))
	} else {
		right = sDim.Render("following ")
	}
	if m.filter != "" && !m.filtering {
		right = lipgloss.NewStyle().Foreground(amber).Render("filter: "+m.filter) + "  " + right
	}
	return fill(b.String(), right, m.width)
}

func (m *model) stateOf(c event.Component) (lipgloss.Style, string) {
	text := c.State.String()
	if c.State == event.Building {
		text += " " + elapsed(m.now.Sub(m.since[c.Name]))
	}
	return stateStyle(c.State), text
}

func stateStyle(s event.State) lipgloss.Style {
	switch {
	case s == event.Ready:
		return lipgloss.NewStyle().Foreground(green)
	case s.Failed():
		return lipgloss.NewStyle().Foreground(red)
	}
	return lipgloss.NewStyle().Foreground(amber)
}

func elapsed(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}

func (m *model) hintRow() string {
	if m.filtering {
		return " " + sKey.Render("/") + " " + m.input + "█" + sDim.Render("   enter keep · esc clear")
	}
	if c, ok := m.failed(); ok {
		hint := ""
		if c.ErrorSeq != 0 && c.State == event.BuildFailed {
			hint = "  e jump to error"
		}
		room := m.width - lipgloss.Width(hint) - 4
		return " " + sRed.Render("✗ "+ansi.Truncate(c.Name+": "+c.Detail, max(10, room), "…")) + sDim.Render(hint)
	}
	keys := []string{"esc back", "tab switch", "r rebuild", "H http", "o open", "/ filter", "[ ] worktree", "? help", "q detach"}
	for i, k := range keys {
		key, rest, _ := strings.Cut(k, " ")
		keys[i] = sKey.Render(key) + sDim.Render(" "+rest)
	}
	return " " + ansi.Truncate(strings.Join(keys, sDim.Render("  ·  ")), m.width-1, "")
}

func (m *model) helpRows() []string {
	keys := [][2]string{
		{"esc", "back to every worktree"},
		{"[  ]", "previous and next worktree"},
		{"1-9 / tab", "everything, then each component's log (or click a tab)"},
		{"H", "HTTP: this worktree's captured requests"},
		{"↑ ↓  pgup pgdn", "scroll (or the mouse wheel)"},
		{"g  G", "top; bottom and follow"},
		{"/", "filter lines; esc clears"},
		{"c", "clear this tab"},
		{"e", "jump to the last build error"},
		{"r", "rebuild and restart this tab's component, or all of them"},
		{"o", "open this tab's component, or the worktree's page"},
		{"m", "mouse capture on/off (off lets the terminal select text)"},
		{"q  ctrl+c", "detach; the stacks keep running"},
	}
	var b strings.Builder
	b.WriteString(sKey.Render("flashpoint "+m.version) + "\n\n")
	for _, k := range keys {
		b.WriteString(fmt.Sprintf("%s  %s\n", sKey.Render(fmt.Sprintf("%-15s", k[0])), sDim.Render(k[1])))
	}
	b.WriteString("\n\n" + sDim.Render("any key closes this"))
	box := sBorder.Render(b.String())
	placed := lipgloss.Place(m.width, m.logHeight(), lipgloss.Center, lipgloss.Center, box)
	return strings.Split(placed, "\n")
}

// fill puts right at the right edge of a width-wide row.
func fill(left, right string, width int) string {
	gap := width - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		return ansi.Truncate(left, width, "")
	}
	return left + strings.Repeat(" ", gap) + right
}

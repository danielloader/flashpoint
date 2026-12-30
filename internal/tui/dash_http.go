package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/danielloader/flashpoint/internal/capture"
	"github.com/danielloader/flashpoint/internal/runner"
)

// The HTTP tab shows a worktree's captured exchanges, live, read from its
// control socket as `flashpoint http` reads them.

// capturer is what the tab needs from a worktree's capture.
type capturer interface {
	Status() (capture.Status, error)
	Set(on bool, names ...string) (capture.Status, error)
	Follow(ctx context.Context, n int) (<-chan capture.Exchange, error)
}

// openCapture reaches the capture of the worktree at root.
func openCapture(root string) (capturer, error) {
	c, err := runner.Client(root)
	if err != nil {
		return nil, err
	}
	return capture.Client{HTTP: c}, nil
}

// httpKept is how many exchanges the tab holds, as the recorder keeps 500.
const httpKept = 500

type httpPane struct {
	wt     string
	cap    capturer
	cancel context.CancelFunc
	ch     <-chan capture.Exchange

	ex     []capture.Exchange
	status capture.Status
	err    string

	sel    int  // index into visible(); -1 follows the newest
	failed bool // only 4xx, 5xx and gateway errors
	detail bool
	shown  capture.Exchange // the one in detail, whatever arrives meanwhile
	scroll int              // lines scrolled in the detail
}

type (
	httpOpenedMsg struct {
		wt     string
		cap    capturer
		ch     <-chan capture.Exchange
		cancel context.CancelFunc
		status capture.Status
		err    error
	}
	httpBatchMsg struct {
		ch <-chan capture.Exchange
		ex []capture.Exchange
		ok bool // false once the stream ended
	}
	httpStatusMsg struct {
		wt     string
		status capture.Status
		err    error
		asked  bool // by the key, so worth a word
	}
)

func failedExchange(e capture.Exchange) bool {
	return e.Status >= 400 || e.Error != "" || e.Status == 0
}

func (h *httpPane) visible() []capture.Exchange {
	if !h.failed {
		return h.ex
	}
	var out []capture.Exchange
	for _, e := range h.ex {
		if failedExchange(e) {
			out = append(out, e)
		}
	}
	return out
}

func (h *httpPane) selected() (capture.Exchange, bool) {
	vis := h.visible()
	if len(vis) == 0 {
		return capture.Exchange{}, false
	}
	i := h.sel
	if i < 0 || i >= len(vis) {
		i = len(vis) - 1
	}
	return vis[i], true
}

func (h *httpPane) close() {
	if h != nil && h.cancel != nil {
		h.cancel()
	}
}

// openHTTP starts the tab for the worktree shown.
func (d *dashModel) openHTTP() tea.Cmd {
	w := d.wts[d.cur]
	if w == nil {
		return nil
	}
	d.http.close()
	d.http = &httpPane{wt: w.name, sel: -1}
	wt, root, open := w.name, w.info.Root, d.capture
	return func() tea.Msg {
		c, err := open(root)
		if err != nil {
			return httpOpenedMsg{wt: wt, err: err}
		}
		st, err := c.Status()
		if err != nil {
			return httpOpenedMsg{wt: wt, err: err}
		}
		ctx, cancel := context.WithCancel(context.Background())
		ch, err := c.Follow(ctx, httpKept)
		if err != nil {
			cancel()
			return httpOpenedMsg{wt: wt, err: err}
		}
		return httpOpenedMsg{wt: wt, cap: c, ch: ch, cancel: cancel, status: st}
	}
}

// nextBatch waits for the stream's next exchanges, taking all that are
// ready at once.
func nextBatch(ch <-chan capture.Exchange) tea.Cmd {
	return func() tea.Msg {
		e, ok := <-ch
		if !ok {
			return httpBatchMsg{ch: ch}
		}
		batch := []capture.Exchange{e}
		for len(batch) < 200 {
			select {
			case e, ok := <-ch:
				if !ok {
					return httpBatchMsg{ch: ch, ex: batch}
				}
				batch = append(batch, e)
			default:
				return httpBatchMsg{ch: ch, ex: batch, ok: true}
			}
		}
		return httpBatchMsg{ch: ch, ex: batch, ok: true}
	}
}

func (d *dashModel) httpUpdate(msg tea.Msg) tea.Cmd {
	h := d.http
	switch msg := msg.(type) {
	case httpOpenedMsg:
		if h == nil || msg.wt != h.wt {
			if msg.cancel != nil {
				msg.cancel()
			}
			return nil
		}
		if msg.err != nil {
			h.err = msg.err.Error()
			if errors.Is(msg.err, capture.ErrNoGateway) {
				h.err = capture.ErrNoGateway.Error()
			}
			return nil
		}
		h.cap, h.ch, h.cancel, h.status = msg.cap, msg.ch, msg.cancel, msg.status
		return nextBatch(h.ch)
	case httpBatchMsg:
		if h == nil || msg.ch != h.ch {
			return nil
		}
		h.ex = append(h.ex, msg.ex...)
		if len(h.ex) > httpKept {
			h.ex = append([]capture.Exchange(nil), h.ex[len(h.ex)-httpKept:]...)
		}
		h.status.Kept = len(h.ex)
		if !msg.ok {
			h.err = "the worktree's control socket closed; reopen the tab with H"
			return nil
		}
		return nextBatch(h.ch)
	case httpStatusMsg:
		if h == nil || msg.wt != h.wt {
			return nil
		}
		if msg.err != nil {
			d.flash = msg.err.Error()
			return nil
		}
		h.status = msg.status
		if !msg.asked {
			return nil
		}
		d.flash = "http capture " + map[bool]string{true: "on", false: "off"}[len(msg.status.On) > 0] + " for " + msg.wt
	}
	return nil
}

// httpKey handles a key in the HTTP tab.
func (d *dashModel) httpKey(s string) tea.Cmd {
	h := d.http
	vis := h.visible()
	cur := h.sel
	if cur < 0 || cur >= len(vis) {
		cur = len(vis) - 1
	}
	switch s {
	case "q":
		return d.quit()
	case "esc":
		if h.detail {
			h.detail, h.scroll = false, 0
			return nil
		}
		d.closeHTTP()
		d.view = viewOverview
	case "H":
		d.closeHTTP()
		d.view = viewWorktree
	case "[", "]":
		d.switchWorktree(s)
		return d.openHTTP()
	case "up", "k":
		if h.detail {
			h.scroll = max(0, h.scroll-1)
		} else if cur > 0 {
			h.sel = cur - 1
		}
	case "down", "j":
		if h.detail {
			h.scroll++
		} else if cur < len(vis)-1 {
			h.sel = cur + 1
		} else {
			h.sel = -1
		}
	case "pgup", "b":
		if h.detail {
			h.scroll = max(0, h.scroll-(d.height-4))
		} else {
			h.sel = max(0, cur-(d.height-5))
		}
	case "pgdown", "space":
		if h.detail {
			h.scroll += d.height - 4
		} else if cur+(d.height-5) >= len(vis)-1 {
			h.sel = -1
		} else {
			h.sel = cur + (d.height - 5)
		}
	case "g", "home":
		h.sel, h.scroll = 0, 0
	case "G", "end":
		h.sel = -1
	case "enter":
		if e, ok := h.selected(); ok && !h.detail {
			h.shown, h.detail, h.scroll = e, true, 0
		}
	case "f":
		h.failed, h.sel, h.detail = !h.failed, -1, false
	case "c":
		if h.cap == nil {
			return nil
		}
		c, wt := h.cap, h.wt
		return func() tea.Msg {
			// As it is now, not as last shown: an agent may have switched it.
			st, err := c.Status()
			if err == nil {
				st, err = c.Set(len(st.On) == 0)
			}
			return httpStatusMsg{wt: wt, status: st, err: err, asked: true}
		}
	}
	return nil
}

// check asks for the capture state again.
func (h *httpPane) check() tea.Cmd {
	if h == nil || h.cap == nil {
		return nil
	}
	c, wt := h.cap, h.wt
	return func() tea.Msg {
		st, err := c.Status()
		return httpStatusMsg{wt: wt, status: st, err: err}
	}
}

func (d *dashModel) closeHTTP() {
	d.http.close()
	d.http = nil
}

// renderHTTP is the tab: a header, then the list or one exchange.
func (d *dashModel) renderHTTP() string {
	h := d.http
	rows := []string{d.crumb()}
	state := sDim.Render("capture off")
	if len(h.status.On) > 0 {
		state = lipgloss.NewStyle().Foreground(amber).Bold(true).Render("● capture on for " + strings.Join(h.status.On, ", "))
	}
	vis := h.visible()
	filter := ""
	if h.failed {
		filter = sDim.Render(" · failed only")
	}
	rows = append(rows, " "+sTabOn.Render("HTTP")+"  "+state+sDim.Render(fmt.Sprintf("  %d shown of %d kept", len(vis), len(h.ex)))+filter)
	body := max(0, d.height-3)
	switch {
	case h.err != "":
		rows = append(rows, "", "  "+sRed.Render(h.err))
	case h.detail:
		lines := strings.Split(strings.TrimRight(capture.Detail(h.shown), "\n"), "\n")
		h.scroll = min(h.scroll, max(0, len(lines)-body))
		for _, l := range lines[h.scroll:min(len(lines), h.scroll+body)] {
			rows = append(rows, ansi.Truncate(" "+l, d.width, "…"))
		}
	case len(vis) == 0:
		msg := "Nothing recorded yet. Requests are recorded while capture is on: press c, or run flashpoint http on."
		if len(h.status.On) > 0 {
			msg = "Capture is on; requests appear here as they happen."
		}
		if h.failed {
			msg = "No failed requests (4xx, 5xx or gateway errors) among those kept. f shows them all."
		}
		rows = append(rows, "", "  "+sDim.Render(msg))
	default:
		cur := h.sel
		if cur < 0 || cur >= len(vis) {
			cur = len(vis) - 1
		}
		start := max(0, min(cur-body/2, len(vis)-body))
		for i := start; i < min(len(vis), start+body); i++ {
			line := capture.Line(vis[i])
			style := lipgloss.NewStyle()
			if failedExchange(vis[i]) {
				style = sRed
			}
			mark := "  "
			if i == cur {
				mark = lipgloss.NewStyle().Foreground(amber).Render("▸ ")
				style = style.Bold(true)
			}
			rows = append(rows, ansi.Truncate(mark+style.Render(line), d.width, "…"))
		}
	}
	for len(rows) < d.height-1 {
		rows = append(rows, "")
	}
	rows = rows[:max(0, d.height-1)]
	keys := []string{"↑↓ select", "enter detail", "c capture on/off", "f failed only", "H logs", "[ ] worktree", "esc back", "q detach"}
	if h.detail {
		keys = []string{"↑↓ scroll", "esc list", "c capture on/off", "q detach"}
	}
	for i, k := range keys {
		key, rest, _ := strings.Cut(k, " ")
		keys[i] = sKey.Render(key) + sDim.Render(" "+rest)
	}
	rows = append(rows, " "+ansi.Truncate(strings.Join(keys, sDim.Render(" · ")), d.width-1, ""))
	return strings.Join(rows, "\n")
}

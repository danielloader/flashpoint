package tui

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/danielloader/flashpoint/internal/event"
)

// stack is a status with an api that flashpoint rebuilds and a web server
// that it does not.
func stack(api event.State, detail string) event.Status {
	return event.Status{Components: []event.Component{
		{Name: "api", State: api, Detail: detail, Rebuilt: true, URL: "http://api.alpha.localhost"},
		{Name: "web", State: event.Ready, URL: "http://web.alpha.localhost"},
	}}
}

func testModel() (*model, *[]string) {
	var opened []string
	m := newModel("v0.1.0", func(u string) { opened = append(opened, u) })
	m.url = "http://alpha.localhost"
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 20})
	m.Update(statusMsg(stack(event.Ready, "")))
	return m, &opened
}

var seq uint64

func line(src event.Source, kind event.Kind, text string) event.Line {
	seq++
	return event.Line{Seq: seq, Source: src, Kind: kind, Text: text}
}

func press(m *model, keys ...string) {
	for _, k := range keys {
		var msg tea.KeyPressMsg
		switch k {
		case "enter":
			msg = tea.KeyPressMsg{Code: tea.KeyEnter}
		case "esc":
			msg = tea.KeyPressMsg{Code: tea.KeyEscape}
		default:
			r := []rune(k)[0]
			msg = tea.KeyPressMsg{Code: r, Text: k}
		}
		m.Update(msg)
	}
}

func screen(m *model) string { return ansi.Strip(m.render()) }

func TestTabsFilterTheirSource(t *testing.T) {
	m, _ := testModel()
	m.Update(linesMsg{line("api", event.Output, "api says hi"), line("web", event.Output, "vite says hi")})
	if s := screen(m); !strings.Contains(s, "api │ api says hi") || !strings.Contains(s, "web │ vite says hi") {
		t.Fatalf("All tab:\n%s", s)
	}
	press(m, "2")
	if s := screen(m); !strings.Contains(s, "api says hi") || strings.Contains(s, "vite says hi") {
		t.Fatalf("API tab:\n%s", s)
	}
	press(m, "3")
	if s := screen(m); strings.Contains(s, "api says hi") || !strings.Contains(s, "vite says hi") {
		t.Fatalf("Web tab:\n%s", s)
	}
}

func TestFilter(t *testing.T) {
	m, _ := testModel()
	m.Update(linesMsg{line("api", event.Output, "GET /users 200"), line("api", event.Output, "GET /orders 500")})
	press(m, "/", "o", "r", "d", "enter")
	s := screen(m)
	if strings.Contains(s, "/users") || !strings.Contains(s, "/orders") || !strings.Contains(s, "filter: ord") {
		t.Fatalf("filtered:\n%s", s)
	}
	press(m, "esc")
	if !strings.Contains(screen(m), "/users") {
		t.Fatal("esc should clear the filter")
	}
}

func TestScrolledViewStaysPut(t *testing.T) {
	m, _ := testModel()
	for i := range 100 {
		m.Update(linesMsg{line("api", event.Output, "line "+string(rune('a'+i%26)))})
	}
	press(m, "k", "k", "k")
	before := screen(m)
	m.Update(linesMsg{line("api", event.Output, "new line")})
	if after := screen(m); strings.Contains(after, "new line") || logArea(after) != logArea(before) {
		t.Fatal("a reader scrolled up should not be moved by new lines")
	}
	press(m, "G")
	if !strings.Contains(screen(m), "new line") {
		t.Fatal("G should follow again")
	}
}

func logArea(s string) string {
	rows := strings.Split(s, "\n")
	return strings.Join(rows[1:len(rows)-2], "\n")
}

func TestClear(t *testing.T) {
	m, _ := testModel()
	m.Update(linesMsg{line("api", event.Output, "api line"), line("web", event.Output, "web line")})
	press(m, "2", "c", "1")
	if s := screen(m); strings.Contains(s, "api line") || !strings.Contains(s, "web line") {
		t.Fatalf("after clearing API:\n%s", s)
	}
}

func TestBuildFailureAndJump(t *testing.T) {
	m, _ := testModel()
	m.Update(linesMsg{line("api", event.Output, "serving")})
	errLine := line("api", event.Diagnostic, "./main.go:12:2: undefined: foo")
	m.Update(linesMsg{errLine})
	for range 40 {
		m.Update(linesMsg{line("web", event.Output, "web noise")})
	}
	st := stack(event.BuildFailed, "./main.go:12:2: undefined: foo")
	st.Components[0].ErrorSeq = errLine.Seq
	m.Update(statusMsg(st))
	s := screen(m)
	if !strings.Contains(s, "api build failed") || !strings.Contains(s, "✗ api: ./main.go:12:2: undefined: foo") || !strings.Contains(s, "e jump to error") {
		t.Fatalf("status:\n%s", s)
	}
	press(m, "e")
	if m.tab != "api" || !strings.Contains(screen(m), "undefined: foo") {
		t.Fatalf("jump:\n%s", screen(m))
	}
}

// o opens what the tab shows: the worktree's page, or the component.
func TestOpenFollowsTheTab(t *testing.T) {
	m, opened := testModel()
	press(m, "o", "3", "o")
	if want := []string{"http://alpha.localhost", "http://web.alpha.localhost"}; !slices.Equal(*opened, want) {
		t.Fatalf("opened %q, want %q", *opened, want)
	}
}

func TestClickTabAndLink(t *testing.T) {
	m, opened := testModel()
	m.render()
	api := m.tabZones[1]
	m.Update(tea.MouseClickMsg{X: api.x0 + 1, Y: 0, Button: tea.MouseLeft})
	if m.tab != "api" {
		t.Fatalf("tab = %v", m.tab)
	}
	m.render()
	link := m.linkZones[0]
	m.Update(tea.MouseClickMsg{X: link.x0, Y: m.height - 2, Button: tea.MouseLeft})
	if len(*opened) != 1 || (*opened)[0] != "http://api.alpha.localhost" {
		t.Fatalf("opened %v", *opened)
	}
}

func TestStatusLinksAreHyperlinks(t *testing.T) {
	m, _ := testModel()
	st := stack(event.Ready, "")
	c := &st.Components[0]
	c.LastBuild, c.LastReload, c.Since = 1400*time.Millisecond, 80*time.Millisecond, time.Now()
	m.Update(statusMsg(st))
	press(m, "2")
	out := m.render()
	if !strings.Contains(out, "\x1b]8;;http://api.alpha.localhost") {
		t.Fatal("no OSC 8 link to the component")
	}
	if !strings.Contains(ansi.Strip(out), "build 1.4s · reload 80ms · just now") {
		t.Fatal("no rebuild time")
	}
}

func TestSanitize(t *testing.T) {
	cases := map[string]string{
		"\x1b[32mgreen\x1b[0m": "\x1b[32mgreen\x1b[0m",
		"\x1b[2J\x1b[Hcleared": "cleared",
		"50%\r100%":            "100%",
		"a\tb":                 "a    b",
		"\x1b]0;title\x07text": "text",
		"bell\x07":             "bell",
	}
	for in, want := range cases {
		if got := sanitize(in); got != want {
			t.Errorf("sanitize(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestDemoFrame renders a representative screen. With FLASHPOINT_FRAME set
// it writes the frame there, which is how docs/demo.png is made.
func TestDemoFrame(t *testing.T) {
	m := newModel("v0.6.0", func(string) {})
	m.Update(tea.WindowSizeMsg{Width: 110, Height: 28})
	add := func(src event.Source, kind event.Kind, text string) { m.Update(linesMsg{line(src, kind, text)}) }
	add("web", event.Output, "> vite")
	add("api", event.Output, "2026/10/02 15:02:32 listening on 127.0.0.1:41001")
	add("api", event.Info, "ready in 1.4s (build 1.3s, restart 42ms)")
	add("web", event.Output, "\x1b[32m  VITE v8.3.2\x1b[39m  ready in \x1b[1m145\x1b[22m ms")
	add("web", event.Output, "  \x1b[32m➜\x1b[39m  \x1b[1mLocal\x1b[22m:   \x1b[36mhttp://127.0.0.1:41002/\x1b[39m")
	add("web", event.Info, "ready in 312ms (restart only)")
	add("api", event.Output, "2026/10/02 15:03:10 GET /api/hello 200 312µs")
	add("web", event.Output, "\x1b[2m15:03:41\x1b[22m \x1b[36m\x1b[1m[vite]\x1b[22m\x1b[39m \x1b[32m(client)\x1b[39m \x1b[32mhmr update \x1b[39m\x1b[2m/src/App.tsx\x1b[22m")
	add("api", event.Info, "internal/api/hello.go changed; building")
	add("api", event.Output, "2026/10/02 15:04:02 stopped")
	add("api", event.Output, "2026/10/02 15:04:02 listening on 127.0.0.1:41001")
	add("api", event.Info, "ready in 1.2s (build 1.1s, restart 38ms)")
	add("api", event.Output, "2026/10/02 15:04:05 GET /api/hello 200 287µs")
	add("api", event.Info, "internal/api/hello.go changed; building")
	add("api", event.Error, "build failed in 0.4s; still serving the last good build")
	errLine := line("api", event.Diagnostic, "./internal/api/hello.go:21:9: undefined: greeting")
	m.Update(linesMsg{errLine})
	add("api", event.Output, "2026/10/02 15:04:20 GET /api/hello 200 301µs")
	st := stack(event.BuildFailed, "./internal/api/hello.go:21:9: undefined: greeting")
	st.Components[0].ErrorSeq, st.Components[0].Serving = errLine.Seq, true
	m.Update(statusMsg(st))
	out := m.render()
	if !strings.Contains(ansi.Strip(out), "web ready") {
		t.Fatal(ansi.Strip(out))
	}
	if path := os.Getenv("FLASHPOINT_FRAME"); path != "" {
		if err := os.WriteFile(path, []byte(out), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

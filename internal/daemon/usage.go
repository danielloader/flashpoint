package daemon

import (
	"fmt"
	"html/template"
	"strings"
	"time"

	"github.com/danielloader/flashpoint/internal/runner"
	"github.com/danielloader/flashpoint/internal/usage"
)

// Usage is what a component or a container uses now.
type Usage struct {
	CPU float64 `json:"cpu"` // percent of one core
	Mem uint64  `json:"mem"` // bytes

	samples []usage.Sample // the last minutes, for the page
}

// CPUText and MemText are the numbers as people read them.
func (u Usage) CPUText() string {
	if u.CPU == 0 && u.Mem == 0 {
		return "–" // not measured
	}
	if u.CPU < 9.95 {
		return fmt.Sprintf("%.1f%%", u.CPU)
	}
	return fmt.Sprintf("%.0f%%", u.CPU)
}

func (u Usage) MemText() string {
	if u.CPU == 0 && u.Mem == 0 {
		return "–"
	}
	if u.Mem < 1000<<20 {
		return fmt.Sprintf("%d MB", (u.Mem+1<<19)>>20)
	}
	return fmt.Sprintf("%.1f GB", float64(u.Mem)/(1<<30))
}

// Total is what the whole stack uses now.
func (in Info) Total() Usage {
	var sum Usage
	for _, u := range in.Usage {
		sum.CPU += u.CPU
		sum.Mem += u.Mem
	}
	return sum
}

// targets is what there is to measure.
func (d *Daemon) targets() []usage.Target {
	d.hub.mu.Lock()
	defer d.hub.mu.Unlock()
	var out []usage.Target
	for wt, st := range d.hub.status {
		for _, c := range st.Components {
			if c.Pid > 0 {
				out = append(out, usage.Target{Worktree: wt, Name: c.Name, Pid: c.Pid})
			}
		}
		for _, s := range st.Services {
			out = append(out, usage.Target{Worktree: wt, Name: s.Service, Project: runner.Project(wt)})
		}
	}
	return out
}

// ListUsage is List with what everything uses. It is measured only while
// someone keeps asking, so the first answer has none.
func (d *Daemon) ListUsage() []Info {
	d.usage.Watch()
	out := d.List()
	for i := range out {
		in := &out[i]
		in.Usage = map[string]Usage{}
		add := func(row, target string) {
			// Not what stopped a while ago.
			if l := d.usage.Series(in.Name, target); len(l) > 0 && time.Since(l[len(l)-1].At) < 3*usage.Every {
				last := l[len(l)-1]
				in.Usage[row] = Usage{CPU: last.CPU, Mem: last.Mem, samples: l}
			}
		}
		for _, c := range in.Status.Components {
			add(c.Name, c.Name)
		}
		seen := map[string]bool{}
		for _, s := range in.Status.Services {
			if !seen[s.Service] { // one with several ports has several rows
				seen[s.Service] = true
				add(s.Name, s.Service)
			}
		}
	}
	return out
}

// The size of a chart on the page.
const sparkW, sparkH = 96, 24

// CPUChart and MemChart are small charts of the last minutes, from zero up.
func (u Usage) CPUChart() template.HTML {
	peak := 0.0
	for _, s := range u.samples {
		peak = max(peak, s.CPU)
	}
	// At least a quarter of a core high, or an idle one would look busy.
	return u.chart(max(peak, 25), func(s usage.Sample) float64 { return s.CPU },
		fmt.Sprintf("CPU over the last 5 minutes: now %s of a core, at most %s", u.CPUText(), Usage{CPU: peak}.CPUText()))
}

func (u Usage) MemChart() template.HTML {
	var peak uint64
	for _, s := range u.samples {
		peak = max(peak, s.Mem)
	}
	return u.chart(1.15*float64(max(peak, 1)), func(s usage.Sample) float64 { return float64(s.Mem) },
		fmt.Sprintf("Memory over the last 5 minutes: now %s, at most %s", u.MemText(), Usage{Mem: peak}.MemText()))
}

// chart draws the samples by time, so that the right edge is now. A stretch
// that nobody watched is left out.
func (u Usage) chart(top float64, value func(usage.Sample) float64, title string) template.HTML {
	const pad = 1.5 // room for the line's width
	var line, area strings.Builder
	var now time.Time
	if len(u.samples) == 0 {
		title = "Not measured yet"
	} else {
		now = u.samples[len(u.samples)-1].At
	}
	x0, x := 0.0, 0.0
	for i, s := range u.samples {
		starts := i == 0 || s.At.Sub(u.samples[i-1].At) > 3*usage.Every
		if starts && i > 0 {
			fmt.Fprintf(&area, "L%.1f %dL%.1f %dZ", x, sparkH, x0, sparkH)
		}
		x = sparkW - pad - now.Sub(s.At).Seconds()/usage.Window.Seconds()*(sparkW-2*pad)
		y := sparkH - pad - value(s)/top*(sparkH-2*pad)
		op := "L"
		if starts {
			op, x0 = "M", x
		}
		fmt.Fprintf(&line, "%s%.1f %.1f", op, x, y)
		fmt.Fprintf(&area, "%s%.1f %.1f", op, x, y)
	}
	if area.Len() > 0 {
		fmt.Fprintf(&area, "L%.1f %dL%.1f %dZ", x, sparkH, x0, sparkH)
	}
	return template.HTML(fmt.Sprintf(`<svg class="d-block text-primary" width="%d" height="%d" viewBox="0 0 %[1]d %[2]d" overflow="visible" role="img" aria-label="%[3]s"><title>%[3]s</title>`+
		`<path class="text-body" stroke="currentColor" opacity=".25" d="M0 %[2]d.5H%[1]d"/><path fill="currentColor" opacity=".15" d="%[4]s"/>`+
		`<path fill="none" stroke="currentColor" stroke-width="1.5" stroke-linejoin="round" stroke-linecap="round" d="%[5]s"/></svg>`,
		sparkW, sparkH, template.HTMLEscapeString(title), area.String(), line.String()))
}

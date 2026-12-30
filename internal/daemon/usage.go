package daemon

import (
	"fmt"
	"html/template"
	"strings"
	"time"

	"github.com/danielloader/flashpoint/internal/event"
	"github.com/danielloader/flashpoint/internal/runner"
	"github.com/danielloader/flashpoint/internal/usage"
)

// Usage is what a component or a container uses now.
type Usage struct {
	CPU float64 `json:"cpu"` // percent of one core
	Mem uint64  `json:"mem"` // bytes
	// Disk is bytes a second read and written.
	Disk float64 `json:"disk"`

	samples []usage.Sample // the last minutes, for the page
}

// CPUText, MemText and DiskText are the numbers as people read them, or a
// dash for what has not been measured.
func (u Usage) CPUText() string  { return u.text(cpuText(u.CPU)) }
func (u Usage) MemText() string  { return u.text(memText(u.Mem)) }
func (u Usage) DiskText() string { return u.text(diskText(u.Disk)) }

func (u Usage) text(s string) string {
	if u.CPU == 0 && u.Mem == 0 {
		return "–"
	}
	return s
}

func cpuText(percent float64) string {
	if percent < 9.95 {
		return fmt.Sprintf("%.1f%%", percent)
	}
	return fmt.Sprintf("%.0f%%", percent)
}

func memText(n uint64) string {
	if n < 1000<<20 {
		return fmt.Sprintf("%d MB", (n+1<<19)>>20)
	}
	return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
}

func diskText(rate float64) string {
	if rate < 999.5e3 {
		return fmt.Sprintf("%.0f KB/s", rate/1e3)
	}
	return fmt.Sprintf("%.1f MB/s", rate/1e6)
}

// Total is what the whole stack uses now, builds and queued commands
// included.
func (in Info) Total() Usage {
	var sum Usage
	for _, u := range in.Usage {
		sum.CPU += u.CPU
		sum.Mem += u.Mem
		sum.Disk += u.Disk
	}
	return sum
}

// targets is what there is to measure.
func (d *Daemon) targets() []usage.Target {
	var out []usage.Target
	for _, q := range d.queues.snapshot() {
		for _, h := range q.Running {
			if h.pid > 0 {
				out = append(out, usage.Target{Worktree: h.Worktree, Name: h.row(), Pids: []int{h.pid}, Busy: true, Tests: true})
			}
		}
	}
	d.hub.mu.Lock()
	defer d.hub.mu.Unlock()
	for wt, st := range d.hub.status {
		for _, c := range st.Components {
			if len(c.Pids) > 0 || c.Spent > 0 {
				out = append(out, usage.Target{Worktree: wt, Name: c.Name, Pids: c.Pids, Spent: c.Spent, SpentDisk: c.SpentDisk, Busy: c.State == event.Building})
			}
		}
		for _, s := range st.Services {
			out = append(out, usage.Target{Worktree: wt, Name: s.Service, Project: runner.Project(wt)})
		}
	}
	return out
}

// usageOf is what a target uses; not one that stopped a while ago.
func (d *Daemon) usageOf(worktree, target string) (Usage, bool) {
	l := d.usage.Series(worktree, target)
	if len(l) == 0 || time.Since(l[len(l)-1].At) > 3*usage.Every {
		return Usage{}, false
	}
	last := l[len(l)-1]
	return Usage{CPU: last.CPU, Mem: last.Mem, Disk: last.Disk, samples: l}, true
}

// ListUsage is List with what everything uses. It is measured only while
// someone keeps asking, so the first answer has none.
func (d *Daemon) ListUsage() []Info {
	d.usage.Watch()
	out := d.List()
	queues := d.queues.list()
	for i := range out {
		in := &out[i]
		in.Queues = queueRuns(queues, in.Name)
		in.Usage = map[string]Usage{}
		add := func(row, target string) {
			if u, ok := d.usageOf(in.Name, target); ok {
				in.Usage[row] = u
			}
		}
		for _, c := range in.Status.Components {
			add(c.Name, c.Name)
		}
		for _, q := range queues.Queues {
			for _, h := range q.Running {
				// One inside another's run is in that one's use already.
				if h.Worktree == in.Name && !h.nested {
					add(h.row(), h.row())
				}
			}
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

// CPUChart, MemChart and DiskChart are small charts of the last minutes,
// from zero up.
func (u Usage) CPUChart() template.HTML {
	peak := 0.0
	for _, s := range u.samples {
		peak = max(peak, s.CPU)
	}
	// At least a quarter of a core high, or an idle one would look busy.
	return u.chart(max(peak, 25), func(s usage.Sample) float64 { return s.CPU },
		fmt.Sprintf("CPU over the last 5 minutes: now %s of a core, at most %s", u.CPUText(), cpuText(peak)))
}

func (u Usage) MemChart() template.HTML {
	var peak uint64
	for _, s := range u.samples {
		peak = max(peak, s.Mem)
	}
	return u.chart(1.15*float64(max(peak, 1)), func(s usage.Sample) float64 { return float64(s.Mem) },
		fmt.Sprintf("Memory over the last 5 minutes: now %s, at most %s", u.MemText(), memText(peak)))
}

func (u Usage) DiskChart() template.HTML {
	peak := 0.0
	for _, s := range u.samples {
		peak = max(peak, s.Disk)
	}
	return u.chart(max(peak, 1e6), func(s usage.Sample) float64 { return s.Disk },
		fmt.Sprintf("Disk reads and writes over the last 5 minutes: now %s, at most %s", u.DiskText(), diskText(peak)))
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
	return template.HTML(fmt.Sprintf(`<svg class="d-block w-100 text-primary" height="%[2]d" viewBox="0 0 %[1]d %[2]d" preserveAspectRatio="none" overflow="visible" role="img" aria-label="%[3]s"><title>%[3]s</title>`+
		`<path class="text-body" stroke="currentColor" vector-effect="non-scaling-stroke" opacity=".25" d="M0 %[2]d.5H%[1]d"/><path fill="currentColor" opacity=".15" d="%[4]s"/>`+
		`<path fill="none" stroke="currentColor" stroke-width="1.5" vector-effect="non-scaling-stroke" stroke-linejoin="round" stroke-linecap="round" d="%[5]s"/></svg>`,
		sparkW, sparkH, template.HTMLEscapeString(title), area.String(), line.String()))
}

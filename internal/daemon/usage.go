package daemon

import (
	"cmp"
	"fmt"
	"html/template"
	"maps"
	"slices"
	"strconv"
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

// CPUText, MemText and DiskText are the numbers as people read them.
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

func (u Usage) DiskText() string {
	switch {
	case u.CPU == 0 && u.Mem == 0:
		return "–"
	case u.Disk < 999.5e3:
		return fmt.Sprintf("%.0f KB/s", u.Disk/1e3)
	}
	return fmt.Sprintf("%.1f MB/s", u.Disk/1e6)
}

// Total is what the whole stack uses now, builds and queued commands included.
func (in Info) Total() Usage {
	var sum Usage
	for _, u := range in.Usage {
		sum.CPU += u.CPU
		sum.Mem += u.Mem
		sum.Disk += u.Disk
	}
	return sum
}

// QueueRun is what a worktree has in one queue.
type QueueRun struct {
	Key string `json:"key"`
	// State is "running", "2 running", "queued #2" (its place) or both; or
	// how the last run ended, for a while.
	State string `json:"state"`
	// Since is when the first of them started, or joined, or the last ended.
	Since time.Time `json:"since"`
	// Times are how long it waited, and ran.
	Times string `json:"times,omitempty"`

	tone string // Bootstrap's word for the state's colour
}

// Age is how long it has run or waited, or how long ago it ended.
func (q QueueRun) Age() string {
	if q.tone == "success" || q.tone == "danger" {
		return event.Ago(time.Since(q.Since))
	}
	return event.Seconds(time.Since(q.Since))
}

func (q QueueRun) Tone() string { return q.tone }

// showEnded is how long the last run stays in sight once it has ended.
const showEnded = time.Hour

// Row is what its use is measured as. No component or service has such a
// name.
func (q QueueRun) Row() string { return queueRow(q.Key) }

func queueRow(key string) string { return "[" + key + "]" }

// QueueRow is one queue of the whole machine, on the page.
type QueueRow struct {
	Queue
	Used, Free int
}

// QueueLine is one slot of a queue, or one place behind them.
type QueueLine struct {
	Place    string // "1", a slot; "#1", first in line
	Worktree string
	State    string // "running", "available" or "waiting"
	Tone     string // Bootstrap's word for its colour
	Time     string // how long it has run, or waited
	Waited   string // how long it had waited before it ran
}

// Lines are the queue's slots, used and available, and who waits for one. A
// long row of either is cut short: More says by how many.
func (q QueueRow) Lines() (out []QueueLine) {
	for i, h := range q.Running {
		out = append(out, QueueLine{strconv.Itoa(i + 1), h.Worktree, "running", "primary", event.Seconds(time.Since(h.Since)),
			event.Seconds(time.Duration(h.WaitedMs) * time.Millisecond)})
	}
	for i := range min(q.Free, mostLines) {
		out = append(out, QueueLine{Place: strconv.Itoa(q.Used + i + 1), State: "available", Tone: "success"})
	}
	for i, h := range q.Waiting[:min(len(q.Waiting), mostLines)] {
		out = append(out, QueueLine{Place: fmt.Sprintf("#%d", i+1), Worktree: h.Worktree, State: "waiting", Tone: "warning", Time: event.Seconds(time.Since(h.Since))})
	}
	return out
}

const mostLines = 5

func (q QueueRow) More() string {
	var out []string
	if n := q.Free - mostLines; n > 0 {
		out = append(out, fmt.Sprintf("%d more available", n))
	}
	if n := len(q.Waiting) - mostLines; n > 0 {
		out = append(out, fmt.Sprintf("%d more waiting", n))
	}
	return strings.Join(out, ", ")
}

// queueTable is every queue there is to use: those with something in them,
// flashpoint's own, and those that this machine or a project here limits.
func (d *Daemon) queueTable() []QueueRow {
	limits := map[string]int{TestKey: 0, DefaultKey: 0}
	d.mu.Lock()
	for _, w := range d.wts {
		for key, n := range w.plan.Queues {
			limits[key] = max(limits[key], n)
		}
	}
	d.mu.Unlock()
	for key, n := range d.opts.Queues {
		limits[key] = n
	}
	rows := map[string]QueueRow{}
	for key, n := range limits {
		rows[key] = QueueRow{Queue: Queue{Key: key, Max: cmp.Or(n, maxOf(key))}}
	}
	for _, q := range d.queues.snapshot() {
		rows[q.Key] = QueueRow{Queue: q}
	}
	var out []QueueRow
	for _, key := range slices.Sorted(maps.Keys(rows)) {
		r := rows[key]
		r.Used = len(r.Running)
		r.Free = max(0, r.Max-r.Used)
		out = append(out, r)
	}
	return out
}

// queueRuns is what the worktree has in each queue, or had last.
func queueRuns(all QueueList, wt string) (out []QueueRun) {
	at := map[string]int{}
	for _, q := range all.Queues {
		run := QueueRun{Key: q.Key, tone: "secondary"}
		running, place := 0, 0
		for _, h := range q.Running {
			if h.Worktree != wt {
				continue
			}
			if running++; running == 1 {
				run.Since, run.tone = h.Since, "primary"
				run.Times = "waited " + event.Seconds(time.Duration(h.WaitedMs)*time.Millisecond)
			}
		}
		for i, h := range q.Waiting {
			if h.Worktree == wt && place == 0 {
				if place = i + 1; running == 0 {
					run.Since = h.Since
				}
			}
		}
		var state []string
		switch {
		case running == 1:
			state = append(state, "running")
		case running > 1:
			state = append(state, fmt.Sprintf("%d running", running))
		}
		if place > 0 {
			state = append(state, fmt.Sprintf("queued #%d", place))
		}
		if run.State = strings.Join(state, ", "); run.State != "" {
			at[q.Key] = len(out)
			out = append(out, run)
		}
	}
	for _, r := range slices.Backward(all.Recent) {
		if _, ok := at[r.Key]; ok || r.Worktree != wt || time.Since(r.Ended()) > showEnded {
			continue
		}
		at[r.Key] = len(out)
		run := QueueRun{Key: r.Key, State: r.Result(), Since: r.Ended(), tone: "danger"}
		if r.Exit != nil && *r.Exit == 0 {
			run.tone = "success"
		}
		run.Times = "waited " + event.Seconds(r.Waited()) + " · ran " + event.Seconds(r.Ran())
		out = append(out, run)
	}
	slices.SortFunc(out, func(a, b QueueRun) int { return strings.Compare(a.Key, b.Key) })
	return out
}

// targets is what there is to measure.
func (d *Daemon) targets() []usage.Target {
	var out []usage.Target
	for _, q := range d.queues.snapshot() {
		pids := map[string][]int{}
		for _, h := range q.Running {
			if h.pid > 0 {
				pids[h.Worktree] = append(pids[h.Worktree], h.pid)
			}
		}
		for _, wt := range slices.Sorted(maps.Keys(pids)) {
			out = append(out, usage.Target{Worktree: wt, Name: queueRow(q.Key), Pids: pids[wt], Busy: true})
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
			// Not what stopped a while ago.
			if l := d.usage.Series(in.Name, target); len(l) > 0 && time.Since(l[len(l)-1].At) < 3*usage.Every {
				last := l[len(l)-1]
				in.Usage[row] = Usage{CPU: last.CPU, Mem: last.Mem, Disk: last.Disk, samples: l}
			}
		}
		for _, c := range in.Status.Components {
			add(c.Name, c.Name)
		}
		for _, q := range in.Queues {
			add(q.Row(), q.Row())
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

// CPUChart, MemChart and DiskChart are small charts of the last minutes, from zero up.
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

func (u Usage) DiskChart() template.HTML {
	peak := 0.0
	for _, s := range u.samples {
		peak = max(peak, s.Disk)
	}
	return u.chart(max(peak, 1e6), func(s usage.Sample) float64 { return s.Disk },
		fmt.Sprintf("Disk reads and writes over the last 5 minutes: now %s, at most %s", u.DiskText(), Usage{CPU: 1, Disk: peak}.DiskText()))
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

package runner

import (
	"testing"
	"time"
)

func TestReloadCoversTheSaveBeforeIt(t *testing.T) {
	began := time.Now()
	a := &component{read: began}
	for name, c := range map[string]struct {
		t    trigger
		want bool
	}{
		"saved before the build": {trigger{files: []string{"a.go"}, saved: began.Add(-time.Millisecond)}, true},
		"saved during the build": {trigger{files: []string{"a.go"}, saved: began.Add(time.Millisecond)}, false},
		"a reload asked for":     {trigger{files: []string{"a.go"}, saved: began.Add(-time.Second), reasons: []string{"cli"}}, false},
		"forced":                 {trigger{force: true}, false},
	} {
		if got := a.covers(c.t); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
	if (&component{}).covers(trigger{files: []string{"a.go"}, saved: began}) {
		t.Error("covered by a build that never ran")
	}
	// Merged saves count as late as the latest.
	q := newQueue()
	q.push(trigger{files: []string{"a.go"}, saved: began.Add(-time.Second)})
	q.push(trigger{files: []string{"b.go"}, saved: began.Add(time.Second)})
	if m, _ := q.take(); a.covers(m) {
		t.Error("a merged later save was dropped")
	}
}

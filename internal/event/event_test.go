package event

import (
	"testing"
	"time"
)

func TestTiming(t *testing.T) {
	now := time.Now()
	for want, c := range map[string]Component{
		"":                                  {State: Ready},
		"build 1.2s · reload 80ms · 4m ago": {State: Ready, LastBuild: 1200 * time.Millisecond, LastReload: 80 * time.Millisecond, Since: now.Add(-4 * time.Minute)},
		"reload 80ms · just now":            {State: Ready, LastReload: 80 * time.Millisecond, Since: now},
		"build 1.2s · 2h ago":               {State: BuildFailed, LastBuild: 1200 * time.Millisecond, Since: now.Add(-2 * time.Hour)},
		"3.0s":                              {State: Building, LastBuild: time.Minute, Since: now.Add(-3 * time.Second)},
		"30s ago":                           {State: Crashed, LastBuild: time.Minute, Since: now.Add(-30 * time.Second)},
	} {
		if got := c.Timing(now); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

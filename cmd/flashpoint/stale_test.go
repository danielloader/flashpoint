//go:build unix

package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/danielloader/flashpoint/internal/daemon"
)

func TestUpWarnsAboutAStaleDaemon(t *testing.T) {
	for _, c := range []struct {
		binary string
		warn   bool
	}{{"0123456789abcdef", true}, {daemon.BinaryID(), false}} {
		state, _ := filepath.EvalSymlinks(t.TempDir())
		ln, err := daemon.Listen(state)
		if err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithCancel(context.Background())
		go daemon.New(daemon.Options{StateDir: state, Build: daemon.BuildInfo{Version: "v0.9.0", Binary: c.binary}}).Serve(ctx, ln)
		cl, err := daemon.Connect(state)
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		warnStale(cl, &buf)
		stop()
		if got := strings.Contains(buf.String(), "the daemon runs another build (v0.9.0, "+c.binary+")"); got != c.warn {
			t.Errorf("daemon %s: warned %v: %q", c.binary, got, buf.String())
		}
	}
}

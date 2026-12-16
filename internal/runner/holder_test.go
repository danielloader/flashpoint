//go:build darwin || linux

package runner

import (
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
)

func TestHolderNamesTheListener(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	if got := holder(port); !strings.HasSuffix(got, fmt.Sprintf("(pid %d)", os.Getpid())) {
		t.Fatalf("holder(%d) = %q, want this process", port, got)
	}
	ln.Close()
	if got := holder(port); got != "" {
		t.Fatalf("holder of a closed port = %q", got)
	}
	err = checkFree("API", port)
	if err != nil {
		t.Fatalf("closed port: %v", err)
	}
}

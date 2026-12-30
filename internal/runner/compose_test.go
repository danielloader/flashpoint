package runner

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/danielloader/flashpoint/internal/config"
)

// Without its compose files, a stack is addressed by project name alone,
// and nothing in a working directory may add to that.
func TestStackFallsBackToProjectName(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "compose.yaml")
	os.WriteFile(f, []byte("services: {}\n"), 0o644)
	svc := &services{project: "p", root: dir, plan: &config.ComposePlan{Files: []string{f}}}
	if args, byName := svc.base(); byName || !slices.Equal(args, []string{"compose", "-p", "p", "-f", f}) {
		t.Fatalf("with its file: %q %v", args, byName)
	}
	os.Remove(f)
	if args, byName := svc.base(); !byName || !slices.Equal(args, []string{"compose", "-p", "p"}) {
		t.Fatalf("without its file: %q %v", args, byName)
	}
}

// Components start together, and all wait for the containers: one failure
// is one attempt, not one for each, and a later reload tries again.
func TestServicesFailOnceForAll(t *testing.T) {
	tries := 0
	svc := &services{log: &logger{sink: multi{}}, attach: func(context.Context) error { tries++; return errors.New("no") }}
	began := time.Now()
	for range 3 {
		if svc.Up(context.Background(), began) == nil {
			t.Fatal("want an error")
		}
	}
	if tries != 1 {
		t.Fatalf("%d attempts for one start", tries)
	}
	svc.attach = func(context.Context) error { tries++; return nil }
	if err := svc.Up(context.Background(), time.Now()); err != nil || tries != 2 {
		t.Fatalf("a reload did not try again: %v, %d attempts", err, tries)
	}
}

func TestContainerStates(t *testing.T) {
	lines := `{"Service":"db","State":"running","Health":"healthy"}
{"Service":"plain","State":"running","Health":""}
{"Service":"slow","State":"running","Health":"starting"}
{"Service":"ill","State":"running","Health":"unhealthy"}
{"Service":"gone","State":"exited","Health":""}
{"Service":"was","State":"exited","Health":"healthy"}
{"Service":"two","State":"running","Health":""}
{"Service":"two","State":"restarting","Health":""}`
	want := map[string]string{"db": "ready", "plain": "ready", "slow": "starting", "ill": "unhealthy", "gone": "stopped", "was": "stopped", "two": "restarting"}
	got, health := containerStates([]byte(lines))
	if want := map[string]string{"db": "healthy", "slow": "starting", "ill": "unhealthy", "was": "unhealthy"}; !maps.Equal(health, want) {
		t.Errorf("health: %v", health)
	}
	if !maps.Equal(got, want) {
		t.Errorf("lines: %v", got)
	}
	if got, _ := containerStates([]byte("[" + strings.ReplaceAll(lines, "\n", ",") + "]")); !maps.Equal(got, want) {
		t.Errorf("array: %v", got)
	}
}

func TestPostgresLogin(t *testing.T) {
	v := func(s string) *string { return &s }
	for want, env := range map[string]map[string]*string{
		"":                   {"TZ": v("UTC")},
		"postgres@/postgres": {"POSTGRES_HOST_AUTH_METHOD": v("trust")},
		"app:p%2Fw@/app":     {"POSTGRES_USER": v("app"), "POSTGRES_PASSWORD": v("p/w")},
		"postgres:x@/shop":   {"POSTGRES_PASSWORD": v("x"), "POSTGRES_DB": v("shop"), "POSTGRES_USER": nil},
	} {
		got := ""
		if u, db := postgresLogin(env); u != nil {
			got = u.String() + "@/" + db
		}
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestReplicasHaveNoPort(t *testing.T) {
	var m composeModel
	if err := json.Unmarshal([]byte(`{"services":{"one":{"expose":["80"]},"two":{"ports":[{"target":80}],"deploy":{"replicas":2}},"three":{"expose":["80"],"scale":3}}}`), &m); err != nil {
		t.Fatal(err)
	}
	list, err := m.services()
	if err != nil || len(list) != 1 || list[0].Name != "one" {
		t.Fatalf("%+v %v", list, err)
	}
	list[0].Port = 41000
	if o := string(m.override("p", list)); strings.Count(o, "ports: !reset []") != 2 || !strings.Contains(o, "127.0.0.1:41000:80") {
		t.Errorf("override:\n%s", o)
	}
}

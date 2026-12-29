package runner

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// awkward is what compose makes of a file with fixed names, several ports,
// a range of protocols and a service that borrows another's network.
const awkward = `{"services":{
 "db":{"container_name":"shop-db","networks":{"default":null},"ports":[{"target":5432,"published":"5433","protocol":"tcp"}]},
 "mail":{"networks":{"default":null},"labels":{"flashpoint.port":"8025"},"ports":[{"target":1025,"published":"1025","protocol":"tcp"},{"target":8025,"published":"8025","protocol":"tcp"}]},
 "dns":{"networks":{"back":null},"ports":[{"target":53,"published":"5353","protocol":"udp"}]},
 "web_store":{"networks":{"back":null},"expose":["9000"]},
 "side":{"network_mode":"service:db"}},
 "networks":{"default":{"name":"shop-net"},"back":{"name":"p_back"}},
 "volumes":{"data":{"name":"shop-data"},"mine":{"name":"p_mine"},"shared":{"name":"x","external":true}}}`

func model(t *testing.T, s string) *composeModel {
	t.Helper()
	var m composeModel
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return &m
}

func TestComposeServices(t *testing.T) {
	got, err := model(t, awkward).services("p")
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, s := range got {
		lines = append(lines, s.Label()+" "+s.Kind+" "+s.Container())
	}
	want := []string{"db postgres p-db-1", "dns tcp p-dns-1", "mail http p-mail-1", "mail-1025 tcp p-mail-1", "web-store http p-web_store-1"}
	if !slices.Equal(lines, want) {
		t.Fatalf("got  %q\nwant %q", lines, want)
	}
	if got[0].Port != 5433 {
		t.Errorf("the file's own port was lost: %+v", got[0])
	}
}

func TestComposeOverrideKeepsWorktreesApart(t *testing.T) {
	m := model(t, awkward)
	svcs, _ := m.services("p")
	for i := range svcs {
		svcs[i].Port = 41000 + i
	}
	got := string(m.override("p", svcs))
	for _, want := range []string{
		"\"db\":\n    container_name: !reset null\n    ports: !override [\"127.0.0.1:41000:5432\"]\n",
		"\"dns\":\n    ports: !override [\"127.0.0.1:41001:53/udp\"]\n",
		"\"mail\":\n    ports: !override [\"127.0.0.1:41002:8025\", \"127.0.0.1:41003:1025\"]\n",
		"volumes:\n  \"data\": { name: \"p_data\" }\n",
		"networks:\n  \"default\": { name: \"p_default\" }\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "mine") || strings.Contains(got, "shared") {
		t.Errorf("renamed what was already apart, or shared on purpose:\n%s", got)
	}
	if n := m.networks("p", svcs); !slices.Equal(n, []string{"p_back", "p_default"}) {
		t.Errorf("networks %q", n)
	}
}

func TestComposeRefusesWhatCannotBeKeptApart(t *testing.T) {
	for in, want := range map[string]string{
		`{"services":{"a":{"network_mode":"host"}}}`:                                     "network_mode: host",
		`{"services":{"a":{"labels":{"flashpoint.port":"1"},"expose":["2"]}}}`:           "no such port",
		`{"services":{"a":{"labels":{"flashpoint.protocol":"grpcish"},"expose":["2"]}}}`: "use http, postgres or tcp",
	} {
		if _, err := model(t, in).services("p"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", in, err)
		}
	}
}

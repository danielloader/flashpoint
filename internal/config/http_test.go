package config

import (
	"strings"
	"testing"
)

func TestHTTPSettings(t *testing.T) {
	root := project(t)
	f := complete()
	f.HTTP = HTTP{MaxBody: Size{1024}, RedactFields: []string{"password"}}
	p, err := Resolve(root, f, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if p.HTTP.MaxBody != 1024 || p.HTTP.Capture || p.HTTP.RedactFields[0] != "password" {
		t.Errorf("http plan %+v", p.HTTP)
	}
	if p, _ = Resolve(root, complete(), Overrides{}); p.HTTP.MaxBody != defaultMaxBody {
		t.Errorf("default max_body %d", p.HTTP.MaxBody)
	}
}

func TestRemovedHTTPKeysSayWhatToDo(t *testing.T) {
	for in, want := range map[string]string{
		"[http]\nproxy = true\n":           "flashpoint http on",
		"[http]\nlisten_port = \"auto\"\n": "FLASHPOINT_API_PORT",
		"[http]\ncaptur = true\n":          "unknown key",
	} {
		if _, err := Parse([]byte(in)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", in, err)
		}
	}
}

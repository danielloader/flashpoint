package config

import (
	"strings"
	"testing"
)

func TestHTTPProxyPorts(t *testing.T) {
	root := project(t)
	f, err := Parse([]byte(`
[api]
run = "$OUT"
watch = ["**/*.go"]
port = 8510

[http]
proxy = true
max_body = "1KB"
redact_fields = ["password"]
`))
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	p, err := Resolve(root, f, Overrides{Allocate: func(key string) (int, error) {
		keys = append(keys, key)
		return 41001, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if p.APIPort != 8510 || p.APIListen != 41001 {
		t.Errorf("ports: public %d, listen %d", p.APIPort, p.APIListen)
	}
	if len(keys) != 1 || keys[0] != "http.listen_port" {
		t.Errorf("allocated %v", keys)
	}
	if p.HTTP == nil || p.HTTP.MaxBody != 1024 || p.HTTP.Capture || p.HTTP.RedactFields[0] != "password" {
		t.Errorf("http plan %+v", p.HTTP)
	}
	if p.PortKeys()["http.listen_port"] != 41001 {
		t.Errorf("port keys %v", p.PortKeys())
	}
}

func TestHTTPOffKeepsOnePort(t *testing.T) {
	root := project(t)
	p, err := Resolve(root, complete(), Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if p.HTTP != nil || p.APIListen != p.APIPort {
		t.Errorf("without [http]: listen %d, api %d, http %+v", p.APIListen, p.APIPort, p.HTTP)
	}
	if _, ok := p.PortKeys()["http.listen_port"]; ok {
		t.Error("listen port in PortKeys without the proxy")
	}
}

func TestHTTPSettingsNeedProxy(t *testing.T) {
	root := project(t)
	f := complete()
	f.HTTP.Capture = true
	if _, err := Resolve(root, f, Overrides{}); err == nil || !strings.Contains(err.Error(), "http.proxy") {
		t.Errorf("got %v", err)
	}
	f.HTTP = HTTP{Proxy: true, ListenPort: num(8510)}
	if _, err := Resolve(root, f, Overrides{}); err == nil || !strings.Contains(err.Error(), "both 8510") {
		t.Errorf("same port: got %v", err)
	}
	if _, err := Parse([]byte("[http]\nproxy = true\ncaptur = true\n")); err == nil {
		t.Error("unknown [http] key accepted")
	}
}

package capture

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestControlAPI(t *testing.T) {
	p := New(Options{Names: []string{"api", "web"}, Default: []string{"api"}})
	defer p.Close()
	hit := func(path string, status int) { tap(t, p, "POST", path, status, side{}, side{}) }
	var toggles [][]string
	ctl := httptest.NewServer(p.Handler(func(on []string) { toggles = append(toggles, on) }))
	defer ctl.Close()

	resp, err := http.Post(ctl.URL+"/http/capture?state=on", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var st Status
	json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if !slices.Equal(st.On, []string{"api"}) || !p.Capturing("api") || p.Capturing("web") {
		t.Fatalf("status after on: %+v", st)
	}
	http.Post(ctl.URL+"/http/capture?state=on", "", nil) // no change, no log line
	if len(toggles) != 1 || len(toggles[0]) != 1 {
		t.Errorf("toggles %v", toggles)
	}

	p.SetBuild("api", 1)
	hit("/api/a", 200)
	p.SetBuild("api", 2)
	hit("/api/b/1", 200)
	hit("/elsewhere", 200)
	hit("/api/b/2", 503)

	list := func(q string) []Exchange {
		resp, err := http.Get(ctl.URL + "/http?" + q)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out []Exchange
		dec := json.NewDecoder(resp.Body)
		for {
			var e Exchange
			if dec.Decode(&e) != nil {
				return out
			}
			out = append(out, e)
		}
	}
	if got := list(""); len(got) != 4 || got[0].URL != "/api/a" {
		t.Errorf("all: %d", len(got))
	}
	if got := list("since_build=1"); len(got) != 3 {
		t.Errorf("since build: %d", len(got))
	}
	if got := list("path=/api/b"); len(got) != 2 {
		t.Errorf("path: %d", len(got))
	}
	if got := list("failed=1"); len(got) != 1 || got[0].Status != 503 {
		t.Errorf("failed: %+v", got)
	}
	if got := list("n=1"); len(got) != 1 || got[0].ID != 4 {
		t.Errorf("n=1: %+v", got)
	}

	resp, _ = http.Get(ctl.URL + "/http/2")
	var e Exchange
	json.NewDecoder(resp.Body).Decode(&e)
	resp.Body.Close()
	if e.ID != 2 || e.URL != "/api/b/1" {
		t.Errorf("get 2: %+v", e)
	}
	if resp, _ := http.Get(ctl.URL + "/http/99"); resp.StatusCode != 404 {
		t.Errorf("get 99: %d", resp.StatusCode)
	}

	// Follow: the tail, then new exchanges as they come.
	resp, err = http.Get(ctl.URL + "/http?follow=1&n=1&path=/api")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	first, _ := br.ReadString('\n')
	if !strings.Contains(first, `"id":4`) {
		t.Fatalf("first followed line %q", first)
	}
	hit("/other", 200)
	hit("/api/c", 200)
	got := make(chan string, 1)
	go func() {
		l, _ := br.ReadString('\n')
		got <- l
	}()
	select {
	case l := <-got:
		if !strings.Contains(l, `"/api/c"`) {
			t.Errorf("followed %q", l)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("follow did not deliver")
	}

	resp, _ = http.Post(ctl.URL+"/http/capture?state=maybe", "", nil)
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != 400 {
		t.Errorf("bad state: %d", resp.StatusCode)
	}
	resp, _ = http.Post(ctl.URL+"/http/capture?state=on&name=nope", "", nil)
	if b, _ := io.ReadAll(resp.Body); resp.StatusCode != 404 || !strings.Contains(string(b), "api, web") {
		t.Errorf("unknown name: %d %s", resp.StatusCode, b)
	}
}

func TestFormat(t *testing.T) {
	e := Exchange{ID: 3, To: "api", Host: "api.a.localhost", Build: 2, Method: "POST", URL: "/api/x", Status: 422, DurationMs: 12.5,
		Request:  Message{Body: `{"a":1}`, ContentType: "application/json", Size: 7},
		Response: Message{Body: `{"error":"bad"}`, ContentType: "application/json", Size: 15, Headers: http.Header{"Content-Type": {"application/json"}}},
	}
	if l := Line(e); !strings.Contains(l, "#3") || !strings.Contains(l, "api b2") || !strings.Contains(l, "POST") || !strings.Contains(l, "422") || !strings.Contains(l, "12.5ms") {
		t.Errorf("line %q", l)
	}
	d := Detail(e)
	for _, want := range []string{"POST /api/x", "HTTP 422 Unprocessable Entity", "Content-Type: application/json", "\"error\": \"bad\""} {
		if !strings.Contains(d, want) {
			t.Errorf("detail lacks %q:\n%s", want, d)
		}
	}
	h := ToHAR([]Exchange{e}, "dev")
	if len(h.Log.Entries) != 1 || h.Log.Entries[0].Request.URL != "http://api.a.localhost/api/x" || h.Log.Entries[0].Response.Content.Text != `{"error":"bad"}` {
		t.Errorf("har %+v", h)
	}
}

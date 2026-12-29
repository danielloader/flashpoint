package capture

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

var tapped int

// recording is a Recorder that records requests to api.
func recording(opts Options) *Recorder {
	r := New(opts)
	r.SetCapture([]string{"api"})
	return r
}

// side is one half of an exchange as Traefik's tap middleware reports it.
type side struct {
	headers   http.Header
	body      string
	truncated bool
}

func typed(ct, body string) side { return side{headers: http.Header{"Content-Type": {ct}}, body: body} }

// tap reports an exchange to r, the request and then the response.
func tap(t *testing.T, r *Recorder, method, url string, status int, req, resp side) {
	t.Helper()
	tapped++
	id := fmt.Sprint("x", tapped)
	send := func(v map[string]any) {
		b, _ := json.Marshal(v)
		if err := r.Tap("api", bytes.NewReader(b)); err != nil {
			t.Fatal(err)
		}
	}
	send(map[string]any{"id": id, "kind": "request", "time": time.Now(), "request": map[string]any{
		"method": method, "url": url, "headers": req.headers, "body": []byte(req.body), "bodyTruncated": req.truncated}})
	send(map[string]any{"id": id, "kind": "response", "time": time.Now(), "response": map[string]any{
		"status": status, "headers": resp.headers, "body": []byte(resp.body), "bodyTruncated": resp.truncated, "duration": 2500000}})
}

func only(t *testing.T, r *Recorder) Exchange {
	t.Helper()
	exs := r.Store().List(Query{})
	if len(exs) != 1 {
		t.Fatalf("recorded %d", len(exs))
	}
	return exs[0]
}

func TestTapJoinsRequestAndResponse(t *testing.T) {
	r := recording(Options{})
	defer r.Close()
	r.SetBuild("api", 7)
	req := typed("application/json", `{"name":"ada"}`)
	req.headers["X-Forwarded-Host"], req.headers["X-Real-Ip"], req.headers["X-Req"] = []string{"h"}, []string{"i"}, []string{"yes"}
	tap(t, r, "POST", "/api/users?x=1", 201, req, typed("application/json", `{"id":1}`))
	e := only(t, r)
	if e.ID != 1 || e.Build != 7 || e.Method != "POST" || e.URL != "/api/users?x=1" || e.Status != 201 || e.DurationMs != 2.5 {
		t.Errorf("exchange %+v", e)
	}
	if e.Request.Body != `{"name":"ada"}` || e.Response.Body != `{"id":1}` || e.Request.Headers.Get("X-Req") != "yes" {
		t.Errorf("messages %+v %+v", e.Request, e.Response)
	}
	if len(e.Request.Headers) != 2 {
		t.Errorf("kept the gateway's own headers: %v", e.Request.Headers)
	}
}

func TestOnlyWhatIsAskedForIsRecorded(t *testing.T) {
	r := recording(Options{})
	defer r.Close()
	for _, to := range []string{"web", "api"} {
		r.Tap(to, strings.NewReader(`{"id":"`+to+`","kind":"request","request":{"method":"GET","host":"`+to+`.a.localhost","url":"/"}}`))
		r.Tap(to, strings.NewReader(`{"id":"`+to+`","kind":"response","response":{"status":200}}`))
	}
	if e := only(t, r); e.To != "api" || e.Host != "api.a.localhost" {
		t.Errorf("%+v", e)
	}
}

func TestTapIgnoresWhatCaptureDoesNotCover(t *testing.T) {
	r := New(Options{})
	defer r.Close()
	tap(t, r, "GET", "/off", 200, side{}, side{})
	r.SetCapture([]string{"api"})
	if err := r.Tap("api", strings.NewReader(`{"id":"late","kind":"response","response":{"status":200}}`)); err != nil {
		t.Fatal(err)
	}
	if n := r.Store().Len(); n != 0 {
		t.Errorf("recorded %d", n)
	}
	for _, bad := range []string{"", "{}", `{"id":"a","kind":"other"}`, `{"id":"a","kind":"request"}`} {
		if r.Tap("api", strings.NewReader(bad)) == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	// Requests that never get a response are not kept forever.
	for i := range maxPending + 50 {
		r.Tap("api", strings.NewReader(fmt.Sprintf(`{"id":"p%d","kind":"request","request":{"method":"GET","url":"/"}}`, i)))
	}
	if len(r.pending) != maxPending || len(r.order) != maxPending {
		t.Errorf("%d pending, %d in order", len(r.pending), len(r.order))
	}
}

func TestBodies(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write([]byte(`{"hello":"world"}`))
	zw.Close()
	encoded := func(enc, body string) side {
		return side{headers: http.Header{"Content-Type": {"application/json"}, "Content-Encoding": {enc}}, body: body}
	}
	cut := side{headers: http.Header{"Content-Type": {"text/plain"}, "Content-Length": {"100"}}, body: strings.Repeat("x", 16), truncated: true}
	for name, c := range map[string]struct {
		status int
		in     side
		want   Message
	}{
		"truncated": {200, cut, Message{Body: cut.body, Truncated: true, Size: 100}},
		"binary":    {200, typed("image/png", "\x89PNG\x00"), Message{Omitted: "binary", Size: 5}},
		"untyped":   {200, side{body: "\xff\xfe"}, Message{Omitted: "binary", Size: 2}},
		"gzip":      {200, encoded("gzip", gz.String()), Message{Body: `{"hello":"world"}`, Encoding: "gzip", Size: int64(gz.Len())}},
		"brotli":    {200, encoded("br", "zzz"), Message{Omitted: "encoded", Size: 3}},
		"events":    {200, typed("text/event-stream", "data: 1\n\n"), Message{Body: "data: 1\n\n", Size: 9}},
		"upgrade":   {101, side{}, Message{Omitted: "upgrade"}},
	} {
		r := recording(Options{})
		tap(t, r, "GET", "/", c.status, side{}, c.in)
		got := only(t, r).Response
		got.Headers, got.ContentType = nil, ""
		if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", c.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, c.want)
		}
		r.Close()
	}
}

func TestAppDownIsRecorded(t *testing.T) {
	r := recording(Options{})
	defer r.Close()
	tap(t, r, "GET", "/", 502, side{}, side{body: "Bad Gateway"})
	if e := only(t, r); !e.Failed() || e.Error == "" {
		t.Errorf("%+v", e)
	}
}

func TestRedaction(t *testing.T) {
	r := recording(Options{})
	defer r.Close()
	body := `{"user":"ada","password":"hunter2","nested":{"Token":{"a":[1,"}"]}}}`
	req, resp := typed("application/json", body), typed("application/json", body)
	req.headers["Authorization"], req.headers["Cookie"], resp.headers["Set-Cookie"] = []string{"Bearer xyz"}, []string{"k"}, []string{"s=1"}
	tap(t, r, "POST", "/login?token=abc&keep=1", 200, req, resp)
	e := only(t, r)
	if e.URL != "/login?token=%5Bredacted%5D&keep=1" {
		t.Errorf("url %q", e.URL)
	}
	for _, v := range []string{e.Request.Headers.Get("Authorization"), e.Request.Headers.Get("Cookie"), e.Response.Headers.Get("Set-Cookie")} {
		if v != Redacted {
			t.Errorf("header %q", v)
		}
	}
	want := `{"user":"ada","password":"[redacted]","nested":{"Token":"[redacted]"}}`
	if e.Request.Body != want || e.Response.Body != want {
		t.Errorf("bodies:\n %s\n %s", e.Request.Body, e.Response.Body)
	}
}

// With nothing configured, a sign-in leaves none of its secrets behind.
func TestSignInIsRedactedByDefault(t *testing.T) {
	r := recording(Options{})
	defer r.Close()
	loc := "http://idp/auth?client_id=app&response_type=code&state=SECRET1&nonce=SECRET2&scope=openid"
	resp := typed("text/html", `<a href="`+loc+`">Found</a>`)
	resp.headers["Location"] = []string{loc}
	tap(t, r, "GET", "/auth/login", 302, side{}, resp)
	req := side{headers: http.Header{"Referer": {"http://app/auth/callback?code=SECRET3&state=SECRET1"}}}
	tap(t, r, "GET", "/auth/callback?code=SECRET3&state=SECRET1", 302, req, side{})
	tap(t, r, "POST", "/token", 200, typed("application/x-www-form-urlencoded", "grant_type=authorization_code&code=SECRET3"), typed("application/json", `{"access_token":"SECRET4","expires_in":60}`))
	implicit := side{headers: http.Header{"Location": {"http://app/cb#access_token=SECRET5&token_type=bearer", "http://app/?x=1#/cb?id_token=SECRET6", "http://app/done#code=SECRET7"}}}
	tap(t, r, "GET", "/authorize", 302, side{}, implicit)
	tap(t, r, "GET", "/auth/callback?code=SECRET8", 302, side{}, side{})
	tap(t, r, "GET", "/back?code=SECRET9&iss=http://idp", 302, side{}, side{})
	tap(t, r, "GET", "/countries?code=GB", 200, side{}, side{})
	b, _ := json.Marshal(r.Store().List(Query{}))
	if strings.Contains(string(b), "SECRET") {
		t.Errorf("kept a secret: %s", b)
	}
	for _, want := range []string{"scope=openid", "client_id=app", `code=GB`, `\"expires_in\":60`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("lost %s: %s", want, b)
		}
	}
}

func TestRedactJSONAndForm(t *testing.T) {
	for in, want := range map[string]string{
		`{"password": "a\"b", "x": 1}`:     `{"password": "[redacted]", "x": 1}`,
		`[{"otp":1234},{"otp" : null}]`:    `[{"otp":"[redacted]"},{"otp" : "[redacted]"}]`,
		`{"note":"password","b":"otp:"}`:   `{"note":"password","b":"otp:"}`,
		`{"a":1,"password":"cut off mid-v`: `{"a":1,"password":"[redacted]"`,
		`{"password":{"deep":[1,2`:         `{"password":"[redacted]"`,
	} {
		if got := redactJSON(in, false); got != want {
			t.Errorf("redactJSON(%s)\n got %s\nwant %s", in, got, want)
		}
	}
	if got := redactForm("user=ada&password=x%20y&Otp=1&flag"); got != "user=ada&password=%5Bredacted%5D&Otp=%5Bredacted%5D&flag" {
		t.Errorf("redactForm: %s", got)
	}
}

func TestFileIsJSONLines(t *testing.T) {
	path := t.TempDir() + "/logs/http.jsonl"
	r := recording(Options{File: path})
	tap(t, r, "POST", "/", 200, typed("application/json", `{"a":1}`), side{})
	tap(t, r, "POST", "/", 200, typed("application/json", `{"a":2}`), side{})
	r.Close()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(b), []byte("\n"))
	if len(lines) != 2 || !bytes.Contains(lines[1], []byte(`"id":2`)) {
		t.Errorf("file:\n%s", b)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode())
	}
}

// A captured body is someone else's bytes going to a terminal: what a
// terminal would act on is shown escaped, never sent.
func TestFormatEscapesTerminalControls(t *testing.T) {
	evil := "ok\x1b[2J\x1b]0;pwned\x07\u009b31m\xff�"
	e := Exchange{ID: 1, Method: "GET", URL: "/x?q=\x1b[31m", Status: 200, Error: "boom\nfake line",
		Response: Message{Headers: http.Header{"X-Evil": {"a\x1b[1mb"}}, Body: evil, ContentType: "text/plain"}}
	for name, out := range map[string]string{"line": Line(e), "detail": Detail(e)} {
		// Byte-wise: ContainsAny would read the invalid \xff as U+FFFD,
		// which the output keeps on purpose.
		for _, ctl := range []string{"\x1b", "\x07", "\u009b", "\xff"} {
			if strings.Contains(out, ctl) {
				t.Errorf("%s keeps %q: %q", name, ctl, out)
			}
		}
		for _, want := range []string{`\x1b[2J`, `\x1b]0;pwned\x07`, `\x9b31m`, `\xff`, "�"} {
			if name == "detail" && !strings.Contains(out, want) {
				t.Errorf("detail lacks %q: %q", want, out)
			}
		}
	}
	if strings.Contains(Line(e), "\n") {
		t.Errorf("line has a newline: %q", Line(e))
	}
	if !strings.Contains(Detail(e), "HTTP 200") || !strings.Contains(Detail(e), "\n") {
		t.Errorf("detail lost its layout: %q", Detail(e))
	}
	// No response (the app was down): the request is shown, escaped too.
	down := Exchange{ID: 2, Method: "POST", URL: "/x\x1b[2J", Error: "dial \x1b]0;t\x07",
		Request: Message{Headers: http.Header{"X-Evil": {"\x1b[1m"}}, Body: "\x1b[31mred", ContentType: "text/plain"}}
	out := Detail(down)
	if strings.Contains(out, "\x1b") || strings.Contains(out, "\x07") || !strings.Contains(out, "no response") {
		t.Errorf("no-response detail: %q", out)
	}
}

func TestSecretsInOtherJSON(t *testing.T) {
	r := recording(Options{})
	defer r.Close()
	tap(t, r, "POST", "/api/auth/callback", 200, typed("application/json", `{"code":"abc","x":1}`), typed("application/x-ndjson", "{\"access_token\":\"abc\"}\n{\"code\":404}\n"))
	e := only(t, r)
	if e.Request.Body != `{"code":"[redacted]","x":1}` || e.Response.Body != "{\"access_token\":\"[redacted]\"}\n{\"code\":404}\n" {
		t.Errorf("callback: %q, ndjson: %q", e.Request.Body, e.Response.Body)
	}
	if got := redactJSON(`{"grant_type":"authorization_code","code":"abc"}`, false); got != `{"grant_type":"authorization_code","code":"[redacted]"}` {
		t.Errorf("token request: %s", got)
	}
	if got := redactJSON(`{"code":"GB","name":"x"}`, false); got != `{"code":"GB","name":"x"}` {
		t.Errorf("not a sign-in: %s", got)
	}
}

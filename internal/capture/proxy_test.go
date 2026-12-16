package capture

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// setup runs backend behind a proxy and returns the proxy and its URL.
func setup(t *testing.T, backend http.Handler, opts Options) (*Proxy, string) {
	t.Helper()
	app := httptest.NewServer(backend)
	t.Cleanup(app.Close)
	opts.Target = app.Listener.Addr().(*net.TCPAddr).Port
	p := New(opts)
	p.Ready()
	front := httptest.NewServer(p)
	t.Cleanup(front.Close)
	t.Cleanup(p.Close)
	return p, front.URL
}

// raw is a client that leaves Content-Encoding alone, as a browser's fetch
// would not, so the test sees the bytes on the wire.
var raw = &http.Client{Transport: &http.Transport{DisableCompression: true}, Timeout: 10 * time.Second}

func echo() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "session=s3cret")
		w.Header().Set("X-Host", r.Host)
		w.WriteHeader(http.StatusCreated)
		w.Write(b)
	})
}

func post(t *testing.T, url, ct, body string, hdr ...string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", url, strings.NewReader(body))
	req.Header.Set("Content-Type", ct)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := raw.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func TestPassThroughWhenCaptureOff(t *testing.T) {
	p, url := setup(t, echo(), Options{})
	resp, body := post(t, url+"/api/x", "application/json", `{"a":1}`)
	if resp.StatusCode != 201 || body != `{"a":1}` {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
	if resp.Header.Get("Set-Cookie") != "session=s3cret" {
		t.Error("the client must see headers unredacted")
	}
	if n := p.Store().Len(); n != 0 {
		t.Errorf("recorded %d exchanges with capture off", n)
	}
}

func TestCaptureRecordsExchange(t *testing.T) {
	p, url := setup(t, echo(), Options{Capture: true})
	p.SetBuild(7)
	resp, body := post(t, url+"/api/users?x=1", "application/json", `{"name":"ada"}`, "X-Req", "yes")
	if resp.StatusCode != 201 || body != `{"name":"ada"}` {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
	exs := p.Store().List(Query{})
	if len(exs) != 1 {
		t.Fatalf("recorded %d", len(exs))
	}
	e := exs[0]
	if e.ID != 1 || e.Build != 7 || e.Method != "POST" || e.URL != "/api/users?x=1" || e.Status != 201 {
		t.Errorf("exchange %+v", e)
	}
	if e.Request.Body != `{"name":"ada"}` || e.Request.Size != 14 || e.Request.Headers.Get("X-Req") != "yes" {
		t.Errorf("request %+v", e.Request)
	}
	if e.Response.Body != `{"name":"ada"}` || e.Response.Size != 14 || e.Response.ContentType != "application/json" {
		t.Errorf("response %+v", e.Response)
	}
	if h := e.Response.Headers.Get("X-Host"); !strings.HasPrefix(h, "127.0.0.1:") || strings.HasSuffix(h, ":"+strconv.Itoa(p.opts.Target)) {
		t.Errorf("the app should see the client's Host, got %q", h)
	}
	if e.DurationMs <= 0 || e.Time.IsZero() {
		t.Errorf("timing %v %v", e.DurationMs, e.Time)
	}
}

func TestTruncation(t *testing.T) {
	big := strings.Repeat("x", 100)
	p, url := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, big)
	}), Options{Capture: true, MaxBody: 16})
	_, body := post(t, url, "text/plain", big)
	if body != big {
		t.Fatalf("the client got %d bytes, want all 100", len(body))
	}
	e := p.Store().List(Query{})[0]
	for name, m := range map[string]Message{"request": e.Request, "response": e.Response} {
		if len(m.Body) != 16 || !m.Truncated || m.Size != 100 {
			t.Errorf("%s: %d bytes, truncated %v, size %d", name, len(m.Body), m.Truncated, m.Size)
		}
	}
}

func TestBinaryBodyNotKept(t *testing.T) {
	p, url := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write([]byte{0x89, 'P', 'N', 'G', 0, 1, 2})
	}), Options{Capture: true})
	post(t, url, "application/octet-stream", "\x00\x01")
	e := p.Store().List(Query{})[0]
	if e.Response.Body != "" || e.Response.Omitted != "binary" || e.Response.Size != 7 {
		t.Errorf("response %+v", e.Response)
	}
	if e.Request.Body != "" || e.Request.Omitted != "binary" || e.Request.Size != 2 {
		t.Errorf("request %+v", e.Request)
	}
}

func TestRedaction(t *testing.T) {
	p, url := setup(t, echo(), Options{Capture: true, RedactHeaders: []string{"X-Api-Key"}, RedactFields: []string{"password", "token"}})
	resp, body := post(t, url+"/login?token=abc&keep=1", "application/json", `{"user":"ada","password":"hunter2","nested":{"Token":{"a":[1,"}"]}}}`,
		"Authorization", "Bearer xyz", "X-Api-Key", "k")
	if !strings.Contains(body, "hunter2") || resp.Header.Get("Set-Cookie") == Redacted {
		t.Fatal("redaction must not touch what the client and app see")
	}
	e := p.Store().List(Query{})[0]
	if e.URL != "/login?token=%5Bredacted%5D&keep=1" {
		t.Errorf("url %q", e.URL)
	}
	if e.Request.Headers.Get("Authorization") != Redacted || e.Request.Headers.Get("X-Api-Key") != Redacted {
		t.Errorf("request headers %v", e.Request.Headers)
	}
	if e.Response.Headers.Get("Set-Cookie") != Redacted {
		t.Errorf("response headers %v", e.Response.Headers)
	}
	want := `{"user":"ada","password":"[redacted]","nested":{"Token":"[redacted]"}}`
	if e.Request.Body != want || e.Response.Body != want {
		t.Errorf("bodies:\n %s\n %s", e.Request.Body, e.Response.Body)
	}
}

func TestRedactJSONAndForm(t *testing.T) {
	fields := lowerSet([]string{"password", "pin"})
	for in, want := range map[string]string{
		`{"password": "a\"b", "x": 1}`:     `{"password": "[redacted]", "x": 1}`,
		`[{"pin":1234},{"pin" : null}]`:    `[{"pin":"[redacted]"},{"pin" : "[redacted]"}]`,
		`{"note":"password","b":"pin:"}`:   `{"note":"password","b":"pin:"}`,
		`{"a":1,"password":"cut off mid-v`: `{"a":1,"password":"[redacted]"`,
		`{"password":{"deep":[1,2`:         `{"password":"[redacted]"`,
	} {
		if got := redactJSON(in, fields); got != want {
			t.Errorf("redactJSON(%s)\n got %s\nwant %s", in, got, want)
		}
	}
	if got := redactForm("user=ada&password=x%20y&Pin=1&flag", fields); got != "user=ada&password=%5Bredacted%5D&Pin=%5Bredacted%5D&flag" {
		t.Errorf("redactForm: %s", got)
	}
}

func TestGzipDecodedForRecordOnly(t *testing.T) {
	const text = `{"hello":"world"}`
	p, url := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		zw := gzip.NewWriter(w)
		io.WriteString(zw, text)
		zw.Close()
	}), Options{Capture: true})
	resp, body := post(t, url, "text/plain", "")
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatal("the client should get the gzip encoding")
	}
	zr, err := gzip.NewReader(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(zr); string(b) != text {
		t.Fatalf("client body %q", b)
	}
	e := p.Store().List(Query{})[0]
	if e.Response.Body != text || e.Response.Encoding != "gzip" || e.Response.Size != int64(len(body)) || e.Response.Truncated {
		t.Errorf("response %+v", e.Response)
	}
}

func TestStreamIsNotBuffered(t *testing.T) {
	release := make(chan struct{})
	p, url := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		<-release
		io.WriteString(w, "data: two\n\n")
	}), Options{Capture: true})
	defer close(release)
	resp, err := raw.Get(url + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || line != "data: one\n" {
		t.Fatalf("first event: %q %v", line, err)
	}
	// The stream is still open, and already recorded, headers only.
	exs := p.Store().List(Query{})
	if len(exs) != 1 || exs[0].Response.Omitted != "stream" || exs[0].Response.Body != "" || exs[0].Status != 200 {
		t.Fatalf("recorded %+v", exs)
	}
}

func TestUpgradePassesThrough(t *testing.T) {
	p, url := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
		brw.Flush()
		line, _ := brw.ReadString('\n')
		brw.WriteString("echo " + line)
		brw.Flush()
	}), Options{Capture: true})
	conn, err := net.Dial("tcp", strings.TrimPrefix(url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	io.WriteString(conn, "GET /ws HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != 101 {
		t.Fatalf("upgrade: %v %v", resp, err)
	}
	io.WriteString(conn, "hi\n")
	if l, _ := br.ReadString('\n'); l != "echo hi\n" {
		t.Fatalf("over the upgraded connection: %q", l)
	}
	exs := p.Store().List(Query{})
	if len(exs) != 1 || exs[0].Status != 101 || exs[0].Response.Omitted != "upgrade" {
		t.Fatalf("recorded %+v", exs)
	}
}

func TestToggleUnderLoad(t *testing.T) {
	p, url := setup(t, echo(), Options{})
	var wg sync.WaitGroup
	stop := make(chan struct{})
	var mu sync.Mutex
	var sent int
	for range 8 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				resp, err := raw.Post(url+"/x", "application/json", strings.NewReader(`{"n":1}`))
				if err != nil {
					t.Error(err)
					return
				}
				b, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != 201 || string(b) != `{"n":1}` {
					t.Errorf("got %d %q", resp.StatusCode, b)
					return
				}
				mu.Lock()
				sent++
				mu.Unlock()
			}
		})
	}
	for i := range 50 {
		p.SetCapture(i%2 == 0)
		time.Sleep(2 * time.Millisecond)
	}
	close(stop)
	wg.Wait()
	n := p.Store().Len()
	if n == 0 || n >= sent {
		t.Errorf("recorded %d of %d; want some, not all", n, sent)
	}
	for _, e := range p.Store().List(Query{}) {
		if e.Status != 201 || e.Request.Body != `{"n":1}` || e.Response.Body != `{"n":1}` {
			t.Fatalf("a torn record: %+v", e)
		}
	}
}

func TestHoldDuringRestart(t *testing.T) {
	p, url := setup(t, echo(), Options{Capture: true, Hold: 5 * time.Second})
	p.Hold()
	done := make(chan int, 1)
	go func() {
		resp, err := raw.Post(url, "application/json", strings.NewReader("{}"))
		if err != nil {
			done <- 0
			return
		}
		resp.Body.Close()
		done <- resp.StatusCode
	}()
	select {
	case code := <-done:
		t.Fatalf("answered %d while held", code)
	case <-time.After(150 * time.Millisecond):
	}
	p.Ready()
	select {
	case code := <-done:
		if code != 201 {
			t.Fatalf("after Ready: %d", code)
		}
		if e := p.Store().List(Query{})[0]; e.HeldMs < 100 || e.Status != 201 {
			t.Errorf("recorded %+v", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still held after Ready")
	}
}

func TestHoldTimesOutAndOffline(t *testing.T) {
	p, url := setup(t, echo(), Options{Capture: true, Hold: 100 * time.Millisecond})
	p.Hold()
	t0 := time.Now()
	resp, body := post(t, url, "application/json", "{}")
	if resp.StatusCode != 503 || time.Since(t0) < 100*time.Millisecond || !strings.Contains(body, "restarting") {
		t.Errorf("held past the bound: %d %q after %v", resp.StatusCode, body, time.Since(t0))
	}
	p.Offline("flashpoint: the API build failed")
	resp, body = post(t, url, "application/json", "{}")
	if resp.StatusCode != 503 || body != "flashpoint: the API build failed" || resp.Header.Get("X-Flashpoint") != "offline" {
		t.Errorf("offline: %d %q", resp.StatusCode, body)
	}
	exs := p.Store().List(Query{Failed: true})
	if len(exs) != 2 || exs[1].Error != "api offline" || exs[1].Response.Body != "flashpoint: the API build failed" {
		t.Errorf("recorded %+v", exs)
	}
}

func TestAppDownIsRecorded(t *testing.T) {
	// Point the proxy at a port nothing listens on.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	q := New(Options{Target: port, Capture: true})
	q.Ready()
	defer q.Close()
	front := httptest.NewServer(q)
	defer front.Close()
	resp, _ := post(t, front.URL, "text/plain", "x")
	if resp.StatusCode != 502 {
		t.Fatalf("got %d", resp.StatusCode)
	}
	e := q.Store().List(Query{})[0]
	if e.Status != 502 || e.Error == "" || !e.Failed() {
		t.Errorf("recorded %+v", e)
	}
}

func TestFileIsJSONLines(t *testing.T) {
	path := t.TempDir() + "/logs/http.jsonl"
	p, url := setup(t, echo(), Options{Capture: true, File: path})
	post(t, url, "application/json", `{"a":1}`)
	post(t, url, "application/json", `{"a":2}`)
	p.Close()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(b), []byte("\n"))
	if len(lines) != 2 || !bytes.Contains(lines[1], []byte(`"id":2`)) {
		t.Errorf("file:\n%s", b)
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

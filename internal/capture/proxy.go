package capture

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"sync/atomic"
	"time"
)

// Proxy forwards to the app on its internal port, records exchanges while
// capture is on, and holds requests while the app restarts. Its methods
// are safe for concurrent use, and do nothing on a nil Proxy, so a runner
// without one need not check.
type Proxy struct {
	opts    Options
	rp      *httputil.ReverseProxy
	tr      *http.Transport
	store   *Store
	capture atomic.Bool
	build   atomic.Int64
	gate    gate
}

// New returns a proxy to localhost:opts.Target. It starts holding
// requests, as the first build has not run yet; call Ready once the app
// answers.
func New(opts Options) *Proxy {
	if opts.MaxBody <= 0 {
		opts.MaxBody = 64 << 10
	}
	if opts.Hold <= 0 {
		opts.Hold = 15 * time.Second
	}
	target := &url.URL{Scheme: "http", Host: net.JoinHostPort("localhost", strconv.Itoa(opts.Target))}
	tr := &http.Transport{
		// Not ProxyFromEnvironment: an HTTP_PROXY in the shell must not
		// send the app's traffic elsewhere.
		Proxy:       nil,
		DialContext: (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		// Pass Accept-Encoding through and the response as it came: the
		// client must see what the app sent.
		DisableCompression:  true,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
	}
	p := &Proxy{opts: opts, tr: tr, store: newStore(opts)}
	p.capture.Store(opts.Capture)
	p.rp = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			// The app sees the Host it would without the proxy.
			r.Out.Host = r.In.Host
			r.SetXForwarded()
		},
		Transport:      tr,
		ModifyResponse: p.modifyResponse,
		ErrorHandler:   p.errorHandler,
		// ReverseProxy would log to stderr, under the TUI; errors are
		// answered and, when capturing, recorded instead.
		ErrorLog: log.New(io.Discard, "", 0),
	}
	p.gate.set(stateHold, "")
	return p
}

// Store is where the exchanges are kept.
func (p *Proxy) Store() *Store {
	if p == nil {
		return nil
	}
	return p.store
}

// Close flushes and closes the exchange file.
func (p *Proxy) Close() {
	if p == nil {
		return
	}
	p.gate.set(stateOffline, "flashpoint is stopping")
	p.tr.CloseIdleConnections()
	p.store.close()
}

// SetCapture switches capture on or off. Requests already in flight keep
// the state they started with.
func (p *Proxy) SetCapture(on bool) {
	if p != nil {
		p.capture.Store(on)
	}
}

// Capturing reports whether capture is on.
func (p *Proxy) Capturing() bool { return p != nil && p.capture.Load() }

// SetBuild sets the build number new exchanges are stamped with.
func (p *Proxy) SetBuild(n int) {
	if p != nil {
		p.build.Store(int64(n))
	}
}

// Hold makes new requests wait, up to Options.Hold, for Ready or Offline:
// the app is restarting.
func (p *Proxy) Hold() {
	if p != nil {
		p.gate.set(stateHold, "")
	}
}

// Ready lets requests through to the app.
func (p *Proxy) Ready() {
	if p != nil {
		// Connections to the old process are dead.
		p.tr.CloseIdleConnections()
		p.gate.set(stateReady, "")
	}
}

// Offline answers every request with a 503 and body until the next Hold
// or Ready: no app is running.
func (p *Proxy) Offline(body string) {
	if p != nil {
		p.gate.set(stateOffline, body)
	}
}

// ServeHTTP implements http.Handler.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	capturing := p.capture.Load()
	var rec *record
	if capturing {
		rec = p.begin(r)
		r = r.WithContext(context.WithValue(r.Context(), recKey{}, rec))
		rec.wrapRequestBody(r)
	}
	ok, body := p.gate.wait(r.Context(), p.opts.Hold)
	if rec != nil {
		if held := time.Since(rec.start); held >= time.Millisecond {
			rec.ex.HeldMs = float64(held.Microseconds()) / 1000
		}
	}
	if !ok {
		if r.Context().Err() != nil {
			if rec != nil {
				rec.fail("the client went away while the API restarted")
				p.finish(rec)
			}
			return
		}
		offline(w, body)
		if rec != nil {
			rec.ex.Status = http.StatusServiceUnavailable
			rec.ex.Error = "api offline"
			rec.ex.Response.Headers = w.Header().Clone()
			rec.ex.Response.ContentType = w.Header().Get("Content-Type")
			rec.ex.Response.Body = body
			rec.ex.Response.Size = int64(len(body))
			p.finish(rec)
		}
		return
	}
	p.rp.ServeHTTP(w, r)
	if rec != nil && !rec.done {
		p.finish(rec)
	}
}

// offline is the 503 the runner's own offline page sends.
func offline(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Retry-After", "1")
	w.Header().Set("X-Flashpoint", "offline")
	w.WriteHeader(http.StatusServiceUnavailable)
	w.Write([]byte(body))
}

type recKey struct{}

func recordOf(ctx context.Context) *record {
	r, _ := ctx.Value(recKey{}).(*record)
	return r
}

func (p *Proxy) modifyResponse(resp *http.Response) error {
	rec := recordOf(resp.Request.Context())
	if rec == nil {
		return nil
	}
	rec.response(resp)
	if rec.streaming {
		// Record now: a stream or an upgraded connection may never end,
		// and its body is not ours to keep.
		p.finish(rec)
	}
	return nil
}

func (p *Proxy) errorHandler(w http.ResponseWriter, r *http.Request, err error) {
	if rec := recordOf(r.Context()); rec != nil {
		rec.fail(err.Error())
		if errors.Is(err, context.Canceled) {
			rec.ex.Error = "the client went away: " + err.Error()
		}
	}
	if r.Context().Err() != nil {
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Flashpoint", "proxy-error")
	w.WriteHeader(http.StatusBadGateway)
	w.Write([]byte("flashpoint: the API did not answer: " + err.Error() + "\n"))
	if rec := recordOf(r.Context()); rec != nil {
		rec.ex.Status = http.StatusBadGateway
	}
}

func (p *Proxy) finish(rec *record) {
	rec.done = true
	ex := rec.finish(p.opts.MaxBody)
	redact(&ex, p.store.redactHeaders, p.store.redactFields)
	p.store.add(ex)
}

package daemon

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/danielloader/flashpoint/internal/config"
)

// The router gives every worktree hostnames on one port, so a browser
// keeps each worktree's cookies apart (they ignore the port, not the host)
// and a person need not know any of the pool's ports:
//
//	<name>.localhost           the web dev server (the API without one)
//	api.<name>.localhost       the public API port
//	<port>.<name>.localhost    a [ports] entry, "_" written "-"
//	localhost                  a page listing every worktree
//
// Browsers and curl resolve *.localhost to loopback themselves.

// listenRouter binds the router's port on 127.0.0.1 and ::1: *.localhost
// resolves to either, depending on the resolver.
func listenRouter(port int) ([]net.Listener, error) {
	v4, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	lns := []net.Listener{v4}
	if v6, err := net.Listen("tcp", net.JoinHostPort("::1", strconv.Itoa(port))); err == nil {
		lns = append(lns, v6)
	}
	return lns, nil
}

// serveRouter answers on lns until ctx ends.
func (d *Daemon) serveRouter(ctx context.Context, lns []net.Listener) {
	srv := &http.Server{Handler: d.router(), ReadHeaderTimeout: 10 * time.Second}
	for _, ln := range lns {
		go srv.Serve(ln)
	}
	go func() {
		<-ctx.Done()
		srv.Close()
	}()
}

// loopbackName reports whether host (with or without a port) is localhost,
// a *.localhost name, or a loopback address.
func loopbackName(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// errNoRoute is a hostname that names no worktree or server.
var errNoRoute = errors.New("no route")

// route finds the port host names: the worktree, and which of its servers.
func (d *Daemon) route(host string) (name string, port int, err error) {
	if h, _, splitErr := net.SplitHostPort(host); splitErr == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	rest, ok := strings.CutSuffix(host, ".localhost")
	if !ok || rest == "" {
		return "", 0, errNoRoute
	}
	labels := strings.Split(rest, ".")
	name, sub := labels[len(labels)-1], strings.Join(labels[:len(labels)-1], ".")
	d.mu.Lock()
	w := d.wts[name]
	d.mu.Unlock()
	if w == nil {
		return name, 0, errNoRoute
	}
	switch sub {
	case "":
		if w.plan.Web != nil {
			return name, w.plan.Web.Port, nil
		}
		return name, w.plan.APIPort, nil
	case "api":
		return name, w.plan.APIPort, nil
	}
	for n, p := range w.plan.Ports {
		if config.RouteLabel(n) == sub {
			return name, p, nil
		}
	}
	return name, 0, errNoRoute
}

func (d *Daemon) router() http.Handler {
	transport := &http.Transport{
		Proxy:               nil, // never through a system proxy: these are loopback ports
		DialContext:         dialLoopback,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only loopback names: a page whose own domain rebinds to
		// 127.0.0.1 sends its own Host, and must learn nothing here.
		if !loopbackName(r.Host) {
			http.Error(w, "flashpoint's router answers only localhost and *.localhost", http.StatusMisdirectedRequest)
			return
		}
		name, port, err := d.route(r.Host)
		if err != nil {
			code := http.StatusNotFound
			if name == "" {
				code = http.StatusOK
			}
			d.index(w, r, code, name)
			return
		}
		target := &url.URL{Scheme: "http", Host: net.JoinHostPort(loopbackHost, strconv.Itoa(port))}
		proxy := &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(target)
				// The app sees the hostname the browser used, so its
				// redirects and cookies stay on it.
				pr.Out.Host = pr.In.Host
				pr.SetXForwarded()
			},
			Transport:     transport,
			FlushInterval: -1, // stream: server-sent events and the like
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusBadGateway)
				fmt.Fprintf(w, "flashpoint: %s is up, but nothing answers on its port %d yet (%v).\n"+
					"It may be building or restarting; flashpoint ls shows its state.\n", name, port, err)
			},
		}
		proxy.ServeHTTP(w, r)
	})
}

// loopbackHost stands for "127.0.0.1, else ::1" in a target URL.
const loopbackHost = "loopback.flashpoint"

// dialLoopback reaches a server on either loopback address: a Go server
// often binds 127.0.0.1, while Node (so Vite) resolves localhost to ::1 and
// binds only that.
func dialLoopback(ctx context.Context, network, addr string) (net.Conn, error) {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	d := net.Dialer{Timeout: 5 * time.Second}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", port))
	if err == nil {
		return c, nil
	}
	if c, err6 := d.DialContext(ctx, "tcp", net.JoinHostPort("::1", port)); err6 == nil {
		return c, nil
	}
	return nil, err
}

var indexPage = template.Must(template.New("index").Parse(`<!doctype html>
<meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>flashpoint</title>
<style>
body{font:15px/1.5 -apple-system,BlinkMacSystemFont,sans-serif;max-width:860px;margin:40px auto;padding:0 16px;color:#17202b;background:#f4f6f8}
h1{font-size:20px} table{border-collapse:collapse;width:100%;background:#fff} td,th{padding:8px 10px;border-bottom:1px solid #dde3ea;text-align:left;vertical-align:top}
th{font-size:12px;text-transform:uppercase;letter-spacing:.05em;color:#5b6878} code,a{font-family:ui-monospace,Menlo,monospace;font-size:13px}
.miss{background:#fde8e6;padding:10px 14px;border-radius:6px}
@media (prefers-color-scheme:dark){body{background:#12171d;color:#e3e8ee}table{background:#1a2129}td,th{border-color:#35414e}.miss{background:#3a1f1c}a{color:#4fc3c7}}
</style>
<h1>⚡ flashpoint</h1>
{{if .Missing}}<p class="miss">No worktree serves <code>{{.Host}}</code>.{{if .Name}} Is <code>{{.Name}}</code> up? <code>flashpoint up</code> in it starts it.{{end}}</p>{{end}}
{{if .Rows}}<table><tr><th>Worktree</th><th>API</th><th>Web</th><th>Routes</th></tr>
{{range .Rows}}<tr><td><b>{{.Name}}</b><br><small>{{.Root}}</small></td><td>{{.API}}</td><td>{{.Web}}</td><td>{{range .Links}}<a href="{{.}}">{{.}}</a><br>{{end}}</td></tr>
{{end}}</table>{{else}}<p>No worktrees are up. Run <code>flashpoint up</code> in one.</p>{{end}}
`))

// index lists every worktree and its routes.
func (d *Daemon) index(w http.ResponseWriter, r *http.Request, code int, name string) {
	type row struct {
		Name, Root, API, Web string
		Links                []string
	}
	var rows []row
	for _, in := range d.List() {
		d.mu.Lock()
		wt := d.wts[in.Name]
		d.mu.Unlock()
		if wt == nil {
			continue
		}
		u := wt.plan.URLs(in.Name, d.routerPort)
		links := []string{u.API}
		if u.Web != "" {
			links = append([]string{u.Web}, links...)
		}
		for _, n := range slices.Sorted(maps.Keys(u.Ports)) {
			links = append(links, u.Ports[n])
		}
		web := "-"
		if in.Status.Web != nil {
			web = in.Status.Web.State
		}
		rows = append(rows, row{Name: in.Name, Root: in.Root, API: in.Status.API.State, Web: web, Links: links})
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	indexPage.Execute(w, map[string]any{"Rows": rows, "Missing": code == http.StatusNotFound, "Host": r.Host, "Name": name})
}

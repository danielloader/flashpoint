package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/danielloader/flashpoint/internal/config"
	"github.com/danielloader/flashpoint/internal/runner"
)

// The gateway is one Traefik container that gives every worktree hostnames
// on ports they all share, so nobody needs to know any other port and a
// browser keeps each worktree's cookies apart:
//
//	<name>.localhost             the web dev server (the API without one)
//	api.<name>.localhost         the API
//	<port>.<name>.localhost      a [ports] entry, "_" written "-"
//	<service>.<name>.localhost   a compose service; Postgres on its own port
//	localhost                    a page listing every worktree
//
// Those are for people. A stack's own processes use localhost ports, and
// 127.0.0.1/_flashpoint/<name> for the API, as most programs cannot resolve
// a *.localhost name without the network's help.
//
// Traefik fetches its routes from the daemon every second. It reaches every
// server, containers included, on the port it has on this machine, so it
// needs neither the stacks' networks nor the Docker socket. How it reaches
// this machine depends on where Docker runs:
//
//   - macOS: Docker is in a virtual machine, whose host.docker.internal
//     leads to this machine's 127.0.0.1.
//   - Linux: Docker is on this machine, but a container has a network of its
//     own, from which 127.0.0.1 is out of reach. So Traefik shares this
//     machine's network.
type gateway struct {
	d       *Daemon
	project string // its compose project
	file    string
	token   string // in every path of the daemon's listener
	ln      net.Listener
	ports   config.Gateway
	host    string       // this machine's 127.0.0.1, as Traefik names it
	either  string       // this machine's 127.0.0.1 or ::1, for a dev server
	shares  bool         // Traefik shares this machine's network
	ipv6    bool         // this machine has ::1
	gen     atomic.Int64 // the routes' version, which settle waits for
}

const (
	traefikImage = "traefik:v3.8.3"
)

// gatewayImage lets a machine use its own mirror of the image.
func gatewayImage() string {
	if v := os.Getenv("FLASHPOINT_GATEWAY_IMAGE"); v != "" {
		return v
	}
	return traefikImage
}

// openGateway starts Traefik. Without Docker, or with the port taken, it
// returns an error and worktrees get localhost ports instead.
func (d *Daemon) openGateway(ctx context.Context) (*gateway, error) {
	g := &gateway{d: d, project: "flashpoint-gateway", file: filepath.Join(d.opts.StateDir, "gateway.yaml"), token: rand.Text()}
	g.reach(runtime.GOOS)
	if d.opts.GatewayProject != "" {
		g.project = d.opts.GatewayProject
	}
	// One left by a daemon that was killed holds the ports, and has backed
	// off from fetching its routes.
	if err := g.docker(ctx, "compose", "-p", g.project, "down", "--remove-orphans"); err != nil {
		return nil, err
	}
	if !runner.PortFree(d.opts.RouterPort) {
		return nil, fmt.Errorf("port %d is in use; pick another with flashpoint daemon --router-port", d.opts.RouterPort)
	}
	g.ports = config.Gateway{Web: d.opts.RouterPort, IPv4Only: !g.shares}
	for _, p := range []int{d.opts.PostgresPort, 15432, 25432} {
		if p > 0 && runner.PortFree(p) {
			g.ports.Postgres = p
			break
		}
	}
	if g.ports.Postgres == 0 {
		return nil, fmt.Errorf("port %d is in use, and so are 15432 and 25432; pick another with flashpoint daemon --postgres-port", d.opts.PostgresPort)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	g.ln = ln
	go (&http.Server{Handler: g.handler(), ReadHeaderTimeout: 5 * time.Second}).Serve(ln)
	if err := os.WriteFile(g.file, g.compose(), 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	d.logf("starting the gateway (%s); the first time, Docker downloads it", gatewayImage())
	err = g.docker(ctx, "compose", "-p", g.project, "-f", g.file, "up", "-d")
	if err == nil {
		err = g.settle(ctx)
	}
	if err != nil {
		g.close()
		return nil, err
	}
	return g, nil
}

// reach decides how Traefik reaches this machine.
func (g *gateway) reach(goos string) {
	g.host, g.either, g.shares = "host.docker.internal", "host.docker.internal", false
	if goos == "linux" {
		// What flashpoint knows to be on 127.0.0.1 is asked for there: on
		// ::1, someone else could be listening on the same port.
		g.host, g.either, g.shares = "127.0.0.1", "localhost", true
	}
	if ln, err := net.Listen("tcp", "[::1]:0"); err == nil {
		ln.Close()
		g.ipv6 = true
	}
}

func (g *gateway) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := g.docker(ctx, "compose", "-p", g.project, "down", "--remove-orphans"); err != nil {
		g.d.logf("gateway: %v", err)
	}
	g.ln.Close()
}

// own is the daemon's listener as Traefik reaches it.
func (g *gateway) own() string {
	return "http://" + net.JoinHostPort(g.host, strconv.Itoa(g.ln.Addr().(*net.TCPAddr).Port))
}

// entryPoints are the names of the port's entry points: one for each address
// when Traefik listens on this machine itself.
func (g *gateway) entryPoints(name string) []string {
	if g.shares && g.ipv6 {
		return []string{name, name + "6"}
	}
	return []string{name}
}

func (g *gateway) compose() []byte {
	// In the environment, not in arguments: on Linux any user of this machine
	// can read a container's arguments, and these hold the token.
	env := map[string]string{
		"TRAEFIK_PROVIDERS_HTTP_ENDPOINT":             g.own() + "/" + g.token + "/rules",
		"TRAEFIK_PROVIDERS_HTTP_POLLINTERVAL":         "1s",
		"TRAEFIK_PROVIDERS_PROVIDERSTHROTTLEDURATION": "100ms",
		"TRAEFIK_GLOBAL_SENDANONYMOUSUSAGE":           "false",
		"TRAEFIK_GLOBAL_CHECKNEWVERSION":              "false",
	}
	listen := func(name, addr string) { env["TRAEFIK_ENTRYPOINTS_"+strings.ToUpper(name)+"_ADDRESS"] = addr }
	var ports []string
	for _, e := range []struct {
		name         string
		inside, port int
	}{{"web", 8000, g.ports.Web}, {"postgres", 5432, g.ports.Postgres}} {
		if g.shares {
			// This machine's own addresses, so nobody else can connect.
			listen(e.name, fmt.Sprintf("127.0.0.1:%d", e.port))
			if g.ipv6 {
				listen(e.name+"6", fmt.Sprintf("[::1]:%d", e.port))
			}
			continue
		}
		listen(e.name, fmt.Sprintf(":%d", e.inside))
		ports = append(ports, fmt.Sprintf("127.0.0.1:%d:%d", e.port, e.inside))
		if g.ipv6 {
			ports = append(ports, fmt.Sprintf("[::1]:%d:%d", e.port, e.inside))
		}
	}
	service := obj{"image": gatewayImage(), "environment": env}
	if g.shares {
		service["network_mode"] = "host"
	} else {
		service["ports"] = ports
		service["extra_hosts"] = []string{g.host + ":host-gateway"}
	}
	// JSON is YAML too.
	b, _ := json.MarshalIndent(obj{"services": obj{"traefik": service}}, "", "  ")
	return append([]byte("# Written by flashpoint; do not edit.\n"), b...)
}

// docker runs a docker command, whose output is only worth showing when it
// fails.
func (g *gateway) docker(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Dir = g.d.opts.StateDir
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return errors.New("docker is not installed")
		}
		return fmt.Errorf("docker %s: %s", args[0], strings.TrimSpace(out.String()))
	}
	return nil
}

// settle returns once Traefik serves the routes as they are now. Every
// version of the routes has a hostname of its own, so asking for the latest
// shows whether Traefik has it. Change the routes before calling it.
func (g *gateway) settle(ctx context.Context) error {
	g.gen.Add(1)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	for {
		gen := g.gen.Load()
		req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("http://127.0.0.1:%d/%s/ping", g.ports.Web, g.token), nil)
		req.Host = genHost(gen)
		if resp, err := c.Do(req); err == nil {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 64))
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK && string(b) == strconv.FormatInt(gen, 10) {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return errors.New("Traefik did not take up the new routes in time; docker logs " + g.project + "-traefik-1 may say why")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// versionHeader carries the version of the routes that a request came by.
const versionHeader = "X-Flashpoint-Version"

func genHost(gen int64) string { return fmt.Sprintf("v%d.flashpoint.localhost", gen) }

// handler answers Traefik (paths under the token) and, for any hostname no
// route matches, a browser.
func (g *gateway) handler() http.Handler {
	own := "/" + g.token + "/"
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+own+"rules", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, g.routes())
	})
	mux.HandleFunc("GET "+own+"ping", func(w http.ResponseWriter, r *http.Request) {
		// The version's own route adds the header; the catch-all, which
		// also brings this hostname here, does not.
		fmt.Fprint(w, r.Header.Get(versionHeader))
	})
	mux.HandleFunc("POST "+own+"tap/{name}", func(w http.ResponseWriter, r *http.Request) {
		g.d.mu.Lock()
		wt := g.d.wts[r.PathValue("name")]
		g.d.mu.Unlock()
		if wt == nil || wt.rec == nil {
			http.Error(w, "no such worktree", http.StatusNotFound)
			return
		}
		if err := wt.rec.Tap(r.Body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
	})
	mux.HandleFunc("/", g.d.index)
	return mux
}

type obj = map[string]any

// routes is Traefik's dynamic configuration.
func (g *gateway) routes() obj {
	d := g.d
	server := func(url string) obj { return obj{"loadBalancer": obj{"servers": []obj{{"url": url}}}} }
	here := func(port int) obj { return server(fmt.Sprintf("http://%s:%d", g.either, port)) }
	// The API gets a new connection for each request. Traefik does not retry
	// what it has already sent, so a request on a connection kept open would
	// be lost if a restart closed it just then.
	fresh := func(port int) obj {
		o := here(port)
		o["loadBalancer"].(obj)["serversTransport"] = "fresh"
		return o
	}
	container := func(port int) obj { return server(fmt.Sprintf("http://%s:%d", g.host, port)) }
	// Read before the routes: they are then at least as new as it says.
	gen := g.gen.Load()
	routers := obj{
		// What no other route matches: the listing, or why there is none.
		"flashpoint": obj{"rule": "PathPrefix(`/`)", "priority": 1, "service": "flashpoint"},
		"version":    obj{"rule": "Host(`" + genHost(gen) + "`)", "service": "flashpoint", "middlewares": []string{"version"}},
	}
	services := obj{"flashpoint": server(g.own())}
	middlewares := obj{
		"version": obj{"headers": obj{"customRequestHeaders": obj{versionHeader: strconv.FormatInt(gen, 10)}}},
		// Between one build of the API and the next nothing listens for a
		// moment; try again rather than fail the request.
		"restart": obj{"retry": obj{"attempts": 40, "initialInterval": "100ms"}},
	}
	tcpRouters, tcpServices := obj{}, obj{}

	d.mu.Lock()
	defer d.mu.Unlock()
	for name, w := range d.wts {
		add := func(sub string, service obj, mw ...string) {
			id := name + "--" + sub
			r := obj{"rule": "Host(`" + config.RouteHost(name, sub) + "`)", "service": id}
			if len(mw) > 0 {
				r["middlewares"] = mw
			}
			routers[id], services[id] = r, service
		}
		api := []string{"restart"}
		if w.rec.Capturing() {
			to := obj{"service": "flashpoint", "path": "/" + g.token + "/tap/" + name, "recordBody": true, "maxRecordBodySize": w.rec.MaxBody(), "timeout": "2s"}
			middlewares[name+"--tap"] = obj{"tap": obj{"request": to, "response": to}}
			api = []string{name + "--tap", "restart"} // outermost: one record, however many tries
		}
		add("api", fresh(w.plan.APIPort), api...)
		// The same by path, for the worktree's own processes. The prefix goes
		// first, so the API and the capture see the plain request.
		middlewares[name+"--strip"] = obj{"stripPrefix": obj{"prefixes": []string{config.APIPath(name)}}}
		middlewares[name+"--host"] = obj{"headers": obj{"customRequestHeaders": obj{"Host": config.RouteHost(name, "api") + ":" + strconv.Itoa(g.ports.Web)}}}
		routers[name+"--path"] = obj{
			"rule":        "Host(`127.0.0.1`) && PathPrefix(`" + config.APIPath(name) + "/`)",
			"service":     name + "--api",
			"middlewares": append([]string{name + "--strip", name + "--host"}, api...),
		}
		if w.plan.Web != nil {
			add("", here(w.plan.Web.Port))
		} else {
			add("", fresh(w.plan.APIPort), api...)
		}
		for n, p := range w.plan.Ports {
			add(config.RouteLabel(n), here(p))
		}
		for _, s := range w.plan.Services {
			switch s.Kind {
			case config.HTTPPort:
				add(s.Label(), container(s.Port))
			case config.PostgresPort:
				id := name + "--" + s.Label()
				// Traefik ends the TLS, with a certificate of its own.
				tcpRouters[id] = obj{"entryPoints": g.entryPoints("postgres"), "rule": "HostSNI(`" + config.RouteHost(name, s.Label()) + "`)", "service": id, "tls": obj{"options": "postgres"}}
				tcpServices[id] = obj{"loadBalancer": obj{"servers": []obj{{"address": net.JoinHostPort(g.host, strconv.Itoa(s.Port))}}}}
			}
		}
	}
	out := obj{"http": obj{"routers": routers, "services": services, "middlewares": middlewares, "serversTransports": obj{"fresh": obj{"maxIdleConnsPerHost": -1}}}}
	if len(tcpRouters) > 0 { // Traefik rejects an empty section
		out["tcp"] = obj{"routers": tcpRouters, "services": tcpServices}
		// libpq 17 and later insist on this protocol name.
		out["tls"] = obj{"options": obj{"postgres": obj{"alpnProtocols": []string{"postgresql"}}}}
	}
	return out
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
{{if .Rows}}<table><tr><th>Worktree</th><th>API</th><th>Web</th><th>Links</th></tr>
{{range .Rows}}<tr><td><b>{{.Name}}</b><br><small>{{.Root}}</small></td><td>{{.API}}</td><td>{{.Web}}</td><td>{{range .Links}}<a href="{{.}}">{{.}}</a><br>{{end}}{{range .Addrs}}<code>{{.}}</code><br>{{end}}</td></tr>
{{end}}</table>{{else}}<p>No worktrees are up. Run <code>flashpoint up</code> in one.</p>{{end}}
`))

// index answers what no route matches: localhost itself gets every worktree
// and its links, and another hostname also why nothing serves it.
func (d *Daemon) index(w http.ResponseWriter, r *http.Request) {
	// Only loopback names: a page whose own domain rebinds to 127.0.0.1
	// sends its own Host, and must learn nothing here.
	if !loopbackName(r.Host) {
		http.Error(w, "flashpoint's gateway answers only localhost and *.localhost", http.StatusMisdirectedRequest)
		return
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	code, name := http.StatusOK, ""
	if rest, ok := strings.CutSuffix(strings.TrimSuffix(host, "."), ".localhost"); ok {
		code, name = http.StatusNotFound, rest[strings.LastIndex(rest, ".")+1:]
	}
	type row struct {
		Name, Root, API, Web string
		Links, Addrs         []string
	}
	var rows []row
	for _, in := range d.List() {
		links := []string{in.Status.API.URL}
		web := "-"
		if in.Status.Web != nil {
			web = in.Status.Web.State
			links = append([]string{in.Status.Web.URL}, links...)
		}
		for _, n := range slices.Sorted(maps.Keys(in.URLs)) {
			links = append(links, in.URLs[n])
		}
		var addrs []string
		for _, n := range slices.Sorted(maps.Keys(in.Addrs)) {
			addrs = append(addrs, in.Addrs[n])
		}
		rows = append(rows, row{Name: in.Name, Root: in.Root, API: in.Status.API.State, Web: web, Links: links, Addrs: addrs})
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	indexPage.Execute(w, map[string]any{"Rows": rows, "Missing": code == http.StatusNotFound, "Host": r.Host, "Name": name})
}

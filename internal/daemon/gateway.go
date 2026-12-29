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
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/danielloader/flashpoint/internal/config"
	"github.com/danielloader/flashpoint/internal/pull"
	"github.com/danielloader/flashpoint/internal/runner"
)

// The gateway is one Traefik container that gives everything in a worktree a
// hostname, on ports every worktree shares:
//
//	<name>.<worktree>.localhost    a component or a compose service
//	*.<name>.<worktree>.localhost  the same one, to make of it what it likes
//	<worktree>.localhost           a page with links to all of them
//	localhost                      a page listing every worktree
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
	// Addresses are written down in people's configs, so the ports are what
	// they are: say who has one rather than move to another.
	if err := runner.CheckFree("every worktree's address", d.opts.RouterPort); err != nil {
		return nil, err
	}
	g.ports = config.Gateway{Web: d.opts.RouterPort, Postgres: d.opts.PostgresPort, IPv4Only: !g.shares}
	if err := runner.CheckFree("Postgres's address", d.opts.PostgresPort); err != nil {
		// Only worktrees with a Postgres need it; Prepare refuses those.
		d.logf("%v", err)
		g.ports.Postgres = 0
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
	if err := g.start(ctx); err != nil {
		g.close()
		return nil, err
	}
	return g, nil
}

// start brings Traefik up and waits until it has the routes.
func (g *gateway) start(ctx context.Context) error {
	if err := g.docker(ctx, "compose", "-p", g.project, "-f", g.file, "up", "-d"); err != nil {
		return err
	}
	return g.settle(ctx)
}

// answers reports whether Traefik is there to take a request, whatever it
// makes of it.
func (g *gateway) answers(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "HEAD", fmt.Sprintf("http://127.0.0.1:%d/", g.ports.Web), nil)
	if err != nil {
		return false
	}
	req.Host = "flashpoint.invalid" // refused at once, and no listing made
	resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return true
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
	listen := func(name, addr string) {
		entry := "TRAEFIK_ENTRYPOINTS_" + strings.ToUpper(name)
		env[entry+"_ADDRESS"] = addr
		if strings.HasPrefix(name, "web") {
			// Only this machine can connect, so a server sees a request as if
			// sent to it directly: what a tunnel or a dev server's proxy says
			// of its client stays, and nothing is added. Traefik would add its
			// peer, which on macOS is Docker's own address, not loopback.
			env[entry+"_FORWARDEDHEADERS_INSECURE"] = "true"
			env[entry+"_FORWARDEDHEADERS_NOTAPPENDXFORWARDEDFOR"] = "true"
		}
	}
	var ports []string
	for _, e := range []struct {
		name         string
		inside, port int
	}{{"web", 8000, g.ports.Web}, {"postgres", 5432, g.ports.Postgres}} {
		if e.port == 0 {
			continue
		}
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
	mux.HandleFunc("POST "+own+"tap/{name}/{to}", func(w http.ResponseWriter, r *http.Request) {
		g.d.mu.Lock()
		wt := g.d.wts[r.PathValue("name")]
		g.d.mu.Unlock()
		if wt == nil || wt.rec == nil {
			http.Error(w, "no such worktree", http.StatusNotFound)
			return
		}
		if err := wt.rec.Tap(r.PathValue("to"), r.Body); err != nil {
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
	// What is rebuilt gets a new connection for each request. Traefik does not retry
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
		// Between one build of a component and the next nothing listens for a
		// moment; try again rather than fail the request.
		"restart": obj{"retry": obj{"attempts": 40, "initialInterval": "100ms"}},
		// Traefik's other word for its peer (see compose).
		"direct": obj{"headers": obj{"customRequestHeaders": obj{"X-Real-Ip": ""}}},
	}
	tcpRouters, tcpServices := obj{}, obj{}

	d.mu.Lock()
	defer d.mu.Unlock()
	for name, w := range d.wts {
		// add routes a name, and any name in front of it, to a server.
		add := func(label string, service obj, mw ...string) {
			id, host := name+"--"+label, config.Host(name, label)
			if w.rec.Capturing(label) {
				to := obj{"service": "flashpoint", "path": "/" + g.token + "/tap/" + name + "/" + label, "recordBody": true, "maxRecordBodySize": w.rec.MaxBody(), "timeout": "2s"}
				middlewares[id+"--tap"] = obj{"tap": obj{"request": to, "response": to}}
				mw = append([]string{id + "--tap"}, mw...) // outermost: one record, however many tries
			}
			mw = append(mw, "direct")
			r := obj{"rule": "Host(`" + host + "`) || HostRegexp(`^.+\\." + regexp.QuoteMeta(host) + "$`)", "service": id, "middlewares": mw}
			routers[id], services[id] = r, service
		}
		for _, c := range w.plan.Components {
			switch {
			case c.Port == 0:
			case c.Rebuilt():
				add(c.Name, fresh(c.Port), "restart")
			default:
				add(c.Name, here(c.Port))
			}
		}
		for _, s := range w.plan.Services() {
			switch s.Kind {
			case config.HTTPPort:
				add(s.Label(), container(s.Port))
			case config.PostgresPort:
				if g.ports.Postgres == 0 {
					continue
				}
				id := name + "--" + s.Label()
				// Traefik ends the TLS, with a certificate of its own.
				tcpRouters[id] = obj{"entryPoints": g.entryPoints("postgres"), "rule": "HostSNI(`" + config.Host(name, s.Label()) + "`)", "service": id, "tls": obj{"options": "postgres"}}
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

// The page keeps itself current while it is on screen, unless someone is
// selecting text in it.
var indexPage = template.Must(template.New("index").Funcs(template.FuncMap{
	"tone": func(state string) string {
		switch state {
		case "ready":
			return "ok"
		case "starting", "building", "queued", "restarting":
			return "busy"
		}
		return "bad"
	},
	"pull": func(p *pull.Request) string {
		switch {
		case p.State == "merged":
			return "push"
		case p.State == "closed", p.Checks == "failing":
			return "bad"
		case p.Checks == "pending":
			return "busy"
		}
		return "ok"
	},
	// Only flashpoint's own addresses, whose postgres:// html/template
	// would otherwise refuse.
	"href": func(address string) template.URL { return template.URL(address) },
}).Parse(`<!doctype html>
<meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{if .One}}{{.One}} · {{end}}flashpoint</title>
<style>
:root{color-scheme:light dark;--ink:#17202b;--dim:#5b6878;--bg:#f4f6f8;--card:#fff;--line:#dde3ea;--link:#0b5cad;--ok:#1a7f37;--busy:#b26a00;--bad:#c62f21;--push:#6f42c1;--miss:#fde8e6}
@media (prefers-color-scheme:dark){:root{--ink:#e3e8ee;--dim:#93a1b1;--bg:#12171d;--card:#1a2129;--line:#35414e;--link:#6cb6ff;--ok:#3fb950;--busy:#e3a008;--bad:#f85149;--push:#b392f0;--miss:#3a1f1c}}
body{font:15px/1.5 -apple-system,BlinkMacSystemFont,sans-serif;max-width:1160px;margin:40px auto;padding:0 16px;color:var(--ink);background:var(--bg)}
h1{font-size:20px} h2{font-size:17px;margin:0} a{color:var(--link)} small{color:var(--dim)}
header{display:flex;flex-wrap:wrap;align-items:baseline;gap:2px 16px;margin:32px 0 2px}
table{border-collapse:collapse;width:100%;background:var(--card);margin-top:8px} td{padding:8px 10px;border-bottom:1px solid var(--line);text-align:left;vertical-align:top}
td:first-child{width:19%} td:nth-child(2){width:21%} code,td a{font-family:ui-monospace,Menlo,monospace;font-size:13px;overflow-wrap:anywhere}
.light{white-space:nowrap} .light::before{content:"";display:inline-block;width:9px;height:9px;border-radius:50%;margin-right:7px;background:currentColor}
.ok::before{color:var(--ok)} .busy::before{color:var(--busy)} .bad::before{color:var(--bad)} .push::before{color:var(--push)}
.tag{border:1px solid var(--line);border-radius:4px;padding:0 5px;margin-left:6px;font-size:12px;color:var(--dim)}
.version,.version a{font-size:12px;font-weight:400;color:var(--dim)} .version a:not(:hover){text-decoration:none}
.time{display:block;color:var(--dim);font-size:12px;margin-left:16px}
.miss{background:var(--miss);padding:10px 14px;border-radius:6px}
</style>
<main>
<h1>⚡ flashpoint{{with .Build.Shown}} <small class="version">{{if $.Build.Release}}<a href="{{$.Build.Release}}">{{.}}</a>{{else}}{{.}}{{end}}</small>{{end}}{{if .One}} <small><a href="{{.Home}}">every worktree</a></small>{{end}}</h1>
{{if .Missing}}<p class="miss">Nothing answers at <code>{{.Host}}</code>.{{if .Name}} Is <code>{{.Name}}</code> up? <code>flashpoint up</code> in it starts it.{{end}}</p>{{end}}
{{range .Rows}}<header><h2>{{if .URL}}<a href="{{.URL}}">{{.Name}}</a>{{else}}{{.Name}}{{end}}</h2>
{{with .Git}}{{if .Changed}}<span class="light busy">{{.Changed}} uncommitted</span>{{end}}
{{if .Unpushed}}<span class="light push">{{.Unpushed}} not pushed</span>{{end}}
{{if not (or .Changed .Unpushed)}}<span class="light {{if .Counted}}ok">committed and pushed{{else}}unsure">committed, not known to be pushed{{end}}</span>{{end}}
{{if .Branch}}<small>{{.Branch}}</small>{{end}}{{end}}
{{with .Pull}}<span class="light {{pull .}}">{{if .URL}}<a href="{{.URL}}" title="{{.Title}}">#{{.Number}}</a>{{else}}#{{.Number}}{{end}} {{.State}}{{if .Checks}}, checks {{.Checks}}{{end}}</span>{{end}}</header>
<small>{{.Root}}</small>
{{if .Problem}}<p class="miss">Registered, but not running: {{.Problem}}</p>{{end}}<table>{{range .Status.Components}}<tr><td>{{.Name}}</td><td><span class="light {{tone .State}}">{{.State}}</span>{{with .Timing}}<span class="time">{{.}}</span>{{end}}</td><td>{{if .URL}}<a href="{{.URL}}">{{.URL}}</a>{{end}}{{if .Detail}}<br><small>{{.Detail}}</small>{{end}}</td></tr>
{{end}}{{range .Status.Services}}<tr><td>{{.Name}}<span class="tag">container</span></td><td><span class="light {{tone .State}}">{{.State}}</span></td><td>{{if .Link}}<a href="{{href .Address}}">{{.Address}}</a>{{else}}<code>{{.Address}}</code>{{end}}</td></tr>
{{end}}</table>
{{else}}<p>No worktrees are up. Run <code>flashpoint up</code> in one.</p>{{end}}
</main>
<script>
setInterval(async () => {
  if (document.hidden || String(getSelection())) return
  try {
    const page = new DOMParser().parseFromString(await (await fetch(location.href)).text(), "text/html")
    document.querySelector("main").replaceWith(page.querySelector("main"))
  } catch {}
}, 3000)
</script>
`))

// index answers what no route matches: localhost gets every worktree and
// its links, a worktree's own name just that one, and any other name also
// why nothing answers there.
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
	page := struct {
		Rows                  []Info
		One, Home, Host, Name string
		Build                 BuildInfo
		Missing               bool
	}{Rows: d.List(), Build: d.opts.Build, Host: r.Host, Home: d.gateway().URL("localhost")}
	if rest, ok := strings.CutSuffix(strings.ToLower(strings.TrimSuffix(host, ".")), ".localhost"); ok {
		i := slices.IndexFunc(page.Rows, func(in Info) bool { return in.Name == rest })
		if i >= 0 {
			page.One, page.Rows = rest, page.Rows[i:i+1]
		} else {
			page.Missing, page.Name = true, rest[strings.LastIndex(rest, ".")+1:]
		}
	}
	code := http.StatusOK
	if page.Missing {
		code = http.StatusNotFound
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	indexPage.Execute(w, page)
}

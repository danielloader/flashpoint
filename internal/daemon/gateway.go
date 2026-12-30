package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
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
	moved   []string     // why a port is not the usual one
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
	if err := g.takePorts(); err != nil {
		return nil, err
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
		if d.opts.FallBack.Web && !d.noUsual && mayNotBind(err) {
			d.noUsual = true
			return d.openGateway(ctx)
		}
		return nil, err
	}
	return g, nil
}

// mayNotBind reports whether Docker says that it cannot have a port, though
// nothing holds it: without root, it may not have those below 1024.
func mayNotBind(err error) bool {
	for _, s := range []string{"privileged port", "port is already allocated", "ports are not available", "address already in use", "permission denied"} {
		if strings.Contains(err.Error(), s) {
			return true
		}
	}
	return false
}

// Where the ports are looked for when the usual ones are taken: below those
// of the worktrees, and of the kernel.
const (
	otherWeb      = 40080
	otherPostgres = 40432
)

// takePorts decides which ports Traefik answers on. One that was asked for by
// number is that or an error. Else, if something has the usual one, it is
// another, the same each time, as people keep addresses.
func (g *gateway) takePorts() error {
	d := g.d
	file := filepath.Join(d.opts.StateDir, "gateway-ports.json")
	var last struct{ Web, Postgres int }
	if b, err := os.ReadFile(file); err == nil {
		json.Unmarshal(b, &last)
	}
	before := last
	web, err := g.takePort("every worktree's address", d.opts.RouterPort, d.opts.FallBack.Web, &last.Web, otherWeb)
	if err != nil {
		return err
	}
	g.ports = config.Gateway{Web: web, IPv4Only: !g.shares}
	if g.ports.Postgres, err = g.takePort("Postgres's address", d.opts.PostgresPort, d.opts.FallBack.Postgres, &last.Postgres, otherPostgres); err != nil {
		// Only worktrees with a Postgres need it; Prepare refuses those.
		d.logf("%v", err)
	}
	if last != before {
		b, _ := json.Marshal(last)
		if err := os.WriteFile(file, b, 0o600); err != nil {
			d.logf("gateway: %v; its ports may change with the next daemon", err)
		}
	}
	return nil
}

// takePort is usual, or with fallBack, when something has that, last or the
// first free one from other on, which last becomes.
func (g *gateway) takePort(what string, usual int, fallBack bool, last *int, other int) (int, error) {
	err := runner.CheckFree(what, usual)
	if err == nil && g.d.noUsual && usual < 1024 {
		err = fmt.Errorf("docker may not have port %d", usual)
	}
	if err == nil {
		return usual, nil
	}
	if !fallBack {
		return 0, err
	}
	port := 0
	if *last > 0 && runner.PortFree(*last) {
		port = *last
	}
	for p := other; port == 0 && p < other+100; p++ {
		if runner.PortFree(p) {
			port = p
		}
	}
	if port == 0 {
		return 0, err
	}
	*last = port
	why := fmt.Sprintf("%s is on port %d", what, port)
	var pe *runner.PortError
	if errors.As(err, &pe) {
		why = fmt.Sprintf("%s has port %d, so %s is on %d instead", pe.By(), pe.Port, what, port)
	}
	g.moved = append(g.moved, why)
	g.d.logf("%s", why)
	return port, nil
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
	mux.HandleFunc("POST /worktrees/{name}/{action}", g.d.pageAction)
	mux.HandleFunc("POST /queues/{id}/cancel", g.d.pageCancel)
	mux.HandleFunc("GET "+stylePath, style)
	mux.HandleFunc("/", g.d.index)
	return mux
}

// tokenHeader carries the page's token. No other site can send a header of
// its own here: the browser would ask first, and nothing answers that.
const tokenHeader = "X-Flashpoint-Token"

// fromPage reports whether a request is from one of the page's buttons, and
// refuses it if not. Every site open in the browser can send requests here,
// and so can what runs in the worktrees, so only flashpoint's own page is
// obeyed. That holds for browsers: any other program that reaches the page
// can read its token. Such a one can stop and start stacks and cancel queued
// commands, hence no more than that is offered here.
func (d *Daemon) fromPage(w http.ResponseWriter, r *http.Request) bool {
	if !d.ownPage(r.Host) || r.Header.Get("Origin") != "http://"+r.Host ||
		subtle.ConstantTimeCompare([]byte(r.Header.Get(tokenHeader)), []byte(d.pageToken)) != 1 {
		http.Error(w, "only flashpoint's own page can do this; reload it if it was open while the daemon restarted", http.StatusForbidden)
		return false
	}
	return true
}

// pageCancel cancels a run in a queue.
func (d *Daemon) pageCancel(w http.ResponseWriter, r *http.Request) {
	if !d.fromPage(w, r) {
		return
	}
	id, _ := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if err := d.CancelRun(id); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// pageAction suspends or resumes a worktree.
func (d *Daemon) pageAction(w http.ResponseWriter, r *http.Request) {
	if !d.fromPage(w, r) {
		return
	}
	var err error
	switch name := r.PathValue("name"); r.PathValue("action") {
	case "suspend":
		err = d.Suspend(name)
	case "resume":
		_, err = d.Resume(name)
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ownPage reports whether host is one that only ever shows flashpoint's
// page: localhost, or a worktree's own name. What is in front of that name
// is a component's, whose scripts may still run in the browser when it does
// not.
func (d *Daemon) ownPage(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if host == "localhost" {
		return true
	}
	name, ok := strings.CutSuffix(host, ".localhost")
	d.mu.Lock()
	defer d.mu.Unlock()
	return ok && (d.wts[name] != nil || slices.ContainsFunc(d.kept, func(k keptWorktree) bool { return k.Name == name }))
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
		// moment; try again rather than fail the request. Traefik waits up to
		// twice the interval between two tries, so this is some 20 seconds: the
		// default stop_timeout, and a slow start.
		"restart": obj{"retry": obj{"attempts": 150, "initialInterval": "100ms"}},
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

// pageStyle is Bootstrap, unchanged. The page brings its own, as it must work
// with no network.
var (
	//go:embed page/page.html
	pageHTML string
	//go:embed page/bootstrap.min.css
	pageStyle []byte

	// stylePath changes with the file, so a browser can keep it for good.
	stylePath = fmt.Sprintf("/flashpoint-%.8x.css", sha256.Sum256(pageStyle))
)

func style(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Write(pageStyle)
}

// The page keeps itself current while it is on screen, unless someone is
// selecting text in it.
var indexPage = template.Must(template.New("index").Funcs(template.FuncMap{
	// Bootstrap's colours.
	"tone": func(state string) string {
		switch state {
		case "ready":
			return "success"
		case "starting", "building", "queued", "restarting":
			return "warning"
		}
		return "danger"
	},
	"pull": func(p *pull.Request) string {
		switch {
		case p.State == "merged":
			return "info"
		case p.State == "closed", p.Checks == "failing":
			return "danger"
		case p.Checks == "pending":
			return "warning"
		}
		return "success"
	},
	// Only flashpoint's own addresses, whose postgres:// html/template
	// would otherwise refuse.
	"href": func(address string) template.URL { return template.URL(address) },
}).Parse(pageHTML))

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
		Missing, Suspended    bool
		Token                 string // empty on a page without buttons
		Style                 string
		Queues                []QueueRow // of the machine, on the page of every worktree
	}{Style: stylePath, Rows: d.ListUsage(), Build: d.opts.Build, Host: r.Host, Home: d.gateway().URL("localhost")}
	if rest, ok := strings.CutSuffix(strings.ToLower(strings.TrimSuffix(host, ".")), ".localhost"); ok {
		i := slices.IndexFunc(page.Rows, func(in Info) bool { return in.Name == rest })
		if i >= 0 {
			page.One, page.Rows = rest, page.Rows[i:i+1]
		} else {
			page.Missing, page.Name = true, rest[strings.LastIndex(rest, ".")+1:]
			page.Suspended = slices.ContainsFunc(page.Rows, func(in Info) bool { return in.Name == page.Name && in.Status.State == "suspended" })
		}
	}
	if page.One == "" && !page.Missing {
		page.Queues = d.queueTable()
	}
	if d.ownPage(r.Host) {
		page.Token = d.pageToken
	}
	// In another site's frame, a click on it could be meant for that site.
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
	w.Header().Set("Cache-Control", "no-store")
	code := http.StatusOK
	if page.Missing {
		code = http.StatusNotFound
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	indexPage.Execute(w, page)
}

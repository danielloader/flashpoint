package config

import (
	"fmt"
	"strconv"
	"strings"
)

// Gateway is the daemon's gateway as a worktree sees it: the ports it gives
// every worktree's hostnames on. The zero value means there is none, and
// each server is reached on localhost and its own port.
type Gateway struct {
	Web      int // http://<name>.localhost:<Web>
	Postgres int // <service>.<name>.localhost:<Postgres>, by TLS server name
}

// On reports whether there is a gateway.
func (g Gateway) On() bool { return g.Web > 0 }

// The protocols of a compose service's port. Only HTTP and Postgres say
// which hostname they want, so only those can share the gateway's ports.
const (
	HTTPPort     = "http"
	PostgresPort = "postgres"
	TCPPort      = "tcp" // anything else: it gets a host port of its own
)

// Service is one port of a compose service.
type Service struct {
	Project string
	Name    string // the compose service
	Target  int    // the port in the container
	UDP     bool
	Kind    string // HTTPPort, PostgresPort or TCPPort
	// Main is the service's first port, reached by the service's name alone.
	Main bool
	// Port is its port on localhost; 0 for none.
	Port int
}

// Key names the port for Overrides.Allocate and the daemon's registry.
func (s Service) Key() string { return fmt.Sprintf("compose.%s.%d", s.Name, s.Target) }

// Label is its hostname label: "dex", or "rustfs-9001" for a second port.
func (s Service) Label() string {
	l := strings.ToLower(strings.NewReplacer("_", "-", ".", "-").Replace(s.Name))
	if !s.Main {
		l += "-" + strconv.Itoa(s.Target)
	}
	return l
}

// Var is the ending of its variables' names: FLASHPOINT_ADDR_<Var>.
func (s Service) Var() string { return strings.ToUpper(strings.ReplaceAll(s.Label(), "-", "_")) }

// Container is the container's name, which compose derives from the project
// and the service.
func (s Service) Container() string { return s.Project + "-" + s.Name + "-1" }

// Addr is where a process on this machine reaches it, as host:port, or ""
// if it cannot. It is never a *.localhost name: browsers and curl resolve
// those themselves, but most programs ask the network's DNS, which may not.
func (s Service) Addr() string {
	if s.Port == 0 {
		return ""
	}
	return "localhost:" + strconv.Itoa(s.Port)
}

// Shown is where a person reaches it, as host:port: its hostname on the
// gateway if it can have one, else Addr.
func (s Service) Shown(name string, g Gateway) string {
	switch {
	case g.On() && s.Kind == HTTPPort:
		return RouteHost(name, s.Label()) + ":" + strconv.Itoa(g.Web)
	case g.On() && s.Kind == PostgresPort:
		return RouteHost(name, s.Label()) + ":" + strconv.Itoa(g.Postgres)
	}
	return s.Addr()
}

// APIPath is the path on the gateway that reaches the worktree's API from a
// process that cannot resolve its hostname.
func APIPath(name string) string { return "/_flashpoint/" + name }

// APIEndpoint is where the worktree's own processes reach its API: through
// the gateway, so HTTP capture sees the requests, but with no hostname.
func (p *Plan) APIEndpoint(name string, g Gateway) string {
	if g.On() {
		return fmt.Sprintf("http://127.0.0.1:%d%s", g.Web, APIPath(name))
	}
	return fmt.Sprintf("http://localhost:%d", p.APIPort)
}

// URLs are where a person or a browser reaches a worktree's servers: the
// gateway's hostnames under the daemon, else localhost and each server's own
// port.
type URLs struct {
	Web   string            // "" without a web server
	API   string            // the API's
	Ports map[string]string // by [ports] name
}

// RouteLabel is the hostname label for a [ports] name: "portal_web" is
// reached at portal-web.<name>.localhost, as hostnames have no "_".
func RouteLabel(port string) string { return strings.ReplaceAll(port, "_", "-") }

// RouteHost is the gateway's hostname for sub ("" for the web server, "api",
// or a RouteLabel) of the worktree name.
func RouteHost(name, sub string) string {
	if sub == "" {
		return name + ".localhost"
	}
	return sub + "." + name + ".localhost"
}

// URLs are the plan's URLs for the worktree name.
func (p *Plan) URLs(name string, g Gateway) URLs {
	at := func(sub string, port int) string {
		if g.On() {
			return fmt.Sprintf("http://%s:%d", RouteHost(name, sub), g.Web)
		}
		return fmt.Sprintf("http://localhost:%d", port)
	}
	u := URLs{API: at("api", p.APIPort), Ports: map[string]string{}}
	if p.Web != nil {
		u.Web = at("", p.Web.Port)
	}
	for n, port := range p.Ports {
		u.Ports[n] = at(RouteLabel(n), port)
	}
	return u
}

// URLVar is the environment variable a named port's URL is exported as.
func URLVar(name string) string { return "FLASHPOINT_URL_" + strings.ToUpper(name) }

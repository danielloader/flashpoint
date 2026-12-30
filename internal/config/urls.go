package config

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// Gateway is the ports the daemon's gateway answers on for every worktree.
// The zero value means there is none, and only localhost ports work.
type Gateway struct {
	Web      int
	Postgres int
	// IPv4Only is whether it reaches this machine on 127.0.0.1 but not ::1.
	IPv4Only bool
}

// On reports whether there is a gateway.
func (g Gateway) On() bool { return g.Web > 0 }

// Host is the hostname of a component or a compose service of a worktree.
// Any name in front of it reaches the same server.
func Host(worktree, label string) string { return label + "." + worktree + ".localhost" }

// URL is the address of host on the gateway: a plain name on port 80.
func (g Gateway) URL(host string) string { return "http://" + g.WithPort(host) }

// WithPort is host and the gateway's port, which 80 goes without.
func (g Gateway) WithPort(host string) string {
	if g.Web == 80 || !g.On() {
		return host
	}
	return host + ":" + strconv.Itoa(g.Web)
}

// The protocols of a compose service's port. Only HTTP and Postgres say
// which hostname they want, so only those can share the gateway's ports.
const (
	HTTPPort     = "http"
	PostgresPort = "postgres"
	TCPPort      = "tcp" // anything else: it is reached on its own port
)

// Service is one port of a compose service.
type Service struct {
	Name   string // the compose service
	Target int    // the port in the container
	UDP    bool
	Kind   string // HTTPPort, PostgresPort or TCPPort
	// Main is the service's first port, reached by the service's name alone.
	Main bool
	// Port is its port on localhost.
	Port int
	// User and Database are a Postgres's, when the compose file says.
	User     *url.Userinfo
	Database string
}

// Key names the port for allocation and the daemon's registry.
func (s Service) Key() string {
	k := fmt.Sprintf("compose.%s.%d", s.Name, s.Target)
	if s.UDP {
		k += "/udp"
	}
	return k
}

// Label is its hostname label: "dex", or "rustfs-9001" for a second port.
func (s Service) Label() string {
	l := strings.ToLower(strings.NewReplacer("_", "-", ".", "-").Replace(s.Name))
	if !s.Main {
		l += "-" + strconv.Itoa(s.Target)
		if s.UDP {
			l += "-udp" // 443 is often both
		}
	}
	return l
}

// Shown is where a person reaches it: a URL to open or to give a Postgres
// client, or host:port for anything else. The usual ports are left out.
func (s Service) Shown(worktree string, g Gateway) string {
	switch {
	case g.On() && s.Kind == HTTPPort:
		return g.URL(Host(worktree, s.Label()))
	case s.Kind == PostgresPort:
		u := url.URL{Scheme: "postgres", User: s.User, Host: Local(s.Port), Path: "/" + s.Database}
		if g.On() {
			// Without TLS a client does not say which host it wants.
			u.Host, u.RawQuery = Host(worktree, s.Label()), "sslmode=require"
			if g.Postgres != 5432 {
				u.Host += ":" + strconv.Itoa(g.Postgres)
			}
		}
		return u.String()
	case s.Kind == HTTPPort:
		return "http://" + Local(s.Port)
	}
	return Local(s.Port)
}

// Local is a port on this machine.
func Local(port int) string { return "localhost:" + strconv.Itoa(port) }

// AddrVar is the variable that holds the localhost address of a component
// or a service, for a program that cannot find a *.localhost name.
func AddrVar(label string) string {
	return "FLASHPOINT_ADDR_" + strings.ToUpper(strings.ReplaceAll(label, "-", "_"))
}

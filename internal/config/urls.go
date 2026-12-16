package config

import (
	"fmt"
	"strings"
)

// URLs are where a person or a browser reaches a worktree's servers: the
// daemon's router (http://<name>.localhost:<port>) when it runs one, else
// localhost and each server's own port.
type URLs struct {
	Web   string            // "" without a web server
	API   string            // the public API port's
	Ports map[string]string // by [ports] name
}

// RouteLabel is the hostname label for a [ports] name: "portal_web" is
// reached at portal-web.<name>.localhost, as hostnames have no "_".
func RouteLabel(port string) string { return strings.ReplaceAll(port, "_", "-") }

// RouteHost is the router's hostname for sub ("" for the web server, "api",
// or a RouteLabel) of the worktree name.
func RouteHost(name, sub string) string {
	if sub == "" {
		return name + ".localhost"
	}
	return sub + "." + name + ".localhost"
}

// URLs are the plan's URLs for the worktree name; routerPort 0 means no
// router.
func (p *Plan) URLs(name string, routerPort int) URLs {
	at := func(sub string, port int) string {
		if routerPort > 0 {
			return fmt.Sprintf("http://%s:%d", RouteHost(name, sub), routerPort)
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

package runner

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/danielloader/flashpoint/internal/config"
)

// composeModel is what flashpoint reads of `docker compose config`: the
// stack with its files merged, variables filled in and ports in one form.
type composeModel struct {
	Services map[string]struct {
		ContainerName string            `json:"container_name"`
		NetworkMode   string            `json:"network_mode"`
		Labels        map[string]string `json:"labels"`
		Expose        []string          `json:"expose"`
		Scale         *int              `json:"scale"`
		Deploy        struct {
			Replicas *int `json:"replicas"`
		} `json:"deploy"`
		Environment map[string]*string `json:"environment"`
		Ports       []struct {
			Target    int    `json:"target"`
			Published string `json:"published"`
			Protocol  string `json:"protocol"`
		} `json:"ports"`
	} `json:"services"`
	Networks map[string]composeName `json:"networks"`
	Volumes  map[string]composeName `json:"volumes"`
}

type composeName struct {
	Name     string `json:"name"`
	External bool   `json:"external"`
}

// Labels a service can carry to correct what flashpoint infers.
const (
	// labelPort picks the port the service's name alone reaches.
	labelPort = "flashpoint.port"
	// labelProtocol is that port's protocol: http, postgres or tcp.
	labelProtocol = "flashpoint.protocol"
)

// tcpPorts are well-known ports whose protocols do not name a host, so they
// cannot share the gateway.
var tcpPorts = map[int]bool{
	25: true, 1025: true, 1433: true, 1521: true, 2181: true, 3306: true, 4222: true, 5672: true,
	6379: true, 7687: true, 9042: true, 9092: true, 11211: true, 27017: true,
}

func portKind(target int, udp bool) string {
	switch {
	case udp || tcpPorts[target]:
		return config.TCPPort
	case target == 5432:
		return config.PostgresPort
	}
	return config.HTTPPort
}

// Prepare reads the plan's compose files and gives each port of their
// services one on this machine from allocate, which stays the worktree's
// own; the ports the files publish are replaced with those, so worktrees
// never clash. Call it once, before Run.
func Prepare(ctx context.Context, plan *config.Plan, opts Options, allocate func(key string) (int, error)) error {
	if plan.Compose == nil {
		return nil
	}
	c := plan.Compose
	e, err := readLayers(plan, opts)
	if err != nil {
		return err
	}
	svc := newServices(plan, opts.Name, e.stack(), nil)
	m, err := svc.model(ctx)
	if err != nil {
		return fmt.Errorf("compose project %s: %w", svc.project, err)
	}
	if c.Services, err = m.services(); err != nil {
		return err
	}
	labels := map[string]string{}
	for _, comp := range plan.Components {
		labels[comp.Name] = "the component [" + comp.Name + "]"
	}
	for i := range c.Services {
		s := &c.Services[i]
		if other, ok := labels[s.Label()]; ok {
			return fmt.Errorf("the compose service %s and %s would both be %s; rename one", s.Name, other, config.Host(opts.Name, s.Label()))
		}
		labels[s.Label()] = "the compose service " + s.Name
		if s.Kind == config.PostgresPort && opts.Gateway.On() && opts.Gateway.Postgres == 0 {
			return fmt.Errorf("the compose service %s needs the gateway's Postgres port, which something else holds; see daemon.log", s.Name)
		}
		if s.Port, err = allocate(s.Key()); err != nil {
			return fmt.Errorf("a port for the compose service %s: %w", s.Name, err)
		}
	}
	c.Names = slices.Sorted(maps.Keys(m.Services))
	dir, err := stateDir(plan.Root)
	if err != nil {
		return err
	}
	c.Override = filepath.Join(dir, "compose.yaml")
	return os.WriteFile(c.Override, m.override(svc.project, c.Services), 0o600)
}

// model asks compose for the stack.
func (s *services) model(ctx context.Context) (*composeModel, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", append(s.args(), "config", "--format", "json")...)
	cmd.Dir, cmd.Env = s.root, s.environ()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("docker compose config: %s", msg)
		}
		return nil, fmt.Errorf("docker compose config: %w", err)
	}
	var m composeModel
	if err := json.Unmarshal(out, &m); err != nil {
		return nil, fmt.Errorf("docker compose config: %w", err)
	}
	return &m, nil
}

// services lists every port the stack's services publish, or expose when
// they publish none, with each service's main port first.
func (m *composeModel) services() ([]config.Service, error) {
	var out []config.Service
	for _, name := range slices.Sorted(maps.Keys(m.Services)) {
		s := m.Services[name]
		if s.NetworkMode == "host" {
			return nil, fmt.Errorf("the compose service %s uses network_mode: host, so every worktree's copy would want the same ports; give it ports instead", name)
		}
		if s.NetworkMode != "" {
			continue // it has no network of its own to be reached on
		}
		if n := cmp.Or(s.Scale, s.Deploy.Replicas); n != nil && *n != 1 {
			// Several containers cannot share one port here. Others in the
			// stack reach them by the service's name, as ever.
			continue
		}
		var ports []config.Service
		for _, p := range s.Ports {
			published, _ := strconv.Atoi(p.Published)
			ports = append(ports, config.Service{Target: p.Target, UDP: p.Protocol == "udp", Port: published})
		}
		if len(ports) == 0 {
			for _, e := range s.Expose {
				num, proto, _ := strings.Cut(e, "/")
				if n, err := strconv.Atoi(num); err == nil {
					ports = append(ports, config.Service{Target: n, UDP: proto == "udp"})
				}
			}
		}
		if len(ports) == 0 {
			continue
		}
		// Published twice, it is still one port.
		same := map[string]bool{}
		ports = slices.DeleteFunc(ports, func(p config.Service) bool {
			k := fmt.Sprint(p.Target, p.UDP)
			defer func() { same[k] = true }()
			return same[k]
		})
		main := 0
		if v := s.Labels[labelPort]; v != "" {
			if main = slices.IndexFunc(ports, func(p config.Service) bool { return strconv.Itoa(p.Target) == v }); main < 0 {
				return nil, fmt.Errorf("the compose service %s has the label %s=%s but no such port", name, labelPort, v)
			}
		}
		for i := range ports {
			p := &ports[i]
			p.Name, p.Main, p.Kind = name, i == main, portKind(p.Target, p.UDP)
			if v := s.Labels[labelProtocol]; v != "" && p.Main {
				if v != config.HTTPPort && v != config.PostgresPort && v != config.TCPPort {
					return nil, fmt.Errorf("the compose service %s has the label %s=%s; use http, postgres or tcp", name, labelProtocol, v)
				}
				p.Kind = v
			}
			if p.Kind == config.PostgresPort {
				p.User, p.Database = postgresLogin(s.Environment)
			}
		}
		slices.SortStableFunc(ports, func(a, b config.Service) int { return cmp.Compare(btoi(b.Main), btoi(a.Main)) })
		out = append(out, ports...)
	}
	return out, nil
}

// postgresLogin is the login the official Postgres image, and those made
// from it, create from their environment.
func postgresLogin(env map[string]*string) (*url.Userinfo, string) {
	get := func(k, def string) string {
		if v := env[k]; v != nil && *v != "" {
			return *v
		}
		return def
	}
	if !slices.ContainsFunc(slices.Collect(maps.Keys(env)), func(k string) bool { return strings.HasPrefix(k, "POSTGRES_") }) {
		return nil, ""
	}
	name := get("POSTGRES_USER", "postgres")
	user := url.User(name)
	if pw := get("POSTGRES_PASSWORD", ""); pw != "" {
		user = url.UserPassword(name, pw)
	}
	return user, get("POSTGRES_DB", name)
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// fixedName reports a name the file fixes, which every worktree's copy
// would share: volumes would hold one worktree's data for all of them.
func fixedName(project string, n composeName) bool {
	return !n.External && n.Name != "" && !strings.HasPrefix(n.Name, project+"_")
}

// override is the compose file that keeps this worktree's copy of the stack
// apart from the others: ports as Prepare decided, and no fixed names.
func (m *composeModel) override(project string, services []config.Service) []byte {
	var b strings.Builder
	b.WriteString("# Written by flashpoint; do not edit. It keeps this worktree's containers apart from others'.\nservices:\n")
	for _, name := range slices.Sorted(maps.Keys(m.Services)) {
		fmt.Fprintf(&b, "  %q:\n", name)
		if m.Services[name].ContainerName != "" {
			b.WriteString("    container_name: !reset null\n")
		}
		var ports []string
		for _, s := range services {
			if s.Name == name && s.Port > 0 {
				p := fmt.Sprintf("127.0.0.1:%d:%d", s.Port, s.Target)
				if s.UDP {
					p += "/udp"
				}
				ports = append(ports, strconv.Quote(p))
			}
		}
		if len(ports) == 0 {
			b.WriteString("    ports: !reset []\n")
		} else {
			fmt.Fprintf(&b, "    ports: !override [%s]\n", strings.Join(ports, ", "))
		}
	}
	for _, kind := range []struct {
		key   string
		names map[string]composeName
	}{{"volumes", m.Volumes}, {"networks", m.Networks}} {
		header := kind.key + ":\n"
		for _, key := range slices.Sorted(maps.Keys(kind.names)) {
			if fixedName(project, kind.names[key]) {
				fmt.Fprintf(&b, "%s  %q: { name: %q }\n", header, key, project+"_"+key)
				header = ""
			}
		}
	}
	return []byte(b.String())
}

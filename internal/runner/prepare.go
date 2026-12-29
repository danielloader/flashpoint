package runner

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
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
		Networks      map[string]any    `json:"networks"`
		Ports         []struct {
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

// Prepare reads the plan's compose stacks and works out how each service's
// ports are reached; call it once, before Run. allocate gives a free host
// port that stays the worktree's own. With it (under the daemon), the ports
// the files publish are replaced with those, so worktrees never clash.
// Without it, the files' own ports stand.
func Prepare(ctx context.Context, plan *config.Plan, opts Options, allocate func(key string) (int, error)) error {
	plan.Services = nil
	if len(plan.Compose) == 0 {
		return nil
	}
	env, err := projectEnv(plan, opts)
	if err != nil {
		return err
	}
	svcs := newServices(plan, nil, env)
	labels := map[string]string{"api": "the API"}
	for n := range plan.Ports {
		labels[config.RouteLabel(n)] = "ports." + n
	}
	for i := range plan.Compose {
		st := svcs.stack[i]
		m, err := st.model(ctx, plan.Root)
		if err != nil {
			return fmt.Errorf("compose project %s: %w", st.project, err)
		}
		services, err := m.services(st.project)
		if err != nil {
			return err
		}
		for j := range services {
			s := &services[j]
			if other, ok := labels[s.Label()]; ok {
				return fmt.Errorf("the compose service %s and %s would share the name %s; rename one", s.Name, other, s.Label())
			}
			labels[s.Label()] = "the compose service " + s.Name
			if allocate != nil {
				if s.Port, err = allocate(s.Key()); err != nil {
					return fmt.Errorf("a port for the compose service %s: %w", s.Name, err)
				}
			}
		}
		plan.Services = append(plan.Services, services...)
		plan.Compose[i].Names = slices.Sorted(maps.Keys(m.Services))
		if allocate == nil {
			continue
		}
		dir, err := stateDir(plan.Root)
		if err != nil {
			return err
		}
		c := &plan.Compose[i]
		c.Networks = m.networks(st.project, services)
		c.Override = filepath.Join(dir, "compose."+strconv.Itoa(i)+".yaml")
		if err := os.WriteFile(c.Override, m.override(st.project, services), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// model asks compose for the stack.
func (st stack) model(ctx context.Context, root string) (*composeModel, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", append(append(slices.Clone(st.args), "config", "--format", "json"), st.names...)...)
	cmd.Dir, cmd.Env = root, st.env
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
func (m *composeModel) services(project string) ([]config.Service, error) {
	var out []config.Service
	for _, name := range slices.Sorted(maps.Keys(m.Services)) {
		s := m.Services[name]
		if s.NetworkMode == "host" {
			return nil, fmt.Errorf("the compose service %s uses network_mode: host, so every worktree's copy would want the same ports; give it ports instead", name)
		}
		if s.NetworkMode != "" {
			continue // it has no network of its own to be reached on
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
		main := 0
		if v := s.Labels[labelPort]; v != "" {
			if main = slices.IndexFunc(ports, func(p config.Service) bool { return strconv.Itoa(p.Target) == v }); main < 0 {
				return nil, fmt.Errorf("the compose service %s has the label %s=%s but no such port", name, labelPort, v)
			}
		}
		for i := range ports {
			p := &ports[i]
			p.Project, p.Name, p.Main, p.Kind = project, name, i == main, portKind(p.Target, p.UDP)
			if v := s.Labels[labelProtocol]; v != "" && p.Main {
				if v != config.HTTPPort && v != config.PostgresPort && v != config.TCPPort {
					return nil, fmt.Errorf("the compose service %s has the label %s=%s; use http, postgres or tcp", name, labelProtocol, v)
				}
				p.Kind = v
			}
		}
		slices.SortStableFunc(ports, func(a, b config.Service) int { return cmp.Compare(btoi(b.Main), btoi(a.Main)) })
		out = append(out, ports...)
	}
	return out, nil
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

// networks are the networks the gateway must join to reach the services:
// one per service is enough.
func (m *composeModel) networks(project string, services []config.Service) []string {
	seen := map[string]bool{}
	for _, s := range services {
		if s.Kind == config.TCPPort {
			continue
		}
		for _, key := range slices.Sorted(maps.Keys(m.Services[s.Name].Networks)) {
			n := m.Networks[key]
			if fixedName(project, n) || n.Name == "" {
				n.Name = project + "_" + key
			}
			seen[n.Name] = true
			break
		}
	}
	return slices.Sorted(maps.Keys(seen))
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

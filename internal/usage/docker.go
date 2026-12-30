package usage

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// docker reads containers from the engine itself, on its unix socket: a
// `docker stats` each time would cost more than most of what it measures.
type docker struct {
	client *http.Client
	tried  time.Time
}

// connect finds the engine the docker command uses.
func (d *docker) connect(ctx context.Context) error {
	if d.client != nil {
		return nil
	}
	if time.Since(d.tried) < time.Minute {
		return errors.New("no docker engine")
	}
	d.tried = time.Now()
	host := os.Getenv("DOCKER_HOST")
	if host == "" {
		out, err := exec.CommandContext(ctx, "docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}").Output()
		if err != nil {
			return err
		}
		host = strings.TrimSpace(string(out))
	}
	path, ok := strings.CutPrefix(host, "unix://")
	if !ok {
		return errors.New("the docker engine is not on this machine")
	}
	d.client = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}}
	return nil
}

func (d *docker) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", "http://docker"+path, nil)
	if err != nil {
		return err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New(resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// stats is the part of GET /containers/{id}/stats that is used.
type stats struct {
	Read time.Time `json:"read"`
	CPU  struct {
		Usage struct {
			Total int64 `json:"total_usage"` // nanoseconds
		} `json:"cpu_usage"`
	} `json:"cpu_stats"`
	Memory struct {
		Usage uint64            `json:"usage"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
	Disk struct {
		Bytes []struct {
			Op    string `json:"op"`
			Value uint64 `json:"value"`
		} `json:"io_service_bytes_recursive"`
	} `json:"blkio_stats"`
}

// disk is what the container has read and written.
func (s stats) disk() (n uint64) {
	for _, b := range s.Disk.Bytes {
		if op := strings.ToLower(b.Op); op == "read" || op == "write" {
			n += b.Value
		}
	}
	return n
}

// mem leaves out the files the kernel caches for the container, as docker
// stats does: they are given up when something needs the memory.
func (s stats) mem() uint64 {
	cache, ok := s.Memory.Stats["inactive_file"] // cgroup v2
	if v1, old := s.Memory.Stats["total_inactive_file"]; old {
		cache, ok = v1, true
	}
	if ok && cache < s.Memory.Usage {
		return s.Memory.Usage - cache
	}
	return s.Memory.Usage
}

// read reads the targets that are compose services into now, and adds the
// containers of testcontainers sessions to what started them. It reports
// whether the engine answered.
func (d *docker) read(ctx context.Context, targets []Target, sessions map[string][]key, now readings) bool {
	type service struct{ project, name string }
	want := map[service]key{}
	for _, t := range targets {
		if t.Project != "" {
			want[service{t.Project, t.Name}] = key{t.Worktree, t.Name}
		}
	}
	if len(want)+len(sessions) == 0 {
		return true
	}
	if d.connect(ctx) != nil {
		return false
	}
	var running []struct {
		ID      string `json:"Id"`
		Created int64  // in seconds since 1970
		Labels  map[string]string
	}
	if err := d.get(ctx, "/containers/json", &running); err != nil {
		if ctx.Err() == nil {
			d.client = nil // Docker stopped, or moved; look again in a while
		}
		return false
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, c := range running {
		whose := sessions[c.Labels["org.testcontainers.sessionId"]]
		if k, ok := want[service{c.Labels["com.docker.compose.project"], c.Labels["com.docker.compose.service"]}]; ok {
			whose = []key{k}
		}
		if len(whose) == 0 {
			continue
		}
		wg.Go(func() {
			var s stats
			err := d.get(ctx, "/containers/"+c.ID+"/stats?stream=false&one-shot=true", &s)
			mu.Lock()
			defer mu.Unlock()
			for _, k := range whose {
				if err != nil || s.Read.IsZero() {
					now.unsure[k] = true
					continue
				}
				r := now.of[k]
				if r.cpu == nil {
					r = reading{at: s.Read, cpu: map[string]time.Duration{}, disk: map[string]uint64{}}
				}
				if r.born == nil {
					r.born = map[string]time.Time{}
				}
				r.cpu[c.ID] = time.Duration(s.CPU.Usage.Total)
				r.mem += s.mem()
				r.disk[c.ID] = s.disk()
				r.born[c.ID] = time.Unix(c.Created, 0)
				now.of[k] = r
			}
		})
	}
	wg.Wait()
	return true
}

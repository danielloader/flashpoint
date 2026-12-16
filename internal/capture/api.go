package capture

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// Status is GET /http/capture.
type Status struct {
	Capture bool   `json:"capture"`
	Port    int    `json:"port"`   // the proxy's, $FLASHPOINT_API_PORT
	Target  int    `json:"target"` // the app's, $FLASHPOINT_API_LISTEN
	Build   int    `json:"build"`
	Kept    int    `json:"kept"`
	File    string `json:"file,omitempty"`
}

// Handler serves the capture part of the control API:
//
//	GET  /http?n=20&failed=1&since_build=1&path=/api&after=ID[&follow=1]
//	                     exchanges as JSON Lines, oldest first; follow
//	                     keeps the response open and adds new ones
//	GET  /http/{id}      one exchange as JSON
//	GET  /http/capture   Status
//	POST /http/capture   body (or ?state=) "on" or "off"; returns Status
//
// onToggle is told of each change, for the log.
func (p *Proxy) Handler(port int, onToggle func(on bool)) http.Handler {
	mux := http.NewServeMux()
	status := func() Status {
		return Status{Capture: p.Capturing(), Port: port, Target: p.opts.Target, Build: int(p.build.Load()), Kept: p.store.Len(), File: p.store.File()}
	}
	mux.HandleFunc("GET /http/capture", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, status())
	})
	mux.HandleFunc("POST /http/capture", func(w http.ResponseWriter, r *http.Request) {
		v := r.URL.Query().Get("state")
		if v == "" {
			b, _ := io.ReadAll(io.LimitReader(r.Body, 64))
			v = strings.TrimSpace(string(b))
		}
		var on bool
		switch strings.ToLower(v) {
		case "on", "1", "true":
			on = true
		case "off", "0", "false":
		default:
			http.Error(w, `say "on" or "off"`, http.StatusBadRequest)
			return
		}
		if p.capture.Swap(on) != on && onToggle != nil {
			onToggle(on)
		}
		writeJSON(w, http.StatusOK, status())
	})
	mux.HandleFunc("GET /http/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(strings.TrimPrefix(r.PathValue("id"), "#"), 10, 64)
		if err != nil {
			http.Error(w, "an exchange id is a number", http.StatusBadRequest)
			return
		}
		ex, ok := p.store.Get(id)
		if !ok {
			http.Error(w, "no exchange "+strconv.FormatInt(id, 10)+" is kept; flashpoint http lists them", http.StatusNotFound)
			return
		}
		writeJSON(w, http.StatusOK, ex)
	})
	mux.HandleFunc("GET /http", func(w http.ResponseWriter, r *http.Request) {
		q, err := parseQuery(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if truthy(r.URL.Query().Get("since_build")) {
			q.Build = int(p.build.Load())
		}
		follow := truthy(r.URL.Query().Get("follow"))
		var sub <-chan Exchange
		if follow {
			// Subscribe before listing, so nothing falls between the two.
			var cancel func()
			sub, cancel = p.store.Subscribe()
			defer cancel()
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		enc := json.NewEncoder(w)
		last := q.After
		for _, ex := range p.store.List(q) {
			enc.Encode(ex)
			last = ex.ID
		}
		if !follow {
			return
		}
		rc := http.NewResponseController(w)
		rc.Flush()
		q.N, q.After = 0, last
		for {
			select {
			case ex, ok := <-sub:
				if !ok {
					return
				}
				if q.Match(&ex) {
					enc.Encode(ex)
					rc.Flush()
				}
			case <-r.Context().Done():
				return
			}
		}
	})
	return mux
}

func parseQuery(r *http.Request) (Query, error) {
	v := r.URL.Query()
	q := Query{Failed: truthy(v.Get("failed")), Path: v.Get("path")}
	var err error
	if s := v.Get("n"); s != "" {
		if q.N, err = strconv.Atoi(s); err != nil {
			return q, err
		}
	}
	if s := v.Get("after"); s != "" {
		if q.After, err = strconv.ParseInt(s, 10, 64); err != nil {
			return q, err
		}
	}
	return q, nil
}

func truthy(s string) bool { return s != "" && s != "0" && s != "false" }

// Off answers the capture routes when the project has no proxy.
func Off(w http.ResponseWriter, r *http.Request) {
	http.Error(w, "the HTTP proxy is off; set [http] proxy = true in flashpoint.toml and restart flashpoint", http.StatusNotFound)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

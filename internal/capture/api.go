package capture

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// Status is GET /http/capture.
type Status struct {
	// On are whose requests are recorded; none when capture is off.
	On   []string `json:"on"`
	Kept int      `json:"kept"`
	File string   `json:"file,omitempty"`
}

// Handler serves the capture part of the control API:
//
//	GET  /http?n=20&failed=1&since_build=1&path=/api&to=api&after=ID[&follow=1]
//	                     exchanges as JSON Lines, oldest first; follow
//	                     keeps the response open and adds new ones
//	GET  /http/{id}      one exchange as JSON
//	GET  /http/capture   Status
//	POST /http/capture?state=on[&name=api]   or state=off; returns Status
//
// onToggle is told of each change, before the answer.
func (p *Recorder) Handler(onToggle func(on []string)) http.Handler {
	mux := http.NewServeMux()
	status := func() Status {
		return Status{On: append([]string{}, p.On()...), Kept: p.store.Len(), File: p.store.File()}
	}
	mux.HandleFunc("GET /http/capture", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, status())
	})
	mux.HandleFunc("POST /http/capture", func(w http.ResponseWriter, r *http.Request) {
		names := r.URL.Query()["name"]
		switch strings.ToLower(r.URL.Query().Get("state")) {
		case "on", "1", "true":
			if len(names) == 0 {
				names = p.opts.Default
			}
			for _, n := range names {
				if !slices.Contains(p.opts.Names, n) {
					http.Error(w, "nothing called "+n+" can be recorded; choose from "+strings.Join(p.opts.Names, ", "), http.StatusNotFound)
					return
				}
			}
			if len(names) == 0 {
				http.Error(w, "nothing here has an address to record requests to", http.StatusNotFound)
				return
			}
		case "off", "0", "false":
			names = nil
		default:
			http.Error(w, `say "on" or "off"`, http.StatusBadRequest)
			return
		}
		if !slices.Equal(p.On(), names) {
			p.SetCapture(names)
			if onToggle != nil {
				onToggle(names)
			}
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
			p.mu.Lock()
			q.Builds = maps.Clone(p.builds)
			p.mu.Unlock()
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
	q := Query{Failed: truthy(v.Get("failed")), Path: v.Get("path"), To: v["to"]}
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

// Off answers the capture routes when the worktree has no gateway.
func Off(w http.ResponseWriter, r *http.Request) {
	http.Error(w, ErrNoGateway.Error(), http.StatusNotFound)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

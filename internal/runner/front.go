package runner

import (
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"time"

	"github.com/danielloader/flashpoint/internal/capture"
	"github.com/danielloader/flashpoint/internal/config"
	"github.com/danielloader/flashpoint/internal/event"
)

// startFront puts the capture proxy on the public API port when [http]
// proxy = true; the app listens on plan.APIListen behind it. Without the
// proxy it returns nil, and the runner binds nothing on the API port
// except its offline page, as before.
func startFront(plan *config.Plan, log *logger) (*capture.Proxy, func(), error) {
	if plan.HTTP == nil {
		return nil, func() {}, nil
	}
	if err := checkFree("API listen", plan.APIListen); err != nil {
		return nil, nil, err
	}
	ln, err := net.Listen("tcp", ":"+strconv.Itoa(plan.APIPort))
	if err != nil {
		return nil, nil, &PortError{Name: "API", Port: plan.APIPort, Holder: holder(plan.APIPort), Err: err}
	}
	p := capture.New(capture.Options{
		Target:        plan.APIListen,
		Capture:       plan.HTTP.Capture,
		MaxBody:       plan.HTTP.MaxBody,
		RedactHeaders: plan.HTTP.RedactHeaders,
		RedactFields:  plan.HTTP.RedactFields,
		// A request may wait as long as a new server may take to start.
		Hold:        plan.ReadyTimeout,
		File:        filepath.Join(plan.Root, StateDirName, "logs", "http.jsonl"),
		FileMaxSize: plan.Logs.MaxSize,
		Warn:        func(err error) { log.errorf(event.System, "%v; carrying on without it", err) },
	})
	// No write timeout: streams and upgraded connections stay open.
	srv := &http.Server{Handler: p, ReadHeaderTimeout: 5 * time.Second}
	go srv.Serve(ln)
	state := "off"
	if plan.HTTP.Capture {
		state = "on"
	}
	log.infof(event.System, "http proxy on :%d, app on :%d ($FLASHPOINT_API_LISTEN); capture %s (flashpoint http on|off)", plan.APIPort, plan.APIListen, state)
	return p, func() {
		srv.Close()
		p.Close()
	}, nil
}

// captureToggled logs each switch, so the API log shows when capture ran,
// and puts it in the status, so ls, status and the dashboard show it.
func captureToggled(log *logger) func(bool) {
	return func(on bool) {
		state := event.HTTPOff
		if on {
			state = event.HTTPOn
			log.infof(event.API, "http capture on")
		} else {
			log.infof(event.API, "http capture off")
		}
		log.update(func(s *event.Status) { s.HTTP = state })
	}
}

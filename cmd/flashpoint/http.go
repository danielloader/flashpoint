package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/danielloader/flashpoint/internal/capture"
	"github.com/danielloader/flashpoint/internal/config"
	"github.com/danielloader/flashpoint/internal/runner"
)

const httpUsage = `Usage: flashpoint http on [name...]      record requests to these components or containers;
                                       by default, the components flashpoint rebuilds
       flashpoint http off|status [--json]
       flashpoint http [name...] [--failed] [--since-build] [-n 20] [--path /x] [--json|--har] [-f]
       flashpoint http show <id> [--json]

Records requests that go through their hostnames. Those to a component's own port are not seen.

`

// httpCmd reads and switches the worktree's HTTP capture, over its control
// socket.
func httpCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("flashpoint http", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("C", ".", "the project, as for flashpoint")
	asJSON := fs.Bool("json", false, "print JSON: one exchange per line, for jq")
	asHAR := fs.Bool("har", false, "print the exchanges as a HAR 1.2 file")
	failed := fs.Bool("failed", false, "only failures: 4xx, 5xx, or no response from the app")
	since := fs.Bool("since-build", false, "only what each component's running build answered")
	n := fs.Int("n", 20, "the last n exchanges; 0 for all kept")
	path := fs.String("path", "", "only URLs at or under this `path`")
	follow := fs.Bool("f", false, "keep printing new exchanges")
	fs.Usage = func() {
		fmt.Fprint(stderr, httpUsage)
		fs.PrintDefaults()
	}
	rest, code, done := words(fs, args)
	if done {
		return code
	}
	verb := ""
	if len(rest) > 0 && slices.Contains([]string{"on", "off", "status", "show"}, rest[0]) {
		verb, rest = rest[0], rest[1:]
	}
	switch {
	case verb == "show" && len(rest) != 1:
		return fail(stderr, exitUsage, errors.New("flashpoint http show needs one exchange id, from flashpoint http"))
	case (verb == "off" || verb == "status") && len(rest) > 0:
		return fail(stderr, exitUsage, fmt.Errorf("unexpected %q", rest[0]))
	}
	root, err := config.FindRoot(*dir)
	if err != nil {
		return fail(stderr, exitNotRunning, err)
	}
	c, err := runner.Client(root)
	if err != nil {
		return fail(stderr, exitNotRunning, fmt.Errorf("%w (%s)", err, root))
	}
	switch verb {
	case "on", "off":
		c.Timeout = 20 * time.Second // it answers once the gateway acts on it
		return printCaptureStatus(c.Post("http://flashpoint/http/capture?"+url.Values{"state": {verb}, "name": rest}.Encode(), "", nil))(*asJSON, stdout, stderr)
	case "status":
		c.Timeout = 5 * time.Second
		return printCaptureStatus(c.Get("http://flashpoint/http/capture"))(*asJSON, stdout, stderr)
	case "show":
		c.Timeout = 5 * time.Second
		resp, err := c.Get("http://flashpoint/http/" + url.PathEscape(strings.TrimPrefix(rest[0], "#")))
		body, code := readOK(resp, err, stderr)
		if body == nil {
			return code
		}
		if *asJSON {
			stdout.Write(body)
			return exitOK
		}
		var e capture.Exchange
		if err := json.Unmarshal(body, &e); err != nil {
			return fail(stderr, exitError, err)
		}
		fmt.Fprint(stdout, capture.Detail(e))
		return exitOK
	}

	if *asHAR && (*follow || *asJSON) {
		return fail(stderr, exitUsage, errors.New("--har does not combine with -f or --json"))
	}
	q := url.Values{"n": {strconv.Itoa(*n)}}
	q["to"] = rest
	if *failed {
		q.Set("failed", "1")
	}
	if *since {
		q.Set("since_build", "1")
	}
	if *path != "" {
		q.Set("path", *path)
	}
	if *follow {
		q.Set("follow", "1")
	} else {
		c.Timeout = 10 * time.Second
	}
	resp, err := c.Get("http://flashpoint/http?" + q.Encode())
	if err != nil {
		return fail(stderr, exitError, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return fail(stderr, exitError, errors.New(strings.TrimSpace(string(b))))
	}
	dec := json.NewDecoder(resp.Body)
	var all []capture.Exchange
	for {
		var e capture.Exchange
		if err := dec.Decode(&e); err != nil {
			break
		}
		switch {
		case *asHAR:
			all = append(all, e)
		case *asJSON:
			b, _ := json.Marshal(e)
			fmt.Fprintf(stdout, "%s\n", b)
		default:
			fmt.Fprintln(stdout, capture.Line(e))
		}
	}
	if *asHAR {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		enc.Encode(capture.ToHAR(all, versionString()))
	}
	return exitOK
}

// readOK returns the body of a 200 response, or nil and an exit code after
// saying what went wrong.
func readOK(resp *http.Response, err error, stderr io.Writer) ([]byte, int) {
	if err != nil {
		return nil, fail(stderr, exitError, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fail(stderr, exitError, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fail(stderr, exitError, errors.New(strings.TrimSpace(string(body))))
	}
	return body, exitOK
}

func printCaptureStatus(resp *http.Response, err error) func(bool, io.Writer, io.Writer) int {
	return func(asJSON bool, stdout, stderr io.Writer) int {
		body, code := readOK(resp, err, stderr)
		if body == nil {
			return code
		}
		if asJSON {
			stdout.Write(body)
			return exitOK
		}
		var st capture.Status
		if err := json.Unmarshal(body, &st); err != nil {
			return fail(stderr, exitError, err)
		}
		state := "off"
		if len(st.On) > 0 {
			state = "on for " + strings.Join(st.On, ", ")
		}
		fmt.Fprintf(stdout, "http capture %s · %d exchanges kept\n", state, st.Kept)
		if st.File != "" {
			fmt.Fprintf(stdout, "file: %s\n", st.File)
		}
		return exitOK
	}
}

package capture

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// ErrNoGateway means nothing reports the worktree's requests.
var ErrNoGateway = errors.New("HTTP capture needs the daemon's gateway: start this worktree with flashpoint up")

// Client reads a worktree's capture through its control socket; HTTP is
// the client runner.Client returns for the worktree's root.
type Client struct{ HTTP *http.Client }

func (c Client) json(resp *http.Response, err error, v any) error {
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode >= 400:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		msg := strings.TrimSpace(string(b))
		if msg == ErrNoGateway.Error() {
			return ErrNoGateway
		}
		return errors.New(msg)
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

// Status is the capture's state.
func (c Client) Status() (Status, error) {
	var s Status
	resp, err := c.HTTP.Get("http://flashpoint/http/capture")
	return s, c.json(resp, err, &s)
}

// Set records requests to the names, or with none to the usual ones; or
// turns recording off.
func (c Client) Set(on bool, names ...string) (Status, error) {
	q := url.Values{"state": {"off"}}
	if on {
		q = url.Values{"state": {"on"}, "name": names}
	}
	var s Status
	resp, err := c.HTTP.Post("http://flashpoint/http/capture?"+q.Encode(), "", nil)
	return s, c.json(resp, err, &s)
}

// Follow streams exchanges: up to n kept ones, oldest first, then each new
// one as it is recorded, until ctx ends. The channel closes at the end.
func (c Client) Follow(ctx context.Context, n int) (<-chan Exchange, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", "http://flashpoint/http?follow=1&n="+strconv.Itoa(n), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return nil, ErrNoGateway
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("http: %s", resp.Status)
	}
	out := make(chan Exchange, 64)
	go func() {
		defer close(out)
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 64*1024), 64*1024*1024)
		for sc.Scan() {
			var e Exchange
			if json.Unmarshal(sc.Bytes(), &e) != nil {
				continue
			}
			select {
			case out <- e:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

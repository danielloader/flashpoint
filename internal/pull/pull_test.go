package pull

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/danielloader/flashpoint/internal/gitstate"
)

func TestRequest(t *testing.T) {
	for in, want := range map[string]Request{
		`{"number":1,"state":"OPEN","isDraft":true,"url":"https://github.com/a/b/pull/1","statusCheckRollup":[{"name":"a","status":"COMPLETED","conclusion":"SUCCESS"},{"name":"b","status":"COMPLETED","conclusion":"SKIPPED"}]}`:                                                            {Number: 1, State: "draft", Checks: "passing", URL: "https://github.com/a/b/pull/1"},
		`{"number":2,"state":"OPEN","statusCheckRollup":[{"context":"a","state":"SUCCESS"},{"name":"b","status":"IN_PROGRESS","conclusion":""}]}`:                                                                                                                                             {Number: 2, State: "open", Checks: "pending"},
		`{"number":3,"state":"OPEN","statusCheckRollup":[{"name":"a","status":"QUEUED"},{"name":"b","status":"COMPLETED","conclusion":"FAILURE"}]}`:                                                                                                                                           {Number: 3, State: "open", Checks: "failing"},
		`{"number":4,"state":"OPEN","statusCheckRollup":[{"state":"PENDING"}]}`:                                                                                                                                                                                                               {Number: 4, State: "open", Checks: "pending"},
		`{"number":5,"state":"OPEN","url":"javascript:alert(1)","statusCheckRollup":[]}`:                                                                                                                                                                                                      {Number: 5, State: "open"},
		`{"number":7,"state":"OPEN","statusCheckRollup":[{"name":"a","workflowName":"CI","status":"COMPLETED","conclusion":"SUCCESS","startedAt":"2026-12-29T10:05:00Z"},{"name":"a","workflowName":"CI","status":"COMPLETED","conclusion":"CANCELLED","startedAt":"2026-12-29T10:00:00Z"}]}`: {Number: 7, State: "open", Checks: "passing"},
		`{"number":6,"state":"MERGED","statusCheckRollup":[{"status":"COMPLETED","conclusion":"FAILURE"}]}`:                                                                                                                                                                                   {Number: 6, State: "merged"},
	} {
		var v view
		if err := json.Unmarshal([]byte(in), &v); err != nil {
			t.Fatal(err)
		}
		if got := *v.request(); got != want {
			t.Errorf("%s\n got %+v\nwant %+v", in, got, want)
		}
	}
}

// Nobody waits for GitHub, and it is asked only now and then, or when
// something was committed or pushed.
func TestCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		asked := 0
		var answer *Request
		var err error
		c := &Cache{find: func(context.Context, string) (*Request, error) {
			time.Sleep(time.Second)
			asked++
			return answer, err
		}}
		g := gitstate.State{Branch: "feat", Head: "a", Unpushed: 1}
		check := func(what string, want *Request, times int) {
			t.Helper()
			c.Read("/w", &g)
			time.Sleep(2 * time.Second)
			if got := c.Read("/w", &g); got != want || asked != times {
				t.Errorf("%s: %+v after asking %d times, want %+v after %d", what, got, asked, want, times)
			}
		}
		if c.Read("/w", nil) != nil || c.Read("/w", &gitstate.State{Head: "a"}) != nil {
			t.Error("a pull request without a branch")
		}
		check("first", nil, 1)
		one := &Request{Number: 1}
		answer = one
		check("again at once", nil, 1)
		g.Unpushed = 0
		check("pushed", one, 2)
		time.Sleep(every)
		check("a minute later", one, 3)
		err, answer = errors.New("offline"), nil
		time.Sleep(every)
		check("offline", one, 4)
		time.Sleep(every)
		check("offline, a minute later", one, 4)
		err, answer = nil, &Request{Number: 2, State: "merged"}
		g.Unpushed = 1
		check("merged", answer, 5)
		// New work on a merged branch, with GitHub out of reach.
		err, g.Head = errors.New("offline"), "b"
		if r := c.Read("/w", &g); r != nil {
			t.Errorf("a new commit passes for merged: %+v", r)
		}
		check("new work, offline", nil, 6)
		err, answer = nil, nil
		g.Branch = "other"
		check("another branch", nil, 7)
	})
}

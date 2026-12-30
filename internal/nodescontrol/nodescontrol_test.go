package nodescontrol_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
)

type token string

func (t token) Token(context.Context) (string, error) { return string(t), nil }

// Both reads carry the service's bearer. A refusal, an answer that cannot be read
// and one that is no list are errors, never an empty list. The shapes are held by the
// pact (internal/contracts).
func TestReads(t *testing.T) {
	status, body := http.StatusOK, `[]`
	var asked, bearer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked, bearer = r.URL.String(), r.Header.Get("Authorization")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	c := nodescontrol.New(srv.URL+"/", token("abc"))
	ctx := context.Background()
	for _, read := range []struct {
		want string
		call func() (int, error)
	}{
		{"/nodes/api/resources", func() (int, error) { l, err := c.Resources(ctx); return len(l), err }},
		{"/nodes/api/allotments?service=dev-qits-release", func() (int, error) { l, err := c.Allotments(ctx, "dev-qits-release"); return len(l), err }},
	} {
		status, body = http.StatusOK, `[{}]`
		if n, err := read.call(); err != nil || n != 1 || asked != read.want || bearer != "Bearer abc" {
			t.Errorf("%s: %d, %v; asked %s", read.want, n, err, asked)
		}
		for _, bad := range []struct {
			status     int
			body, want string
		}{{http.StatusOK, `null`, "no list"}, {http.StatusOK, `{"a":1}`, "unreadable"}, {http.StatusForbidden, `{}`, "answered 403"}, {http.StatusBadGateway, ``, "answered 502"}} {
			status, body = bad.status, bad.body
			if _, err := read.call(); err == nil || !strings.Contains(err.Error(), bad.want) {
				t.Errorf("%s with %d %s: %v", read.want, bad.status, bad.body, err)
			}
		}
	}
	srv.Close()
	if _, err := c.Resources(ctx); err == nil || !strings.Contains(err.Error(), "could not be asked") {
		t.Errorf("nobody there: %v", err)
	}
}

// A nodes-control of before nodes-145 has no health, and a node that is well has null.
func TestTheHealthOfANode(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"id":"a"},{"id":"b","health":null},
			{"id":"c","health":{"since":"2026-12-30T09:00:00Z","reason":"the disk is full","problems":[{"check":"disk","problem":"the disk is full"}]}}]`))
	}))
	defer s.Close()
	got, err := nodescontrol.New(s.URL, token("t")).Nodes(t.Context())
	if err != nil || len(got) != 3 || got[0].Health != nil || got[1].Health != nil || got[2].Health == nil || got[2].Health.Reason != "the disk is full" {
		t.Errorf("%+v, %v", got, err)
	}
}

package idptokens_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/idptokens"
)

var bg = context.Background()

// idp answers every call with status and body, recording the last request.
type idp struct {
	status int
	body   string
	method string
	path   string
	sent   map[string]any
	auth   string
}

func (f *idp) start(t *testing.T) *idptokens.Client {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.method, f.path, f.auth = r.Method, r.URL.Path, r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		f.sent = nil
		_ = json.Unmarshal(raw, &f.sent)
		w.WriteHeader(f.status)
		_, _ = w.Write([]byte(f.body))
	}))
	t.Cleanup(srv.Close)
	return idptokens.New(srv.URL+"/idp/", "qits", "s3cret")
}

func TestCommission(t *testing.T) {
	f := &idp{status: 201, body: `{"tokenId":"t1","token":"qits_tok_x","subject":"sub"}`}
	c := f.start(t)
	got, err := c.Commission(bg, "ci-run", "7", map[string]string{"project": "p", "entity": "e"}, nil, 0)
	if err != nil || got.TokenID != "t1" || got.Token != "qits_tok_x" || got.Subject != "sub" {
		t.Fatal(got, err)
	}
	if strings.Contains(got.String(), "qits_tok_x") || !strings.Contains(got.String(), "t1") {
		t.Fatal("the value never shows in a log line:", got.String())
	}
	if f.method != http.MethodPost || f.path != "/idp/api/tokens" || f.auth != "Basic cWl0czpzM2NyZXQ=" {
		t.Fatal(f.method, f.path, f.auth)
	}
	refs, _ := f.sent["gitRefs"].([]any)
	if f.sent["contextKind"] != "ci-run" || f.sent["contextId"] != "7" || refs == nil || len(refs) != 0 ||
		f.sent["claims"].(map[string]any)["entity"] != "e" {
		t.Fatal("the request states its claims and that it may push nothing", f.sent)
	}
	if _, err := c.Commission(bg, "k", "1", nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.sent["claims"]; ok {
		t.Fatal("no claims, no member", f.sent)
	}

	for _, answer := range []struct {
		status int
		body   string
	}{{403, `{}`}, {500, `x`}, {201, `{"tokenId":"t1","token":"","subject":"s"}`}, {200, `no json`}} {
		f.status, f.body = answer.status, answer.body
		if _, err := c.Commission(bg, "ci-run", "7", nil, nil, 0); err == nil {
			t.Fatal("refused:", answer)
		}
	}
	if _, err := idptokens.New("http://127.0.0.1:1", "qits", "s").Commission(bg, "k", "1", nil, nil, 0); err == nil {
		t.Fatal("unreachable")
	}
	if _, err := idptokens.New("http://x", "qits", " ").Commission(bg, "k", "1", nil, nil, 0); !errors.Is(err, idptokens.ErrNotWired) {
		t.Fatal(err)
	}
	if _, err := idptokens.New("http://\x7f", "qits", "s").Commission(bg, "k", "1", nil, nil, 0); err == nil {
		t.Fatal("a broken base")
	}
}

func TestDelete(t *testing.T) {
	f := &idp{}
	c := f.start(t)
	for status, gone := range map[int]bool{204: true, 200: true, 404: true, 500: false, 403: false} {
		f.status = status
		if got := c.Delete(bg, "a b"); got != gone {
			t.Fatal(status, got)
		}
	}
	if f.method != http.MethodDelete || f.path != "/idp/api/tokens/a b" {
		t.Fatal(f.method, f.path)
	}
	if c.Delete(bg, " ") || idptokens.New("http://x", "q", "").Delete(bg, "t") || idptokens.New("http://127.0.0.1:1", "q", "s").Delete(bg, "t") {
		t.Fatal("a blank id, no secret or no idp deletes nothing")
	}
}

func TestList(t *testing.T) {
	f := &idp{status: 200, body: `[{"tokenId":"t1","contextKind":"ci-run","contextId":"7","createdAt":"2026-01-01T00:00:00Z"},
		{"tokenId":"","contextKind":"x"},{"tokenId":"t2","contextKind":"desk","createdAt":"never"}]`}
	c := f.start(t)
	live, ok := c.List(bg)
	if !ok || len(live) != 2 || live[0] != (idptokens.Live{TokenID: "t1", ContextKind: "ci-run", ContextID: "7",
		CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}) || !live[1].CreatedAt.IsZero() {
		t.Fatal(live, ok)
	}
	f.body = `[]`
	if live, ok := c.List(bg); !ok || live == nil || len(live) != 0 {
		t.Fatal("an empty listing is a listing", live, ok)
	}
	for _, answer := range []struct {
		status int
		body   string
	}{{500, `[]`}, {200, `{}`}} {
		f.status, f.body = answer.status, answer.body
		if _, ok := c.List(bg); ok {
			t.Fatal("a failed listing is no listing:", answer)
		}
	}
	if _, ok := idptokens.New("http://x", "q", "").List(bg); ok {
		t.Fatal()
	}
	if _, ok := idptokens.New("http://127.0.0.1:1", "q", "s").List(bg); ok {
		t.Fatal()
	}
}

// A token states its life (capped at the idp's longest) and its
// repository. An idp older than the repository claim refuses it with 400
// naming it: the token is asked once more without it. Any other 400 is a
// refusal.
func TestCommissionLifeAndRepository(t *testing.T) {
	calls := 0
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var sent map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &sent)
		bodies = append(bodies, sent)
		if _, ok := sent["claims"].(map[string]any)["repository"]; ok {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":"invalid_request","error_description":"claims may name only [project, workspace, branch, agent, entity], not repository"}`))
			return
		}
		w.WriteHeader(201)
		_, _ = w.Write([]byte(`{"tokenId":"t1","token":"qits_tok_x","subject":"sub"}`))
	}))
	t.Cleanup(srv.Close)
	c := idptokens.New(srv.URL+"/idp", "qits", "s")
	got, err := c.Commission(bg, "ci-run", "7", map[string]string{"project": "p", "repository": "r"}, nil, 48*time.Hour)
	if err != nil || got.TokenID != "t1" || calls != 2 {
		t.Fatal(got, err, calls)
	}
	if bodies[0]["expiresIn"] != float64(86400) || bodies[1]["claims"].(map[string]any)["project"] != "p" {
		t.Fatal(bodies)
	}
	if _, ok := bodies[1]["claims"].(map[string]any)["repository"]; ok {
		t.Fatal("asked again with the claim the idp refused", bodies[1])
	}
	// A bound token is never asked again without its repository.
	calls = 0
	if _, err := c.CommissionBound(bg, "ci-run", "7", map[string]string{"project": "p", "repository": "r"}, nil, time.Hour); !errors.Is(err, idptokens.ErrRepositoryRefused) || calls != 1 {
		t.Fatal(err, calls)
	}
	if _, err := idptokens.New(srv.URL, "qits", "").CommissionBound(bg, "k", "1", nil, nil, 0); !errors.Is(err, idptokens.ErrNotWired) {
		t.Fatal(err)
	}

	f := &idp{status: 400, body: `{"error":"invalid_request","error_description":"expiresIn must be between 1 and 86400 seconds"}`}
	if _, err := f.start(t).Commission(bg, "ci-run", "7", map[string]string{"repository": "r"}, nil, time.Hour); err == nil {
		t.Fatal("another refusal was taken")
	}
	if f.sent["expiresIn"] != float64(3600) {
		t.Fatal(f.sent)
	}
}

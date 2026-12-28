package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/parity"
	"qits.wohlben.eu/qits-release-service/internal/projects"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

type oneTicket struct{ n int }

func (w *oneTicket) CreateTicket(context.Context, projects.Ticket) (string, error) {
	w.n++
	return "qits-900", nil
}

func (w *oneTicket) Comment(context.Context, string, string) error { return nil }

// A parity action answers 201 when the call did it and 200 with the same
// action when it was done before; the entry is named in the body
// (qits-3721).
func TestParityActionsAPI(t *testing.T) {
	ctx := context.Background()
	env := testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.Push("r1", "ticket/qits-1")
	s := env.Deps.Requests
	work := &oneTicket{}
	s.Work = work
	a, err := s.Open(ctx, "r1", "ticket/qits-1", "", requests.SystemCaller("tester"))
	if err != nil {
		t.Fatal(err)
	}
	r := a.Request
	q := store.Open(env.Deps.DB)
	b, _ := json.Marshal(parity.Report{Repository: "qits-ci-service", Counterpart: "qits-platform-access-monorepo", Entries: []parity.Entry{{
		Provider: "qits-ci-service", OperationID: "getRun", MadeBy: "qits-ci-service", LackedBy: "qits-platform-access-monorepo", Status: apigen.ParityStatusUnmatched.String()}}})
	if err := q.PutReport(ctx, store.PutReportParams{RequestID: r.ID, Sha: *r.MergedSha, Kind: parity.ReportKind, RepoID: "r1", Payload: b, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	rel, err := q.InsertRelease(ctx, store.InsertReleaseParams{RequestID: r.ID, FoldSha: *r.MergedSha, Mode: requests.ModeReal, Stage: "FINALIZED",
		Version: "1.0.0", Tag: "1.0.0", Plan: []byte(`{}`), CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Deps.DB.Exec(ctx, `update release_release set tagged_at = now() where id = $1`, rel.ID); err != nil {
		t.Fatal(err)
	}

	c := client{t, env, env.Idp.MintWith(t, map[string]any{"project": "p1"}, "qits:agent")}
	const path = "/release/api/projects/qits/parity/tickets"
	body := `{"provider":"qits-ci-service","operationId":"getRun","madeBy":"qits-ci-service","kind":"add"}`
	// An agent of another project is refused by who it is, before its
	// body is read: the slug qits names p1.
	other := client{t, env, env.Idp.MintWith(t, map[string]any{"project": "p2"}, "qits:agent")}
	for _, b := range []string{body, `not json`, `{}`} {
		if code, got := other.do("POST", path, b); code != http.StatusForbidden {
			t.Fatalf("an agent of p2, %s: %d %v", b, code, got)
		}
	}
	if code, got := other.do("POST", "/release/api/projects/nowhere/parity/tickets", body); code != http.StatusNotFound {
		t.Fatalf("an agent of p2 on a project nothing names: %d %v", code, got)
	}
	code, got := c.do("POST", path, body)
	if code != http.StatusCreated || got["ticket"] != "qits-900" || got["kind"] != "add" || got["state"] != "done" {
		t.Fatalf("%d %v", code, got)
	}
	code, got = c.do("POST", path, body)
	if code != http.StatusOK || got["ticket"] != "qits-900" || work.n != 1 {
		t.Fatalf("%d %v (%d filed)", code, got, work.n)
	}
	code, got = c.do("GET", "/release/api/projects/qits/parity", "")
	repos, _ := got["repositories"].([]any)
	if code != http.StatusOK || len(repos) != 1 {
		t.Fatalf("%d %v", code, got)
	}
	entries, _ := repos[0].(map[string]any)["entries"].([]any)
	if len(entries) != 1 || field(entries[0].(map[string]any), "actions", "add", "ticket") != "qits-900" ||
		field(entries[0].(map[string]any), "actions", "ignore") != nil {
		t.Fatalf("%v", entries)
	}
	for query, want := range map[string]int{"repository=QITS-CI-Service&unmatched=true": 1, "repository=r1": 1, "repository=nobody": 0} {
		code, got = c.do("GET", "/release/api/projects/qits/parity?"+query, "")
		if all, _ := got["entries"].([]any); code != http.StatusOK || len(all) != want {
			t.Fatalf("%s: %d %v", query, code, got)
		}
	}
	if code, _ = c.do("GET", "/release/api/projects/qits/parity?unmatched=x", ""); code != http.StatusBadRequest {
		t.Fatalf("a bad switch: %d", code)
	}
	if code, _ = c.do("POST", path, `{"provider":"qits-ci-service","operationId":"nope","madeBy":"qits-ci-service","kind":"add"}`); code != http.StatusNotFound {
		t.Fatalf("an unknown entry: %d", code)
	}
	if code, _ = c.do("POST", path, `not json`); code != http.StatusBadRequest {
		t.Fatalf("a bad body: %d", code)
	}
	for name, admin := range map[string]client{"a person": {t, env, env.Idp.Mint(t, "qits:admin")}, "an admin agent": adminAgent(t, env, "p2")} {
		if code, got = admin.do("POST", "/release/api/projects/qits/parity/ignores", `{"provider":"qits-ci-service","operationId":"getRun","madeBy":"qits-ci-service"}`); code != http.StatusBadRequest {
			t.Fatalf("an ignore of %s without its reason: %d %v", name, code, got)
		}
	}
}

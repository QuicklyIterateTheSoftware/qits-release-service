package requests_test

import (
	"encoding/json"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/parity"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

func entry(op, status string) parity.Entry {
	return parity.Entry{Provider: "qits-ci-service", OperationID: op, MadeBy: "qits-ci-service", LackedBy: "qits-platform-access-monorepo",
		Status: status, Pact: "pacts/qits-ci-service_qits-x-service.json"}
}

// putParity stores a parity report of the request's fold.
func putParity(t *testing.T, q *store.Queries, r requests.View, entries ...parity.Entry) {
	t.Helper()
	b, _ := json.Marshal(parity.Report{Repository: "qits-ci-service", Counterpart: "qits-platform-access-monorepo", CounterpartAt: "release 1", Entries: entries})
	if err := q.PutReport(ctx, store.PutReportParams{RequestID: r.ID, Sha: *r.MergedSha, Kind: parity.ReportKind, RepoID: repo, Payload: b, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

// A request's parity report shows what its fold adds to main's unmatched
// entries and which it closes, main being the newest release's report (for
// a released request, the newest one before its own release); the
// project's parity is each repository's newest released report, its own
// operations only (qits-3721).
func TestTheParityReportAndItsDeltaAgainstMain(t *testing.T) {
	env, s, gh := setup(t)
	q := store.Open(env.Deps.DB)
	r1 := open(t, s, branch(gh, "ticket/qits-1")).Request

	// No report yet: parity is null.
	got, err := s.Reports(ctx, repo, r1.ID)
	if err != nil || got.Sha == nil || *got.Sha != *r1.MergedSha || got.Parity != nil {
		t.Fatalf("%+v %v", got, err)
	}
	// A report and no release: no main, no delta.
	putParity(t, q, r1, entry("getRun", apigen.ParityStatusUnmatched.String()), entry("listRuns", apigen.ParityStatusUnmatched.String()), entry("retryRun", apigen.ParityStatusUnmatched.String()),
		parity.Entry{Provider: "qits-ci-service", OperationID: "token", MadeBy: "qits-platform-access-monorepo", LackedBy: "qits-ci-service", Status: apigen.ParityStatusUnmatched.String()})
	got, err = s.Reports(ctx, repo, r1.ID)
	if err != nil || got.Parity == nil || got.Parity.Main != nil || got.Parity.Unmatched != 4 || len(got.Parity.Added) != 0 || len(got.Parity.Entries) != 4 {
		t.Fatalf("%+v %v", got.Parity, err)
	}
	// r1 releases; r2 folds after it.
	rel, err := q.InsertRelease(ctx, store.InsertReleaseParams{RequestID: r1.ID, FoldSha: *r1.MergedSha, Mode: requests.ModeReal, Stage: "FINALIZED",
		Version: "1.2.3", Tag: "1.2.3", Plan: []byte(`{}`), CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Deps.DB.Exec(ctx, `update release_release set tagged_at = now() - interval '2 minutes' where id = $1`, rel.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Deps.DB.Exec(ctx, `update release_request set state = 'FINALIZED', version = '1.2.3' where id = $1`, r1.ID); err != nil {
		t.Fatal(err)
	}
	// main as r1 itself sees it is not its own release.
	if got, _ = s.Reports(ctx, repo, r1.ID); got.Parity.Main != nil {
		t.Fatalf("r1 against itself: %+v", got.Parity.Main)
	}
	r2 := open(t, s, branch(gh, "ticket/qits-2")).Request
	ignored := entry("retryRun", apigen.ParityStatusIgnored.String())
	ignored.Reason = "retries are a terminal habit"
	putParity(t, q, r2, entry("getRun", apigen.ParityStatusUnmatched.String()), ignored, entry("watchRun", apigen.ParityStatusUnmatched.String()))
	got, err = s.Reports(ctx, repo, r2.ID)
	if err != nil || got.Parity == nil || got.Parity.Main == nil {
		t.Fatalf("%+v %v", got, err)
	}
	p := got.Parity
	if p.Main.Version != "1.2.3" || p.Main.Sha != *r1.MergedSha || p.Main.Unmatched != 4 || p.Unmatched != 2 || p.Ignored != 1 {
		t.Fatalf("%+v %+v", p.Main, p)
	}
	if len(p.Added) != 1 || p.Added[0].OperationID != "watchRun" {
		t.Fatalf("added %+v", p.Added)
	}
	if len(p.Closed) != 3 || p.Closed[0].OperationID != "listRuns" || p.Closed[0].Now.String() != "matched" ||
		p.Closed[1].OperationID != "retryRun" || p.Closed[1].Now.String() != "ignored" || p.Closed[2].OperationID != "token" || p.Closed[2].Now.String() != "matched" {
		t.Fatalf("closed %+v", p.Closed)
	}

	// r2 releases after r1. A finished request keeps the base its fold was
	// built on: r2's is still r1's release, and r1, released first, has
	// none, rather than r2's later release.
	rel2, err := q.InsertRelease(ctx, store.InsertReleaseParams{RequestID: r2.ID, FoldSha: *r2.MergedSha, Mode: requests.ModeReal, Stage: "FINALIZED",
		Version: "1.2.4", Tag: "1.2.4", Plan: []byte(`{}`), CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Deps.DB.Exec(ctx, `update release_release set tagged_at = now() - interval '1 minute' where id = $1`, rel2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Deps.DB.Exec(ctx, `update release_request set state = 'FINALIZED', version = '1.2.4' where id = $1`, r2.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.Reports(ctx, repo, r1.ID); got.Parity.Main != nil {
		t.Fatalf("r1 against a later release: %+v", got.Parity.Main)
	}
	if got, _ = s.Reports(ctx, repo, r2.ID); got.Parity.Main == nil || got.Parity.Main.Version != "1.2.3" || len(got.Parity.Added) != 1 {
		t.Fatalf("r2 after its release: %+v", got.Parity)
	}
	// An open request is still measured against the newest release.
	r3 := open(t, s, branch(gh, "ticket/qits-3")).Request
	putParity(t, q, r3, entry("getRun", apigen.ParityStatusUnmatched.String()))
	if got, _ = s.Reports(ctx, repo, r3.ID); got.Parity.Main == nil || got.Parity.Main.Version != "1.2.4" ||
		len(got.Parity.Added) != 0 || len(got.Parity.Closed) != 1 || got.Parity.Closed[0].OperationID != "watchRun" {
		t.Fatalf("r3 open: %+v", got.Parity)
	}

	// The project's parity: r2's release, its own operations only.
	pp, err := s.ProjectParity(ctx, "qits", "", false)
	if err != nil || len(pp.Repositories) != 1 {
		t.Fatalf("%+v %v", pp, err)
	}
	rp := pp.Repositories[0]
	if text(rp.RepoName) != "qits-ci-service" || rp.Version != "1.2.4" || rp.Unmatched != 2 || rp.Ignored != 1 || len(rp.Entries) != 3 || rp.Counterpart != "qits-platform-access-monorepo" {
		t.Fatalf("%+v", rp)
	}
	if pp, err = s.ProjectParity(ctx, "another", "", false); err != nil || len(pp.Repositories) != 0 {
		t.Fatalf("%+v %v", pp, err)
	}
	if _, err := s.Reports(ctx, "r9", r2.ID); err == nil {
		t.Fatal("another repository's request answered")
	}
}

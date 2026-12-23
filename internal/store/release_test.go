package store_test

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// A release is one row per request and fold: a second insert of the same
// fold answers no row. The live list skips ended and not-yet-due rows;
// the retry list takes the failed rows of a FAILED, retryable request at
// that fold.
func TestReleaseRows(t *testing.T) {
	pool := testkit.Database(t)
	q := store.New(pool)
	put(t, q, row("a", "r", 1, "READY", at(0)))
	put(t, q, row("b", "r", 2, "RELEASED", at(1)))
	if _, err := pool.Exec(ctx, `update release_request set merged_sha = 'f1' where id = 'a'`); err != nil {
		t.Fatal(err)
	}
	ready, err := q.ListReadyWithoutRelease(ctx)
	if err != nil || len(ready) != 1 || ready[0].ID != "a" {
		t.Fatalf("%v %v", ready, err)
	}
	ins := store.InsertReleaseParams{RequestID: "a", FoldSha: "f1", Mode: "REAL", Stage: "PLANNED", Version: "2026.1.1", Tag: "2026.1.1", Plan: []byte(`{}`), CreatedAt: at(2)}
	rel, err := q.InsertRelease(ctx, ins)
	if err != nil || rel.ID == 0 {
		t.Fatal(err)
	}
	if _, err := q.InsertRelease(ctx, ins); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a second release of one fold: %v", err)
	}
	if err := q.SetReleaseApplication(ctx, store.SetReleaseApplicationParams{ID: rel.ID, Application: ptr("qits-x")}); err != nil {
		t.Fatal(err)
	}
	if got, err := q.GetLatestRelease(ctx, "a"); err != nil || got.Application == nil || *got.Application != "qits-x" {
		t.Fatalf("%v %+v", err, got)
	}
	if ready, _ = q.ListReadyWithoutRelease(ctx); len(ready) != 0 {
		t.Fatalf("%v", ready)
	}
	live, err := q.ListLiveReleases(ctx, at(3))
	if err != nil || len(live) != 1 {
		t.Fatalf("%v %v", live, err)
	}
	rel.Stage, rel.DueAt, rel.Attempts, rel.ReleaseSha = "FAILED", ptr(at(10)), 2, ptr("s1")
	save := store.SaveReleaseParams{ID: rel.ID, Stage: rel.Stage, Version: rel.Version, Tag: rel.Tag, Plan: rel.Plan,
		Attempts: rel.Attempts, ReleaseSha: rel.ReleaseSha, DueAt: rel.DueAt, UpdatedAt: at(4), FromStage: "TAGGED"}
	if n, err := q.SaveRelease(ctx, save); err != nil || n != 0 {
		t.Fatal("saved from a stage it is not at", n, err)
	}
	save.FromStage = "PLANNED"
	if n, err := q.SaveRelease(ctx, save); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if live, _ = q.ListLiveReleases(ctx, at(3)); len(live) != 0 {
		t.Fatalf("a failed release is live: %v", live)
	}
	if err := q.SetRequestState(ctx, store.SetRequestStateParams{ID: "a", State: "FAILED", UpdatedAt: at(5)}); err != nil {
		t.Fatal(err)
	}
	if n, err := q.SetRequestRelease(ctx, store.SetRequestReleaseParams{ID: "a", Version: ptr("x"), Retryable: true, State: "READY"}); err != nil || n != 0 {
		t.Fatal("written in a state it is not in", n, err)
	}
	if n, err := q.SetRequestRelease(ctx, store.SetRequestReleaseParams{ID: "a", Version: ptr("2026.1.1"), Retryable: true, State: "FAILED"}); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if n, err := q.SetRequestStateFrom(ctx, store.SetRequestStateFromParams{ID: "a", State: "RELEASED", UpdatedAt: at(5), FromState: "READY"}); err != nil || n != 0 {
		t.Fatal("moved from a state it is not in", n, err)
	}
	if retry, err := q.ListReleasesToRetry(ctx, at(5)); err != nil || len(retry) != 0 {
		t.Fatalf("retried before due: %v %v", retry, err)
	}
	if retry, err := q.ListReleasesToRetry(ctx, at(11)); err != nil || len(retry) != 1 || retry[0].Attempts != 2 {
		t.Fatalf("%v %v", retry, err)
	}
	got, err := q.GetReleaseOfFold(ctx, store.GetReleaseOfFoldParams{RequestID: "a", FoldSha: "f1"})
	if err != nil || got.Stage != "FAILED" {
		t.Fatalf("%+v %v", got, err)
	}
	if latest, err := q.GetLatestRelease(ctx, "a"); err != nil || latest.ID != rel.ID {
		t.Fatalf("%+v %v", latest, err)
	}
	if others, err := q.ListInFlightReleasesOfRepository(ctx, store.ListInFlightReleasesOfRepositoryParams{RepoID: "r", ID: "a"}); err != nil || len(others) != 1 || others[0].ID != "b" {
		t.Fatalf("%v %v", others, err)
	}
	// A request cutting its tag is in flight too.
	if _, err := pool.Exec(ctx, `update release_release set stage = 'CUTTING' where id = $1`, rel.ID); err != nil {
		t.Fatal(err)
	}
	if others, err := q.ListInFlightReleasesOfRepository(ctx, store.ListInFlightReleasesOfRepositoryParams{RepoID: "r", ID: "b"}); err != nil || len(others) != 1 || others[0].ID != "a" {
		t.Fatalf("%v %v", others, err)
	}
	// A deployment verdict counts once, for exactly its application and
	// version, while PENDING; the rerun re-arms a failed one.
	if _, err := pool.Exec(ctx, `update release_release set stage = 'DEPLOYING', deploy_state = 'PENDING', application = 'app' where id = $1`, rel.ID); err != nil {
		t.Fatal(err)
	}
	if deploying, err := q.ListReleasesDeploying(ctx, store.ListReleasesDeployingParams{Tag: rel.Tag, Application: ptr("app")}); err != nil || len(deploying) != 1 {
		t.Fatalf("%v %v", deploying, err)
	}
	verdict := store.SetReleaseDeployParams{ID: rel.ID, Tag: "1.1.1", Application: ptr("app"), DeployState: ptr("FAILED"), UpdatedAt: at(7)}
	if n, _ := q.SetReleaseDeploy(ctx, verdict); n != 0 {
		t.Fatal("another version counted")
	}
	verdict.Tag = rel.Tag
	if n, _ := q.SetReleaseDeploy(ctx, verdict); n != 1 {
		t.Fatal("the verdict did not count")
	}
	// A failure counts again until one went live; nothing counts after.
	if n, _ := q.SetReleaseDeploy(ctx, verdict); n != 1 {
		t.Fatal("a second failure did not count")
	}
	if n, err := q.RearmReleaseDeploy(ctx, store.RearmReleaseDeployParams{ID: rel.ID, UpdatedAt: at(8)}); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	verdict.DeployState = ptr("PASSED")
	if n, _ := q.SetReleaseDeploy(ctx, verdict); n != 1 {
		t.Fatal("a live verdict did not count")
	}
	if n, _ := q.SetReleaseDeploy(ctx, verdict); n != 0 {
		t.Fatal("a verdict counted after a live one")
	}
	if n, err := q.SetDeployHoldFrom(ctx, store.SetDeployHoldFromParams{ID: "a", DeployHold: true, FromState: "NOT-ITS-STATE"}); err != nil || n != 0 {
		t.Fatal("a hold was written over another state", n, err)
	}
	if err := q.SetDeployHold(ctx, store.SetDeployHoldParams{ID: "a", DeployHold: true, DeployHoldBy: ptr("alice"), DeployHoldAt: ptr(at(6)), DeployHoldReason: ptr("wait")}); err != nil {
		t.Fatal(err)
	}
	r, err := q.GetRequest(ctx, "a")
	if err != nil || !r.DeployHold || !r.Retryable || *r.Version != "2026.1.1" {
		t.Fatalf("%+v %v", r, err)
	}
}

// An ended request owes the cleanup of its refs until it is done; a failed
// cleanup is owed again when due.
func TestRefCleanupRows(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("a", "r", 1, "WITHDRAWN", at(0)))
	put(t, q, row("b", "r", 2, "PENDING", at(1)))
	owed, err := q.ListRequestsOwingRefCleanup(ctx, store.ListRequestsOwingRefCleanupParams{EndedStates: []string{"WITHDRAWN"}, Now: at(2)})
	if err != nil || len(owed) != 1 || owed[0].ID != "a" {
		t.Fatalf("%v %v", owed, err)
	}
	if kinds, err := q.ListAutomationKindsOfRequest(ctx, "a"); err != nil || len(kinds) != 0 {
		t.Fatalf("%v %v", kinds, err)
	}
	if err := q.SetRefsFailed(ctx, store.SetRefsFailedParams{ID: "a", RefsDueAt: ptr(at(10))}); err != nil {
		t.Fatal(err)
	}
	if owed, _ = q.ListRequestsOwingRefCleanup(ctx, store.ListRequestsOwingRefCleanupParams{EndedStates: []string{"WITHDRAWN"}, Now: at(5)}); len(owed) != 0 {
		t.Fatalf("not due yet: %v", owed)
	}
	if err := q.SetRefsDeleted(ctx, store.SetRefsDeletedParams{ID: "a", RefsDeletedAt: ptr(at(11))}); err != nil {
		t.Fatal(err)
	}
	if owed, _ = q.ListRequestsOwingRefCleanup(ctx, store.ListRequestsOwingRefCleanupParams{EndedStates: []string{"WITHDRAWN"}, Now: at(20)}); len(owed) != 0 {
		t.Fatalf("cleaned twice: %v", owed)
	}
}

// Only a finished release of the repository itself counts, the imported
// history's too (qits-4842).
func TestRepositoryWasReleased(t *testing.T) {
	pool := testkit.Database(t)
	q := store.New(pool)
	was := func(repo string) bool {
		t.Helper()
		got, err := q.RepositoryWasReleased(ctx, repo)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	for i, state := range []string{"PENDING", "READY", "RELEASED", "FAILED", "OBSOLETE", "WITHDRAWN"} {
		put(t, q, row("r-"+state, "r", int64(i+1), state, at(i)))
	}
	put(t, q, row("other", "s", 1, "FINALIZED", at(9)))
	if was("r") || !was("s") {
		t.Fatalf("r %v, s %v", was("r"), was("s"))
	}
	put(t, q, row("done", "r", 9, "FINALIZED", at(9)))
	if _, err := pool.Exec(ctx, `update release_request set legacy = true where id = 'done'`); err != nil {
		t.Fatal(err)
	}
	if !was("r") {
		t.Fatal("a finished release does not count")
	}
}

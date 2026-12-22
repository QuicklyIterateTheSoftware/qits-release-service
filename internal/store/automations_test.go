package store_test

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

func automation(t *testing.T, q *store.Queries, id, request, sha, kind, state string) store.ReleaseAutomation {
	t.Helper()
	a, err := q.InsertAutomation(ctx, store.InsertAutomationParams{ID: id, RequestID: request, Sha: sha, Kind: kind,
		State: state, Trigger: "FOLD", CreatedAt: at(1)})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// A kind's row reads back, a second insert keeps the first, an update and
// a run again move it, and the fold takes a committed row in once.
func TestAutomationRows(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	a := automation(t, q, "a1", "1", "s1", "entity-diagram", "REQUESTED")
	if a.Attempt != 1 || a.Trigger != "FOLD" || len(a.Paths) != 0 {
		t.Fatalf("%+v", a)
	}
	if _, err := q.InsertAutomation(ctx, store.InsertAutomationParams{ID: "a2", RequestID: "1", Sha: "s1",
		Kind: "entity-diagram", State: "FRESH", Trigger: "FOLD", CreatedAt: at(2)}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a second row of the kind: %v", err)
	}
	a, err := q.UpdateAutomation(ctx, store.UpdateAutomationParams{ID: "a1", State: "COMMITTED", Detail: ptr("pushed"),
		Generation: ptr(int64(3)), ResultSha: ptr("c1"), Paths: []string{"docs/database/x.md"}, Failure: []byte(`{"exitCode":1}`),
		Changes: []byte(`[]`), UpdatedAt: at(3)})
	if err != nil || a.State != "COMMITTED" || *a.Generation != 3 || a.Paths[0] != "docs/database/x.md" {
		t.Fatalf("%v %+v", err, a)
	}
	for _, get := range []func() (store.ReleaseAutomation, error){
		func() (store.ReleaseAutomation, error) {
			return q.GetAutomation(ctx, store.GetAutomationParams{RequestID: "1", Sha: "s1", Kind: "entity-diagram"})
		},
	} {
		if got, err := get(); err != nil || got.ID != "a1" || *got.ResultSha != "c1" {
			t.Fatalf("%v %+v", err, got)
		}
	}
	automation(t, q, "a3", "1", "s1", "cli-tapes", "FRESH")
	at1, err := q.ListAutomationsAt(ctx, store.ListAutomationsAtParams{RequestID: "1", Sha: "s1"})
	if err != nil || len(at1) != 2 || at1[0].Kind != "cli-tapes" {
		t.Fatalf("%v %+v", err, at1)
	}
	folding, err := q.ListAutomationsToFold(ctx, store.ListAutomationsToFoldParams{RequestID: "1", Sha: "s1"})
	if err != nil || len(folding) != 1 || folding[0].ID != "a1" {
		t.Fatalf("%v %+v", err, folding)
	}
	if err := q.SetAutomationFolded(ctx, store.SetAutomationFoldedParams{ID: "a1", FoldedSha: ptr("s2"), UpdatedAt: at(4)}); err != nil {
		t.Fatal(err)
	}
	if folding, _ := q.ListAutomationsToFold(ctx, store.ListAutomationsToFoldParams{RequestID: "1", Sha: "s1"}); len(folding) != 0 {
		t.Fatalf("a folded row is folded again: %+v", folding)
	}
	a, err = q.RequestAutomationAgain(ctx, store.RequestAutomationAgainParams{ID: "a1", Detail: "asked again", At: at(5)})
	if err != nil || a.State != "REQUESTED" || a.Trigger != "MANUAL" || a.Attempt != 2 || a.ResultSha != nil ||
		a.FoldedSha != nil || a.Generation != nil || len(a.Paths) != 0 || a.Failure != nil {
		t.Fatalf("%v %+v", err, a)
	}
}

// The live rows come with their request; superseding ends only the rows of
// the request's other folds still under way and not yet folded.
func TestLiveAndSupersededAutomations(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	automation(t, q, "old-run", "1", "old", "cli-tapes", "RUNNING")
	automation(t, q, "old-fresh", "1", "old", "entity-diagram", "FRESH")
	automation(t, q, "old-wait", "1", "old", "screenshot-baselines", "WAITING")
	automation(t, q, "new", "1", "new", "cli-tapes", "REQUESTED")
	live, err := q.ListLiveAutomations(ctx)
	if err != nil || len(live) != 3 || live[0].ReleaseRequest.ID != "1" {
		t.Fatalf("%v %+v", err, live)
	}
	ended, err := q.SupersedeAutomations(ctx, store.SupersedeAutomationsParams{RequestID: "1", Sha: "new", Detail: "a newer fold", At: at(5)})
	if err != nil || len(ended) != 2 {
		t.Fatalf("%v %+v", err, ended)
	}
	for _, a := range ended {
		if a.State != "SUPERSEDED" || *a.Detail != "a newer fold" || a.Sha != "old" {
			t.Fatalf("%+v", a)
		}
	}
	if a, _ := q.GetAutomation(ctx, store.GetAutomationParams{RequestID: "1", Sha: "new", Kind: "cli-tapes"}); a.State != "REQUESTED" {
		t.Fatalf("%+v", a)
	}
}

// A fold's decision is kept once; the newest earlier one is found; a kind's
// history follows the decisions; a request is to decide until its fold is.
func TestAutomationFolds(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	if err := q.UpdateRequest(ctx, store.UpdateRequestParams{ID: "1", State: "FOLDED", MergedSha: ptr("s2"), UpdatedAt: at(1)}); err != nil {
		t.Fatal(err)
	}
	todo, err := q.ListFoldsToDecide(ctx, []string{"FOLDED"})
	if err != nil || len(todo) != 1 || todo[0].ID != "1" {
		t.Fatalf("%v %+v", err, todo)
	}
	for i, sha := range []string{"s1", "s2"} {
		f, err := q.InsertAutomationFold(ctx, store.InsertAutomationFoldParams{RequestID: "1", Sha: sha, AutomationOnly: i == 1, DecidedAt: at(i + 1)})
		if err != nil || f.Sha != sha {
			t.Fatalf("%v %+v", err, f)
		}
		automation(t, q, "a"+sha, "1", sha, "cli-tapes", "FRESH")
	}
	if _, err := q.InsertAutomationFold(ctx, store.InsertAutomationFoldParams{RequestID: "1", Sha: "s2", DecidedAt: at(9)}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a second decision: %v", err)
	}
	if todo, _ := q.ListFoldsToDecide(ctx, []string{"FOLDED"}); len(todo) != 0 {
		t.Fatalf("%+v", todo)
	}
	if f, err := q.GetAutomationFold(ctx, store.GetAutomationFoldParams{RequestID: "1", Sha: "s2"}); err != nil || !f.AutomationOnly {
		t.Fatalf("%v %+v", err, f)
	}
	if f, err := q.NewestDecidedFold(ctx, store.NewestDecidedFoldParams{RequestID: "1", Sha: "s2"}); err != nil || f.Sha != "s1" {
		t.Fatalf("%v %+v", err, f)
	}
	// The rows a fold took in, and no other fold's or request's.
	if err := q.SetAutomationFolded(ctx, store.SetAutomationFoldedParams{ID: "as1", FoldedSha: ptr("s2"), UpdatedAt: at(3)}); err != nil {
		t.Fatal(err)
	}
	for want, p := range map[int]store.ListAutomationsFoldedAtParams{
		1: {RequestID: "1", FoldedShas: []string{"s1", "s2"}},
		0: {RequestID: "2", FoldedShas: []string{"s2"}},
	} {
		if got, err := q.ListAutomationsFoldedAt(ctx, p); err != nil || len(got) != want || want == 1 && got[0].ID != "as1" {
			t.Fatalf("%+v: %v %+v", p, err, got)
		}
	}
	if h, err := q.ListAutomationFolds(ctx, store.ListAutomationFoldsParams{RequestID: "1", Limit: 5}); err != nil || len(h) != 2 || h[0].Sha != "s2" {
		t.Fatalf("%v %+v", err, h)
	}
}

// The newest waiver of a fold is read; a bump ask is kept and a newer one
// replaces its changes but never forgets that an ask opened the request.
func TestWaiversAndBumps(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	if _, err := q.WaiverAt(ctx, store.WaiverAtParams{RequestID: "1", MergedSha: "s1"}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
	for i, id := range []string{"w1", "w2"} {
		if err := q.InsertWaiver(ctx, store.InsertWaiverParams{ID: id, RequestID: "1", MergedSha: "s1", Actor: "ann", Reason: id, WaivedAt: at(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if w, err := q.WaiverAt(ctx, store.WaiverAtParams{RequestID: "1", MergedSha: "s1"}); err != nil || w.ID != "w2" {
		t.Fatalf("%v %+v", err, w)
	}
	if _, err := q.UpsertDependencyBump(ctx, store.UpsertDependencyBumpParams{RequestID: "1", Changes: []byte(`[1]`), AskedBy: "m", AskedAt: at(1), Opened: true}); err != nil {
		t.Fatal(err)
	}
	b, err := q.UpsertDependencyBump(ctx, store.UpsertDependencyBumpParams{RequestID: "1", Changes: []byte(`[2]`), AskedBy: "m", AskedAt: at(2)})
	if err != nil || string(b.Changes) != "[2]" || !b.Opened {
		t.Fatalf("%v %+v", err, b)
	}
	if got, err := q.GetDependencyBump(ctx, "1"); err != nil || !got.AskedAt.Equal(at(2)) {
		t.Fatalf("%v %+v", err, got)
	}
}

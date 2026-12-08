package store_test

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// A pair is made once; its Java state, folds and verdict follow the
// newest fold, and the comparison reads both sides.
func TestShadowPairs(t *testing.T) {
	q := store.New(testkit.Database(t))
	insert := func(id, repo string, opened int) {
		t.Helper()
		if err := q.InsertShadowPair(ctx, store.InsertShadowPairParams{
			JavaRequestID: id, JavaQualifiedID: ptr("java-" + id), RepoID: repo, ProjectID: "qits", JavaOpenedAt: at(opened), CreatedAt: at(opened),
		}); err != nil {
			t.Fatal(err)
		}
	}
	insert("j1", "r1", 1)
	insert("j1", "r9", 9) // the first one stays
	insert("j2", "r2", 2)
	p, err := q.GetShadowPair(ctx, "j1")
	if err != nil || p.RepoID != "r1" || !p.JavaOpenedAt.Equal(at(1)) || p.ReleaseRequestID != nil {
		t.Fatalf("%v %+v", err, p)
	}
	if _, err := q.GetShadowPair(ctx, "nope"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}

	if err := q.SetShadowJavaState(ctx, store.SetShadowJavaStateParams{JavaRequestID: "j1", State: "PENDING", RepoName: ptr("qits-x"), At: at(3)}); err != nil {
		t.Fatal(err)
	}
	if err := q.SetShadowJavaState(ctx, store.SetShadowJavaStateParams{JavaRequestID: "j1", State: "RELEASED", EndedState: ptr("RELEASED"), At: at(4)}); err != nil {
		t.Fatal(err)
	}
	if p, _ = q.GetShadowPair(ctx, "j1"); *p.JavaState != "RELEASED" || *p.JavaEndedState != "RELEASED" || *p.RepoName != "qits-x" || *p.JavaQualifiedID != "java-j1" {
		t.Fatalf("%+v", p)
	}

	// A fold, its verdict, a newer fold clears the verdict, a verdict on
	// another fold does nothing.
	for _, f := range []struct {
		sha string
		at  int
	}{{"a", 5}, {"a", 6}, {"b", 8}} {
		if err := q.InsertShadowJavaFold(ctx, store.InsertShadowJavaFoldParams{JavaRequestID: "j1", Sha: f.sha, FoldedAt: at(f.at)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.SetShadowJavaFold(ctx, store.SetShadowJavaFoldParams{JavaRequestID: "j1", Sha: "a", FoldedAt: ptr(at(5)), At: at(5)}); err != nil {
		t.Fatal(err)
	}
	if err := q.SetShadowJavaVerdict(ctx, store.SetShadowJavaVerdictParams{JavaRequestID: "j1", Verdict: "GREEN", Sha: "a", VerdictAt: at(7), At: at(7)}); err != nil {
		t.Fatal(err)
	}
	// The same fold again keeps its verdict.
	_ = q.SetShadowJavaFold(ctx, store.SetShadowJavaFoldParams{JavaRequestID: "j1", Sha: "a", FoldedAt: ptr(at(6)), At: at(6)})
	if p, _ = q.GetShadowPair(ctx, "j1"); *p.JavaVerdict != "GREEN" || !p.JavaFoldAt.Equal(at(5)) {
		t.Fatalf("%+v", p)
	}
	rows, err := q.ListShadowComparisons(ctx, store.ListShadowComparisonsParams{})
	if err != nil || len(rows) != 2 || rows[0].JavaRequestID != "j2" || rows[1].JavaVerdictFoldAt == nil || !rows[1].JavaVerdictFoldAt.Equal(at(5)) {
		t.Fatalf("%v %+v", err, rows)
	}
	_ = q.SetShadowJavaFold(ctx, store.SetShadowJavaFoldParams{JavaRequestID: "j1", Sha: "b", FoldedAt: ptr(at(8)), At: at(8)})
	_ = q.SetShadowJavaVerdict(ctx, store.SetShadowJavaVerdictParams{JavaRequestID: "j1", Verdict: "RED", Sha: "a", VerdictAt: at(9), At: at(9)})
	if p, _ = q.GetShadowPair(ctx, "j1"); p.JavaVerdict != nil || *p.JavaFoldSha != "b" {
		t.Fatalf("%+v", p)
	}

	// This service's side: its request, its first landed fold and verdict.
	put(t, q, row("1", "r1", 1, "FOLDED", at(10)))
	sha := "c"
	if err := q.UpdateRequest(ctx, store.UpdateRequestParams{ID: "1", State: "FOLDED", MergedSha: &sha, UpdatedAt: at(11)}); err != nil {
		t.Fatal(err)
	}
	for _, f := range []int{12, 14} {
		if _, err := q.InsertFold(ctx, store.InsertFoldParams{RequestID: "1", StartedAt: at(f - 1), FinishedAt: at(f), Outcome: "FOLDED", Sha: &sha, Parents: []string{}, Heads: []byte("[]")}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := q.UpsertVerdict(ctx, store.UpsertVerdictParams{RequestID: "1", Sha: sha, State: "GREEN", CreatedAt: at(20)}); err != nil {
		t.Fatal(err)
	}
	if err := q.SetShadowMirror(ctx, store.SetShadowMirrorParams{JavaRequestID: "j1", ReleaseRequestID: ptr("1"), ReleaseQualifiedID: ptr("x-rr-1"), Detail: ptr("why"), At: at(21)}); err != nil {
		t.Fatal(err)
	}
	rows, err = q.ListShadowComparisons(ctx, store.ListShadowComparisonsParams{RepoID: ptr("r1"), MaxRows: ptr(int64(5))})
	if err != nil || len(rows) != 1 {
		t.Fatalf("%v %+v", err, rows)
	}
	r := rows[0]
	if *r.ReleaseState != "FOLDED" || *r.ReleaseFoldSha != "c" || !r.ReleaseFoldAt.Equal(at(12)) || *r.ReleaseBuildState != "GREEN" ||
		!r.ReleaseVerdictAt.Equal(at(20)) || !r.ReleaseCreatedAt.Equal(at(10)) || *r.Detail != "why" || r.JavaVerdictFoldAt != nil {
		t.Fatalf("%+v", r)
	}
	if rows, _ = q.ListShadowComparisons(ctx, store.ListShadowComparisonsParams{MaxRows: ptr(int64(1))}); len(rows) != 1 {
		t.Fatalf("%d", len(rows))
	}
}

// A mirror of a released Java request is held while open, with its fold's
// verdict; the first end's time and the version stay.
func TestHeldShadowPairs(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("m1", "r", 1, "FOLDED", at(0)))
	if err := q.UpdateRequest(ctx, store.UpdateRequestParams{ID: "m1", State: "FOLDED", MergedSha: ptr("f1"), UpdatedAt: at(1)}); err != nil {
		t.Fatal(err)
	}
	if err := q.InsertShadowPair(ctx, store.InsertShadowPairParams{JavaRequestID: "j1", RepoID: "r", ProjectID: "p", JavaOpenedAt: at(0), CreatedAt: at(0)}); err != nil {
		t.Fatal(err)
	}
	if err := q.SetShadowMirror(ctx, store.SetShadowMirrorParams{JavaRequestID: "j1", ReleaseRequestID: ptr("m1"), At: at(1)}); err != nil {
		t.Fatal(err)
	}
	list := func() []store.ListHeldShadowPairsRow {
		t.Helper()
		rows, err := q.ListHeldShadowPairs(ctx, store.ListHeldShadowPairsParams{Held: []string{"RELEASED", "FINALIZED"}, Open: []string{"FOLDED"}})
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	if len(list()) != 0 {
		t.Fatal("held before Java ended")
	}
	for i, st := range []string{"RELEASED", "FINALIZED"} {
		if err := q.SetShadowJavaState(ctx, store.SetShadowJavaStateParams{JavaRequestID: "j1", State: st, EndedState: ptr(st), Version: ptr("1.0"), At: at(2 + i)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := q.UpsertVerdict(ctx, store.UpsertVerdictParams{RequestID: "m1", Sha: "f1", State: "GREEN", CreatedAt: at(4)}); err != nil {
		t.Fatal(err)
	}
	got := list()
	if len(got) != 1 || got[0].ReleaseRequestID != "m1" || !got[0].EndedAt.Equal(at(2)) || *got[0].JavaVersion != "1.0" || *got[0].BuildState != "GREEN" {
		t.Fatalf("%+v", got)
	}
}

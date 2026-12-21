package store_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

var open = []string{"PENDING", "FOLDED", "QUEUED"}

// Every open request gets one volume, keyed rel-<qualified id>, owed at
// once; a second call owes nothing new, and an ended request none.
func TestEnsureVolumes(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "PENDING", at(0)))
	put(t, q, row("2", "a", 2, "WITHDRAWN", at(1)))
	p := row("3", "a", 3, "QUEUED", at(2))
	p.QualifiedID = "X-RR-3"
	put(t, q, p)
	made, err := q.EnsureVolumes(ctx, open)
	if err != nil || len(made) != 2 {
		t.Fatalf("%v %+v", err, made)
	}
	v, err := q.GetVolume(ctx, "3")
	if err != nil || v.WorkKey != "rel-x-rr-3" || v.State != "COMMISSIONING" || v.Attempts != 0 || v.TargetID != nil {
		t.Fatalf("%v %+v", err, v)
	}
	if again, err := q.EnsureVolumes(ctx, open); err != nil || len(again) != 0 {
		t.Fatalf("%v %+v", err, again)
	}
	if _, err := q.GetVolume(ctx, "2"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("an ended request got a volume: %v", err)
	}
}

// A volume moves through its states; the due and ended lists find it.
func TestVolumeLife(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "PENDING", at(0)))
	put(t, q, row("2", "a", 2, "PENDING", at(1)))
	if _, err := q.EnsureVolumes(ctx, open); err != nil {
		t.Fatal(err)
	}
	clock, _ := q.Clock(ctx)
	later := clock.Add(3600e9)
	if err := q.UpdateVolume(ctx, store.UpdateVolumeParams{RequestID: "2", State: "COMMISSIONING", Attempts: 1,
		Detail: ptr("down"), DueAt: later, UpdatedAt: clock}); err != nil {
		t.Fatal(err)
	}
	due, err := q.ListDueVolumes(ctx, clock.Add(1e9))
	if err != nil || len(due) != 1 || due[0].RequestID != "1" {
		t.Fatalf("%v %+v", err, due)
	}
	if err := q.UpdateVolume(ctx, store.UpdateVolumeParams{RequestID: "1", State: "HELD", TargetID: ptr("t1"),
		VolumeName: ptr("vol"), DueAt: clock, UpdatedAt: clock}); err != nil {
		t.Fatal(err)
	}
	v, _ := q.GetVolume(ctx, "1")
	if v.State != "HELD" || *v.TargetID != "t1" || *v.VolumeName != "vol" {
		t.Fatalf("%+v", v)
	}
	if ended, err := q.ListVolumesOfEndedRequests(ctx, open); err != nil || len(ended) != 0 {
		t.Fatalf("%v %+v", err, ended)
	}
	if err := q.UpdateRequest(ctx, store.UpdateRequestParams{ID: "1", State: "WITHDRAWN", UpdatedAt: at(9)}); err != nil {
		t.Fatal(err)
	}
	ended, err := q.ListVolumesOfEndedRequests(ctx, open)
	if err != nil || len(ended) != 1 || ended[0].RequestID != "1" {
		t.Fatalf("%v %+v", err, ended)
	}
}

// A held volume of a folded request is listed until its worktrees are
// lined up with the fold, and again when the fold moves.
func TestVolumesToSync(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	if _, err := q.EnsureVolumes(ctx, open); err != nil {
		t.Fatal(err)
	}
	folding := []string{"PENDING", "FOLDED"}
	if rows, err := q.ListVolumesToSync(ctx, folding); err != nil || len(rows) != 0 {
		t.Fatalf("an unheld volume is listed: %v %+v", err, rows)
	}
	_ = q.UpdateVolume(ctx, store.UpdateVolumeParams{RequestID: "1", State: "HELD", DueAt: at(0), UpdatedAt: at(0)})
	if rows, err := q.ListVolumesToSync(ctx, folding); err != nil || len(rows) != 0 {
		t.Fatalf("a request with no fold is listed: %v %+v", err, rows)
	}
	_ = q.UpdateRequest(ctx, store.UpdateRequestParams{ID: "1", State: "FOLDED", MergedSha: ptr("aa"), UpdatedAt: at(1)})
	rows, err := q.ListVolumesToSync(ctx, folding)
	if err != nil || len(rows) != 1 || rows[0].ReleaseRequest.ID != "1" || rows[0].ReleaseVolume.WorkKey != "rel-x-rr-1" {
		t.Fatalf("%v %+v", err, rows)
	}
	if err := q.SetSyncedSha(ctx, store.SetSyncedShaParams{RequestID: "1", SyncedSha: ptr("aa")}); err != nil {
		t.Fatal(err)
	}
	if rows, _ := q.ListVolumesToSync(ctx, folding); len(rows) != 0 {
		t.Fatalf("a synced volume is listed: %+v", rows)
	}
}

func worktree(t *testing.T, q *store.Queries, req, kind, name string) store.ReleaseWorktree {
	t.Helper()
	w, err := q.InsertWorktree(ctx, store.InsertWorktreeParams{RequestID: req, Kind: kind, Name: name,
		Path: "/workspace/" + kind + "/" + name, Branch: name, UpdatedAt: at(0)})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// A worktree is unique per kind and name and per path; a move counts its
// generation, and the unplanned list finds it on a held volume only.
func TestWorktrees(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	_, _ = q.EnsureVolumes(ctx, open)
	w := worktree(t, q, "1", "SOURCE", "main")
	f := worktree(t, q, "1", "FOLD", "rel/x/fold")
	if w.State != "WAITING" || w.Generation != 0 || w.Planned != 0 || w.WantedSha != nil {
		t.Fatalf("%+v", w)
	}
	if _, err := q.InsertWorktree(ctx, store.InsertWorktreeParams{RequestID: "1", Kind: "SOURCE", Name: "main",
		Path: "/other", Branch: "main", UpdatedAt: at(0)}); code(err) != uniqueViolation {
		t.Fatalf("a second main: %v", err)
	}
	if _, err := q.InsertWorktree(ctx, store.InsertWorktreeParams{RequestID: "1", Kind: "SOURCE", Name: "x",
		Path: w.Path, Branch: "x", UpdatedAt: at(0)}); code(err) != uniqueViolation {
		t.Fatalf("a second worktree on one path: %v", err)
	}
	m, err := q.MoveWorktree(ctx, store.MoveWorktreeParams{ID: w.ID, WantedSha: ptr("s1"), UpdatedAt: at(1)})
	if err != nil || m.Generation != 1 || *m.WantedSha != "s1" || m.State != "WAITING" {
		t.Fatalf("%v %+v", err, m)
	}
	if rows, _ := q.ListUnplannedWorktrees(ctx); len(rows) != 0 {
		t.Fatalf("listed before the volume is held: %+v", rows)
	}
	_ = q.UpdateVolume(ctx, store.UpdateVolumeParams{RequestID: "1", State: "HELD", DueAt: at(0), UpdatedAt: at(0)})
	rows, err := q.ListUnplannedWorktrees(ctx)
	if err != nil || len(rows) != 1 || rows[0].ID != w.ID {
		t.Fatalf("%v %+v", err, rows)
	}
	if err := q.SetWorktreePlanned(ctx, store.SetWorktreePlannedParams{ID: w.ID, Planned: 1}); err != nil {
		t.Fatal(err)
	}
	if err := q.SetWorktreeSha(ctx, store.SetWorktreeShaParams{ID: w.ID, Sha: ptr("s1")}); err != nil {
		t.Fatal(err)
	}
	if err := q.SetWorktreeState(ctx, store.SetWorktreeStateParams{ID: w.ID, State: "READY", Detail: ptr("d"), UpdatedAt: at(2)}); err != nil {
		t.Fatal(err)
	}
	got, err := q.GetWorktreeByName(ctx, store.GetWorktreeByNameParams{RequestID: "1", Kind: "SOURCE", Name: "main"})
	if err != nil || got.State != "READY" || *got.Sha != "s1" || got.Planned != 1 || *got.Detail != "d" {
		t.Fatalf("%v %+v", err, got)
	}
	if rows, _ := q.ListUnplannedWorktrees(ctx); len(rows) != 0 {
		t.Fatalf("a planned worktree is listed: %+v", rows)
	}
	all, err := q.ListWorktrees(ctx, "1")
	if err != nil || len(all) != 2 || all[0].ID != f.ID || all[1].ID != w.ID {
		t.Fatalf("%v %+v", err, all)
	}
	if one, err := q.GetWorktree(ctx, f.ID); err != nil || one.Kind != "FOLD" {
		t.Fatalf("%v %+v", err, one)
	}
}

func step(t *testing.T, q *store.Queries, w store.ReleaseWorktree, gen int64, pos int32, name, state string) store.ReleaseStepRun {
	t.Helper()
	s, err := q.InsertStepRun(ctx, store.InsertStepRunParams{RequestID: w.RequestID, WorktreeID: w.ID, Generation: gen,
		Position: pos, Phase: "dependencies", Step: name, Owner: "archetype", Sha: "s", Digest: "d", State: state, CreatedAt: at(int(pos))})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.SetStepMemory(ctx, store.SetStepMemoryParams{ID: s.ID, MemoryMb: ptr(int32(1000))}); err != nil {
		t.Fatal(err)
	}
	if err := q.SetStepTarget(ctx, store.SetStepTargetParams{ID: s.ID, TargetID: ptr("t1")}); err != nil {
		t.Fatal(err)
	}
	if s, err = q.GetStepRun(ctx, s.ID); err != nil || *s.MemoryMb != 1000 || *s.TargetID != "t1" {
		t.Fatalf("%v %+v", err, s)
	}
	return s
}

func stepIDs(rows []store.ReleaseStepRun) []int64 {
	out := []int64{}
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

// Step runs: the live lists in run order, a failure skips the rest of its
// move, and the last good run of a step is found by its digest.
func TestStepRuns(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	w := worktree(t, q, "1", "SOURCE", "main")
	other := worktree(t, q, "1", "SOURCE", "b")
	a := step(t, q, w, 1, 1, "a", "QUEUED")
	b := step(t, q, w, 1, 0, "b", "RUNNING")
	c := step(t, q, other, 1, 0, "c", "QUEUED")
	done := step(t, q, w, 1, 2, "d", "SUCCEEDED")
	live, err := q.ListLiveSteps(ctx)
	if err != nil || !slices.Equal(stepIDs(live), []int64{b.ID, a.ID, c.ID}) {
		t.Fatalf("%v %v", err, stepIDs(live))
	}
	if rows, err := q.ListLiveStepsOfWorktree(ctx, w.ID); err != nil || !slices.Equal(stepIDs(rows), []int64{b.ID, a.ID}) {
		t.Fatalf("%v %v", err, stepIDs(rows))
	}
	if rows, err := q.ListLiveStepsOfRequest(ctx, "1"); err != nil || !slices.Equal(stepIDs(rows), []int64{a.ID, b.ID, c.ID}) {
		t.Fatalf("%v %v", err, stepIDs(rows))
	}
	skipped, err := q.SkipQueued(ctx, store.SkipQueuedParams{WorktreeID: w.ID, Generation: 1, Detail: "an earlier step failed", At: at(5)})
	if err != nil || !slices.Equal(stepIDs(skipped), []int64{a.ID}) || skipped[0].State != "SKIPPED" || *skipped[0].Detail != "an earlier step failed" {
		t.Fatalf("%v %+v", err, skipped)
	}
	started := at(6)
	if err := q.UpdateStepRun(ctx, store.UpdateStepRunParams{ID: b.ID, State: "FAILED", OwnerRef: ptr("o"), LeaseID: ptr("l"),
		Attempt: 2, ExitCode: ptr(int32(137)), OomKilled: ptr(true), Detail: ptr("oom"), StartedAt: &started, FinishedAt: &started,
		UpdatedAt: started}); err != nil {
		t.Fatal(err)
	}
	got, err := q.GetStepRun(ctx, b.ID)
	if err != nil || got.State != "FAILED" || *got.ExitCode != 137 || !*got.OomKilled || got.Attempt != 2 || *got.LeaseID != "l" {
		t.Fatalf("%v %+v", err, got)
	}
	good, err := q.LastGoodStep(ctx, store.LastGoodStepParams{WorktreeID: w.ID, Phase: "dependencies", Step: "d", Digest: "d"})
	if err != nil || good.ID != done.ID {
		t.Fatalf("%v %+v", err, good)
	}
	if _, err := q.LastGoodStep(ctx, store.LastGoodStepParams{WorktreeID: w.ID, Phase: "dependencies", Step: "d", Digest: "other"}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("another digest: %v", err)
	}
	all, err := q.ListStepRuns(ctx, "1")
	if err != nil || !slices.Equal(stepIDs(all), []int64{done.ID, c.ID, b.ID, a.ID}) {
		t.Fatalf("%v %v", err, stepIDs(all))
	}
	auto, err := q.InsertStepRun(ctx, store.InsertStepRunParams{RequestID: "1", WorktreeID: w.ID, Generation: 2, Phase: "automation",
		Step: "run cli-tapes", Owner: "platform", Sha: "s", Digest: "d", State: "QUEUED", CreatedAt: at(9)})
	if err != nil {
		t.Fatal(err)
	}
	runs, err := q.ListAutomationStepRuns(ctx, store.ListAutomationStepRunsParams{RequestID: "1", Sha: "s"})
	if err != nil || len(runs) != 1 || runs[0].ID != auto.ID || runs[0].Step != "run cli-tapes" {
		t.Fatalf("%v %+v", err, runs)
	}
}

// The checkout's queries are errors, never empty answers, on a database
// that does not answer.
func TestCheckoutQueriesWithoutADatabase(t *testing.T) {
	q := store.New(testkit.Database(t))
	gone, cancel := context.WithCancel(ctx)
	cancel()
	calls := map[string]func() error{
		"EnsureVolumes":              func() error { _, err := q.EnsureVolumes(gone, open); return err },
		"GetVolume":                  func() error { _, err := q.GetVolume(gone, "1"); return err },
		"ListDueVolumes":             func() error { _, err := q.ListDueVolumes(gone, at(0)); return err },
		"ListVolumesOfEndedRequests": func() error { _, err := q.ListVolumesOfEndedRequests(gone, open); return err },
		"UpdateVolume":               func() error { return q.UpdateVolume(gone, store.UpdateVolumeParams{}) },
		"ListVolumesToSync":          func() error { _, err := q.ListVolumesToSync(gone, open); return err },
		"SetSyncedSha":               func() error { return q.SetSyncedSha(gone, store.SetSyncedShaParams{}) },
		"InsertWorktree":             func() error { _, err := q.InsertWorktree(gone, store.InsertWorktreeParams{}); return err },
		"GetWorktree":                func() error { _, err := q.GetWorktree(gone, 1); return err },
		"GetWorktreeByName":          func() error { _, err := q.GetWorktreeByName(gone, store.GetWorktreeByNameParams{}); return err },
		"ListWorktrees":              func() error { _, err := q.ListWorktrees(gone, "1"); return err },
		"MoveWorktree":               func() error { _, err := q.MoveWorktree(gone, store.MoveWorktreeParams{}); return err },
		"SetWorktreeState":           func() error { return q.SetWorktreeState(gone, store.SetWorktreeStateParams{}) },
		"SetWorktreeSha":             func() error { return q.SetWorktreeSha(gone, store.SetWorktreeShaParams{}) },
		"SetWorktreePlanned":         func() error { return q.SetWorktreePlanned(gone, store.SetWorktreePlannedParams{}) },
		"ListUnplannedWorktrees":     func() error { _, err := q.ListUnplannedWorktrees(gone); return err },
		"InsertStepRun":              func() error { _, err := q.InsertStepRun(gone, store.InsertStepRunParams{}); return err },
		"GetStepRun":                 func() error { _, err := q.GetStepRun(gone, 1); return err },
		"UpdateStepRun":              func() error { return q.UpdateStepRun(gone, store.UpdateStepRunParams{}) },
		"ListLiveSteps":              func() error { _, err := q.ListLiveSteps(gone); return err },
		"ListLiveStepsOfWorktree":    func() error { _, err := q.ListLiveStepsOfWorktree(gone, 1); return err },
		"ListLiveStepsOfRequest":     func() error { _, err := q.ListLiveStepsOfRequest(gone, "1"); return err },
		"ListAutomationStepRuns": func() error {
			_, err := q.ListAutomationStepRuns(gone, store.ListAutomationStepRunsParams{})
			return err
		},
		"SkipQueued":              func() error { _, err := q.SkipQueued(gone, store.SkipQueuedParams{}); return err },
		"LastGoodStep":            func() error { _, err := q.LastGoodStep(gone, store.LastGoodStepParams{}); return err },
		"ListStepRuns":            func() error { _, err := q.ListStepRuns(gone, "1"); return err },
		"SetStepCredential":       func() error { return q.SetStepCredential(gone, store.SetStepCredentialParams{}) },
		"ListCredentialsToRevoke": func() error { _, err := q.ListCredentialsToRevoke(gone); return err },
		"ListLiveCredentials":     func() error { _, err := q.ListLiveCredentials(gone); return err },
	}
	for name, call := range calls {
		if err := call(); err == nil || errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A step's token is kept by id; the tokens of steps that hold no lease
// are the ones to delete.
func TestStepCredentials(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	w := worktree(t, q, "1", "FOLD", "fold")
	running := step(t, q, w, 1, 0, "a", "RUNNING")
	ended := step(t, q, w, 1, 1, "b", "SUCCEEDED")
	requeued := step(t, q, w, 1, 2, "c", "QUEUED")
	step(t, q, w, 1, 3, "d", "FAILED")
	for _, s := range []store.ReleaseStepRun{running, ended, requeued} {
		id := fmt.Sprintf("tok-%d", s.ID)
		if err := q.SetStepCredential(ctx, store.SetStepCredentialParams{ID: s.ID, CredentialID: &id}); err != nil {
			t.Fatal(err)
		}
	}
	gone, err := q.ListCredentialsToRevoke(ctx)
	if err != nil || len(gone) != 2 || gone[0].ID != ended.ID || gone[0].CredentialID != fmt.Sprintf("tok-%d", ended.ID) || gone[1].ID != requeued.ID {
		t.Fatalf("%v %+v", err, gone)
	}
	live, err := q.ListLiveCredentials(ctx)
	if err != nil || len(live) != 3 {
		t.Fatalf("%v %v", err, live)
	}
	if err := q.SetStepCredential(ctx, store.SetStepCredentialParams{ID: ended.ID}); err != nil {
		t.Fatal(err)
	}
	if gone, err = q.ListCredentialsToRevoke(ctx); err != nil || len(gone) != 1 {
		t.Fatalf("%v %+v", err, gone)
	}
	if got, err := q.GetStepRun(ctx, running.ID); err != nil || got.CredentialID == nil {
		t.Fatalf("%v %+v", err, got)
	}
}

// A list of the checkout the database stops while it runs is an error,
// never a short answer.
func TestACheckoutListTheDatabaseStopsIsAnError(t *testing.T) {
	pool := testkit.Database(t)
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	q := store.New(conn)
	lists := map[string]func() error{
		"EnsureVolumes":              func() error { _, err := q.EnsureVolumes(ctx, open); return err },
		"ListDueVolumes":             func() error { _, err := q.ListDueVolumes(ctx, at(0)); return err },
		"ListVolumesOfEndedRequests": func() error { _, err := q.ListVolumesOfEndedRequests(ctx, open); return err },
		"ListVolumesToSync":          func() error { _, err := q.ListVolumesToSync(ctx, open); return err },
		"ListWorktrees":              func() error { _, err := q.ListWorktrees(ctx, "1"); return err },
		"ListUnplannedWorktrees":     func() error { _, err := q.ListUnplannedWorktrees(ctx); return err },
		"ListLiveSteps":              func() error { _, err := q.ListLiveSteps(ctx); return err },
		"ListLiveStepsOfWorktree":    func() error { _, err := q.ListLiveStepsOfWorktree(ctx, 1); return err },
		"ListLiveStepsOfRequest":     func() error { _, err := q.ListLiveStepsOfRequest(ctx, "1"); return err },
		"SkipQueued": func() error {
			_, err := q.SkipQueued(ctx, store.SkipQueuedParams{WorktreeID: 1, Generation: 1, Detail: "x", At: at(0)})
			return err
		},
		"ListStepRuns": func() error { _, err := q.ListStepRuns(ctx, "1"); return err },
		"ListAutomationStepRuns": func() error {
			_, err := q.ListAutomationStepRuns(ctx, store.ListAutomationStepRunsParams{RequestID: "1", Sha: "s"})
			return err
		},
		"ListCredentialsToRevoke": func() error { _, err := q.ListCredentialsToRevoke(ctx); return err },
		"ListLiveCredentials":     func() error { _, err := q.ListLiveCredentials(ctx); return err },
	}
	for name, list := range lists {
		if err := list(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if _, err := conn.Exec(ctx, "set lock_timeout = '100ms'"); err != nil {
		t.Fatal(err)
	}
	locker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = locker.Rollback(ctx) }()
	if _, err := locker.Exec(ctx, "lock table release_request, release_volume, release_worktree, release_step_run in access exclusive mode"); err != nil {
		t.Fatal(err)
	}
	for name, list := range lists {
		if err := list(); code(err) != "55P03" {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A move that failed for a stale plan is listed while it is the newest
// move on a held volume; a replanned move names the generation it keeps.
func TestStalePlanFailures(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	_, _ = q.EnsureVolumes(ctx, open)
	_ = q.UpdateVolume(ctx, store.UpdateVolumeParams{RequestID: "1", State: "HELD", DueAt: at(0), UpdatedAt: at(0)})
	w := worktree(t, q, "1", "FOLD", "f")
	moved, err := q.MoveWorktree(ctx, store.MoveWorktreeParams{ID: w.ID, WantedSha: ptr("s"), UpdatedAt: at(1)})
	if err != nil {
		t.Fatal(err)
	}
	s := step(t, q, moved, moved.Generation, 0, "checkout", "QUEUED")
	if err := q.SetStepFailure(ctx, store.SetStepFailureParams{ID: s.ID, Failure: ptr("PLAN")}); err != nil {
		t.Fatal(err)
	}
	if err := q.UpdateStepRun(ctx, store.UpdateStepRunParams{ID: s.ID, State: "FAILED", Attempt: 1, UpdatedAt: at(2),
		Detail: ptr("the plan at 1234567 has no step dependencies/checkout doing what it did when it was planned")}); err != nil {
		t.Fatal(err)
	}
	if err := q.SetWorktreeState(ctx, store.SetWorktreeStateParams{ID: w.ID, State: "FAILED", UpdatedAt: at(2)}); err != nil {
		t.Fatal(err)
	}
	got, err := q.ListStalePlanFailures(ctx)
	if err != nil || len(got) != 1 || got[0].ID != s.ID {
		t.Fatalf("%v %+v", err, got)
	}
	again, err := q.MoveWorktree(ctx, store.MoveWorktreeParams{ID: w.ID, WantedSha: ptr("s"), UpdatedAt: at(3)})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.SetWorktreeReplanned(ctx, store.SetWorktreeReplannedParams{ID: w.ID, ReplannedFrom: &moved.Generation}); err != nil {
		t.Fatal(err)
	}
	if got, err = q.ListStalePlanFailures(ctx); err != nil || len(got) != 0 {
		t.Fatalf("an older move is listed: %v %+v", err, got)
	}
	if w, err = q.GetWorktree(ctx, w.ID); err != nil || w.ReplannedFrom == nil || *w.ReplannedFrom != again.Generation-1 {
		t.Fatalf("%v %+v", err, w)
	}
}

// A fold's worktree is lent once it is done at the release's fold, and then
// shares its path with the release's (V0052, qits-4251); of the worktrees
// that hold a path there is one, and the lent one is not planned.
func TestALentWorktreeSharesItsPath(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "READY", at(0)))
	insert := func(kind, name string) (store.ReleaseWorktree, error) {
		return q.InsertWorktree(ctx, store.InsertWorktreeParams{RequestID: "1", Kind: kind, Name: name, Path: "/workspace/fold", Branch: "b", UpdatedAt: at(0)})
	}
	w, err := insert("FOLD", "f")
	if err != nil {
		t.Fatal(err)
	}
	if w, err = q.MoveWorktree(ctx, store.MoveWorktreeParams{ID: w.ID, WantedSha: ptr("s"), UpdatedAt: at(1)}); err != nil {
		t.Fatal(err)
	}
	lend := func(sha string) error {
		_, err := q.LendFoldWorktree(ctx, store.LendFoldWorktreeParams{RequestID: "1", WantedSha: &sha, Detail: ptr("lent"), UpdatedAt: at(2)})
		return err
	}
	if err := lend("s"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a worktree not done was lent: %v", err)
	}
	_ = q.SetWorktreePlanned(ctx, store.SetWorktreePlannedParams{ID: w.ID, Planned: w.Generation})
	_ = q.SetWorktreeState(ctx, store.SetWorktreeStateParams{ID: w.ID, State: "READY", UpdatedAt: at(2)})
	if err := lend("other"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a worktree at another fold was lent: %v", err)
	}
	if _, err := insert("RELEASE", "1.0"); err == nil {
		t.Fatal("two worktrees hold one path")
	}
	if err := lend("s"); err != nil {
		t.Fatal(err)
	}
	if err := lend("s"); err != nil { // again, for a rerun of the release
		t.Fatal(err)
	}
	if _, err := insert("RELEASE", "1.0"); err != nil {
		t.Fatal(err)
	}
	if _, err := q.MoveWorktree(ctx, store.MoveWorktreeParams{ID: w.ID, WantedSha: ptr("t"), UpdatedAt: at(3)}); err == nil {
		t.Fatal("the fold took its path back while the release holds it")
	}
}

// The rollback written in V0052 gives each release a path of its own and its
// fold's worktree back, as a binary before qits-4251 knows them.
func TestTheRollbackOfLentWorktrees(t *testing.T) {
	db := testkit.Database(t)
	q := store.New(db)
	b, err := os.ReadFile("../../migrations/V0052__lent_worktree.sql")
	if err != nil {
		t.Fatal(err)
	}
	_, text, ok := strings.Cut(string(b), "-- rollback:begin\n")
	text, _, end := strings.Cut(text, "-- rollback:end")
	if !ok || !end {
		t.Fatal("V0052 names no rollback")
	}
	put(t, q, row("1", "a", 1, "RELEASED", at(0)))
	for _, w := range []struct{ kind, name, state string }{{"RELEASE", "1.0", "LEFT"}, {"FOLD", "f", "LENT"}, {"RELEASE", "1.1", "IN_BUILD"}} {
		if _, err := db.Exec(ctx, `insert into release_worktree (request_id, kind, name, path, branch, state, updated_at)
			values ('1', $1, $2, '/workspace/fold', 'b', $3, now())`, w.kind, w.name, w.state); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(ctx, strings.ReplaceAll(text, "--   ", "")); err != nil {
		t.Fatal(err)
	}
	all, err := q.ListWorktrees(ctx, "1")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, w := range all {
		got = append(got, w.Path+" "+w.State)
	}
	if want := "/workspace/fold READY,/workspace/rel/1.0 LEFT,/workspace/rel/1.1 IN_BUILD"; strings.Join(got, ",") != want {
		t.Fatalf("%q", got)
	}
}

// A move's pipeline and jobs, and a request's containers (qits-3601).
func TestPipelinesJobsAndContainers(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	_, _ = q.EnsureVolumes(ctx, open)
	w := worktree(t, q, "1", "FOLD", "f")
	moved, err := q.MoveWorktree(ctx, store.MoveWorktreeParams{ID: w.ID, WantedSha: ptr("s"), UpdatedAt: at(1)})
	if err != nil {
		t.Fatal(err)
	}
	cli := "2026.1201.1"
	p, err := q.EnsurePipeline(ctx, store.EnsurePipelineParams{RequestID: "1", FoldSha: "s", CreatedAt: at(1), CliVersion: &cli})
	if err != nil {
		t.Fatal(err)
	}
	// Asked again, for any move of the fold, the pipeline keeps its CLI
	// version (qits-4251).
	if got, err := q.GetPipeline(ctx, p.ID); err != nil || got.CliVersion == nil || *got.CliVersion != cli {
		t.Fatal(got, err)
	}
	other := "2026.1202.1"
	if again, err := q.EnsurePipeline(ctx, store.EnsurePipelineParams{RequestID: "1", FoldSha: "s", CreatedAt: at(2), CliVersion: &other}); err != nil || again.ID != p.ID || !again.CreatedAt.Equal(at(1)) || again.CliVersion == nil || *again.CliVersion != cli {
		t.Fatalf("%v %+v", err, again)
	}
	if got, err := q.GetPipelineOfFold(ctx, store.GetPipelineOfFoldParams{RequestID: "1", FoldSha: "s"}); err != nil || got.ID != p.ID {
		t.Fatalf("%v %+v", err, got)
	}
	// A pipeline that recorded no CLI takes the first one asked for later.
	bare, err := q.EnsurePipeline(ctx, store.EnsurePipelineParams{RequestID: "1", FoldSha: "t", CreatedAt: at(1)})
	if err != nil || bare.ID == p.ID || bare.CliVersion != nil {
		t.Fatalf("%v %+v", err, bare)
	}
	if bare, err = q.EnsurePipeline(ctx, store.EnsurePipelineParams{RequestID: "1", FoldSha: "t", CreatedAt: at(2), CliVersion: &other}); err != nil || bare.CliVersion == nil || *bare.CliVersion != other {
		t.Fatalf("%v %+v", err, bare)
	}
	if last, err := q.LastJobPosition(ctx, p.ID); err != nil || last != 0 {
		t.Fatalf("%v %d", err, last)
	}
	j, err := q.InsertJob(ctx, store.InsertJobParams{PipelineID: p.ID, Position: 1, Name: "checkout in the preparer", Place: "PREPARER",
		WorktreeID: w.ID, Generation: moved.Generation, Sha: "s", Kind: "FOLD", CreatedAt: at(1)})
	if err != nil {
		t.Fatal(err)
	}
	if last, err := q.LastJobPosition(ctx, p.ID); err != nil || last != 1 {
		t.Fatalf("%v %d", err, last)
	}
	s := step(t, q, moved, moved.Generation, 0, "checkout", "QUEUED")
	if err := q.SetStepJob(ctx, store.SetStepJobParams{ID: s.ID, JobID: &j.ID}); err != nil {
		t.Fatal(err)
	}
	if got, err := q.GetJob(ctx, j.ID); err != nil || got.Place != "PREPARER" {
		t.Fatalf("%v %+v", err, got)
	}
	if ps, err := q.ListPipelines(ctx, "1"); err != nil || len(ps) != 2 {
		t.Fatalf("%v %+v", err, ps)
	}
	if js, err := q.ListJobsOfRequest(ctx, "1"); err != nil || len(js) != 1 {
		t.Fatalf("%v %+v", err, js)
	}
	v, err := q.GetVolume(ctx, "1")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := q.GetVolumeByWorkKey(ctx, v.WorkKey); err != nil || got.RequestID != "1" {
		t.Fatalf("%v %+v", err, got)
	}
	if got, err := q.GetFoldWorktree(ctx, "1"); err != nil || got.ID != w.ID {
		t.Fatalf("%v %+v", err, got)
	}
	c, err := q.InsertContainer(ctx, store.InsertContainerParams{RequestID: "1", OwnerRef: "rel-a-c1", Image: "i", FoldGeneration: 1, CreatedAt: at(1)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.InsertContainer(ctx, store.InsertContainerParams{RequestID: "1", OwnerRef: "rel-a-c2", Image: "i", CreatedAt: at(1)}); err == nil {
		t.Fatal("two live containers for one request")
	}
	id := "ctr-1"
	if err := q.SetContainerID(ctx, store.SetContainerIDParams{ID: c.ID, ContainerID: &id, UpdatedAt: at(2)}); err != nil {
		t.Fatal(err)
	}
	if err := q.SetContainerIdle(ctx, store.SetContainerIdleParams{ID: c.ID, IdleSince: ptr(at(3)), UpdatedAt: at(3)}); err != nil {
		t.Fatal(err)
	}
	if got, err := q.LiveContainer(ctx, "1"); err != nil || got.IdleSince == nil || *got.ContainerID != id {
		t.Fatalf("%v %+v", err, got)
	}
	if got, err := q.GetContainerByRef(ctx, "rel-a-c1"); err != nil || got.ID != c.ID {
		t.Fatalf("%v %+v", err, got)
	}
	if live, err := q.ListLiveContainers(ctx); err != nil || len(live) != 1 {
		t.Fatalf("%v %+v", err, live)
	}
	if err := q.EndContainerByID(ctx, store.EndContainerByIDParams{ContainerID: &id, Detail: ptr("done"), UpdatedAt: at(4)}); err != nil {
		t.Fatal(err)
	}
	if err := q.EndContainer(ctx, store.EndContainerParams{ID: c.ID, Detail: ptr("again"), UpdatedAt: at(5)}); err != nil {
		t.Fatal(err)
	}
	all, err := q.ListContainersOfRequest(ctx, "1")
	if err != nil || len(all) != 1 || all[0].State != "ENDED" || *all[0].Detail != "done" {
		t.Fatalf("%v %+v", err, all)
	}
	if n, err := q.CountContainers(ctx, "1"); err != nil || n != 1 {
		t.Fatalf("%v %d", err, n)
	}
}

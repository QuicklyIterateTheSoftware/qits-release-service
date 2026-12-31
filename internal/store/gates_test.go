package store_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// A verdict reads back as written; writing it again keeps its first
// created_at and an unknown fold is no row.
func TestVerdicts(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	v, err := q.UpsertVerdict(ctx, store.UpsertVerdictParams{RequestID: "1", Sha: "s1", State: "WAITING", CreatedAt: at(1)})
	if err != nil || v.State != "WAITING" || !v.CreatedAt.Equal(at(1)) || !v.UpdatedAt.Equal(at(1)) || v.Reason != nil {
		t.Fatalf("%v %+v", err, v)
	}
	v, err = q.UpsertVerdict(ctx, store.UpsertVerdictParams{RequestID: "1", Sha: "s1", State: "RED", Reason: ptr("MEMORY"),
		StepRunID: ptr(int64(7)), Detail: ptr("oom"), CreatedAt: at(2)})
	if err != nil || v.State != "RED" || *v.Reason != "MEMORY" || *v.StepRunID != 7 || *v.Detail != "oom" ||
		!v.CreatedAt.Equal(at(1)) || !v.UpdatedAt.Equal(at(2)) {
		t.Fatalf("%v %+v", err, v)
	}
	got, err := q.GetVerdict(ctx, store.GetVerdictParams{RequestID: "1", Sha: "s1"})
	if err != nil || got.State != "RED" {
		t.Fatalf("%v %+v", err, got)
	}
	if _, err := q.GetVerdict(ctx, store.GetVerdictParams{RequestID: "1", Sha: "s2"}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("an unknown fold: %v", err)
	}
}

// Only the open verdicts of the request's other folds end.
func TestSupersedeVerdicts(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	put(t, q, row("2", "a", 2, "FOLDED", at(0)))
	for _, v := range []store.UpsertVerdictParams{
		{RequestID: "1", Sha: "old1", State: "WAITING"},
		{RequestID: "1", Sha: "old2", State: "RUNNING"},
		{RequestID: "1", Sha: "old3", State: "GREEN"},
		{RequestID: "1", Sha: "new", State: "RUNNING"},
		{RequestID: "2", Sha: "other", State: "WAITING"},
	} {
		v.CreatedAt = at(1)
		if _, err := q.UpsertVerdict(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	ended, err := q.SupersedeVerdicts(ctx, store.SupersedeVerdictsParams{RequestID: "1", Sha: "new", Detail: "a newer fold", At: at(5)})
	shas := []string{}
	for _, v := range ended {
		if v.State != "SUPERSEDED" || *v.Detail != "a newer fold" || !v.UpdatedAt.Equal(at(5)) {
			t.Fatalf("%+v", v)
		}
		shas = append(shas, v.Sha)
	}
	slices.Sort(shas)
	if err != nil || !slices.Equal(shas, []string{"old1", "old2"}) {
		t.Fatalf("%v %v", err, shas)
	}
	for sha, want := range map[string]string{"old3": "GREEN", "new": "RUNNING"} {
		if v, _ := q.GetVerdict(ctx, store.GetVerdictParams{RequestID: "1", Sha: sha}); v.State != want {
			t.Fatalf("%s: %+v", sha, v)
		}
	}
	if v, _ := q.GetVerdict(ctx, store.GetVerdictParams{RequestID: "2", Sha: "other"}); v.State != "WAITING" {
		t.Fatalf("another request: %+v", v)
	}
}

// Only a FOLD worktree whose newest move is planned and wants the
// request's fold is listed, with its request.
func TestListFoldWorktrees(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	_ = q.UpdateRequest(ctx, store.UpdateRequestParams{ID: "1", State: "FOLDED", MergedSha: ptr("m1"), UpdatedAt: at(1)})
	ready := worktree(t, q, "1", "FOLD", "ready")
	unplanned := worktree(t, q, "1", "FOLD", "unplanned")
	stale := worktree(t, q, "1", "FOLD", "stale")
	src := worktree(t, q, "1", "SOURCE", "main")
	worktree(t, q, "1", "FOLD", "unmoved")
	move := func(w store.ReleaseWorktree, sha string, plan bool) {
		m, err := q.MoveWorktree(ctx, store.MoveWorktreeParams{ID: w.ID, WantedSha: ptr(sha), UpdatedAt: at(2)})
		if err != nil {
			t.Fatal(err)
		}
		if plan {
			_ = q.SetWorktreePlanned(ctx, store.SetWorktreePlannedParams{ID: w.ID, Planned: m.Generation})
		}
	}
	move(ready, "m1", true)
	move(unplanned, "m1", false)
	move(stale, "m0", true)
	move(src, "m1", true)
	rows, err := q.ListFoldWorktrees(ctx)
	if err != nil || len(rows) != 1 || rows[0].ReleaseWorktree.ID != ready.ID || rows[0].ReleaseRequest.ID != "1" ||
		*rows[0].ReleaseRequest.MergedSha != "m1" {
		t.Fatalf("%v %+v", err, rows)
	}
	move(ready, "m1", false)
	if rows, _ := q.ListFoldWorktrees(ctx); len(rows) != 0 {
		t.Fatalf("a newer move is not planned yet: %+v", rows)
	}
	// Ended requests (WITHDRAWN, FINALIZED) are excluded so historical rows
	// never fill the limit and starve live requests of verdicts.
	put(t, q, row("2", "a", 2, "WITHDRAWN", at(0)))
	_ = q.UpdateRequest(ctx, store.UpdateRequestParams{ID: "2", State: "WITHDRAWN", MergedSha: ptr("m2"), UpdatedAt: at(1)})
	ended := worktree(t, q, "2", "FOLD", "ended")
	move(ended, "m2", true)
	if rows, _ := q.ListFoldWorktrees(ctx); len(rows) != 0 {
		t.Fatalf("a WITHDRAWN request was listed: %+v", rows)
	}
}

// A move's steps come in run order; failure and log tail are kept per step.
func TestStepsOfMove(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	w := worktree(t, q, "1", "FOLD", "fold")
	b := step(t, q, w, 1, 1, "b", "QUEUED")
	a := step(t, q, w, 1, 0, "a", "RUNNING")
	step(t, q, w, 2, 0, "c", "QUEUED")
	rows, err := q.ListStepsOfMove(ctx, store.ListStepsOfMoveParams{WorktreeID: w.ID, Generation: 1})
	if err != nil || !slices.Equal(stepIDs(rows), []int64{a.ID, b.ID}) {
		t.Fatalf("%v %v", err, stepIDs(rows))
	}
	if err := q.SetStepFailure(ctx, store.SetStepFailureParams{ID: a.ID, Failure: ptr("MEMORY")}); err != nil {
		t.Fatal(err)
	}
	if err := q.SetStepNonce(ctx, store.SetStepNonceParams{ID: a.ID, Nonce: ptr("0123456789abcdef0123456789abcdef")}); err != nil {
		t.Fatal(err)
	}
	if got, err := q.GetStepRun(ctx, a.ID); err != nil || got.Nonce == nil || *got.Nonce != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("%+v %v", got.Nonce, err)
	}
	if err := q.SetStepLogTail(ctx, store.SetStepLogTailParams{ID: a.ID, LogTail: ptr("line")}); err != nil {
		t.Fatal(err)
	}
	got, err := q.GetStepRun(ctx, a.ID)
	if err != nil || *got.Failure != "MEMORY" || *got.LogTail != "line" {
		t.Fatalf("%v %+v", err, got)
	}
	// They go with the attempt, not before (qits-5622).
	if err := q.SetStepFailures(ctx, store.SetStepFailuresParams{ID: a.ID, Failures: store.JSON([]byte(`{}`))}); err != nil {
		t.Fatal(err)
	}
	for _, attempt := range []int32{got.Attempt, got.Attempt + 1} {
		if err := q.UpdateStepRun(ctx, store.UpdateStepRunParams{ID: a.ID, State: "RUNNING", Attempt: attempt, UpdatedAt: got.UpdatedAt}); err != nil {
			t.Fatal(err)
		}
		if now, err := q.GetStepRun(ctx, a.ID); err != nil || (now.LogTail != nil) != (attempt == got.Attempt) || (now.Failures != nil) != (attempt == got.Attempt) {
			t.Fatalf("attempt %d: %v %+v", attempt, err, now)
		}
	}
	if other, _ := q.GetStepRun(ctx, b.ID); other.Failure != nil || other.LogTail != nil {
		t.Fatalf("another step changed: %+v", other)
	}
}

// A gate is one row per fold and kind; writing it again overwrites it.
func TestGates(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	for _, g := range []store.UpsertGateParams{
		{RequestID: "1", Sha: "s1", Kind: "ci", State: "PENDING", UpdatedAt: at(1)},
		{RequestID: "1", Sha: "s1", Kind: "approval", State: "PENDING", UpdatedAt: at(1)},
		{RequestID: "1", Sha: "s2", Kind: "ci", State: "PASSED", UpdatedAt: at(1)},
		{RequestID: "1", Sha: "s1", Kind: "ci", State: "FAILED", Detail: ptr("red"), UpdatedAt: at(2)},
	} {
		if err := q.UpsertGate(ctx, g); err != nil {
			t.Fatal(err)
		}
	}
	g, err := q.GetGate(ctx, store.GetGateParams{RequestID: "1", Sha: "s1", Kind: "ci"})
	if err != nil || g.State != "FAILED" || *g.Detail != "red" || !g.UpdatedAt.Equal(at(2)) {
		t.Fatalf("%v %+v", err, g)
	}
	all, err := q.ListGates(ctx, store.ListGatesParams{RequestID: "1", Sha: "s1"})
	if err != nil || len(all) != 2 || all[0].Kind != "approval" || all[1].Kind != "ci" {
		t.Fatalf("%v %+v", err, all)
	}
	if _, err := q.GetGate(ctx, store.GetGateParams{RequestID: "1", Sha: "s1", Kind: "automations"}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("an unknown kind: %v", err)
	}
}

// Requirements are kept once per fold in their order; reading a fold's
// requirements is marked once, and a fold with none still reads as read.
func TestRequirements(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	for _, r := range []store.InsertRequirementParams{
		{RequestID: "1", Sha: "s1", RequirementID: "b", Position: 0, Reason: "owner", Admits: []string{"person"}, Detail: []string{}, Items: []string{}},
		{RequestID: "1", Sha: "s1", RequirementID: "a", Position: 1, Reason: "two", Admits: []string{"person", "agent"},
			ExcludesAuthors: true, Detail: []string{"d"}, Items: []string{"d", "e"}},
		{RequestID: "1", Sha: "s1", RequirementID: "b", Position: 5, Reason: "again", Admits: []string{}, Detail: []string{}},
		{RequestID: "1", Sha: "s2", RequirementID: "c", Position: 0, Reason: "other", Admits: []string{}, Detail: []string{}},
	} {
		if err := q.InsertRequirement(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := q.ListRequirements(ctx, store.ListRequirementsParams{RequestID: "1", Sha: "s1"})
	if err != nil || len(rows) != 2 || rows[0].RequirementID != "b" || rows[0].Reason != "owner" || rows[1].RequirementID != "a" ||
		!rows[1].ExcludesAuthors || !slices.Equal(rows[1].Admits, []string{"person", "agent"}) || !slices.Equal(rows[1].Detail, []string{"d"}) {
		t.Fatalf("%v %+v", err, rows)
	}
	// Items are the whole list, empty where there is nothing to list and null
	// where they are not known.
	other, err := q.ListRequirements(ctx, store.ListRequirementsParams{RequestID: "1", Sha: "s2"})
	if err != nil || rows[0].Items == nil || len(rows[0].Items) != 0 || !slices.Equal(rows[1].Items, []string{"d", "e"}) || other[0].Items != nil {
		t.Fatalf("%v %+v %+v", err, rows, other)
	}
	if err := q.DeleteRequirements(ctx, store.DeleteRequirementsParams{RequestID: "1", Sha: "s1"}); err != nil {
		t.Fatal(err)
	}
	rows, _ = q.ListRequirements(ctx, store.ListRequirementsParams{RequestID: "1", Sha: "s1"})
	if other, _ = q.ListRequirements(ctx, store.ListRequirementsParams{RequestID: "1", Sha: "s2"}); len(rows) != 0 || len(other) != 1 {
		t.Fatalf("deleted one fold's: %+v, left %+v", rows, other)
	}
	reading := store.GetRequirementsReadingParams{RequestID: "1", Sha: "s3"}
	if _, err := q.GetRequirementsReading(ctx, reading); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
	// A reading made again keeps the newest base.
	for i, base := range []*string{nil, ptr("m1"), ptr("m2")} {
		if err := q.MarkRequirementsRead(ctx, store.MarkRequirementsReadParams{RequestID: "1", Sha: "s3", ReadAt: at(i), Base: base}); err != nil {
			t.Fatal(err)
		}
		got, err := q.GetRequirementsReading(ctx, reading)
		if err != nil || (got.Base == nil) != (base == nil) || base != nil && *got.Base != *base || !got.ReadAt.Equal(at(i)) {
			t.Fatalf("%v %+v", err, got)
		}
	}
	if _, err := q.GetRequirementsReading(ctx, store.GetRequirementsReadingParams{RequestID: "1", Sha: "s1"}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal("another fold reads as read")
	}
}

// A request's decisions list newest first, one fold's oldest first.
func TestApprovals(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	put(t, q, row("2", "a", 2, "FOLDED", at(0)))
	for _, a := range []store.InsertApprovalParams{
		{ID: "a1", RequestID: "1", MergedSha: "s1", Decision: "APPROVED", Actor: "p", Roles: []string{"person"}, DecidedAt: at(1)},
		{ID: "a3", RequestID: "1", MergedSha: "s2", Decision: "DECLINED", Actor: "q", Roles: []string{}, Note: ptr("no"), DecidedAt: at(3)},
		{ID: "a2", RequestID: "1", MergedSha: "s1", Decision: "APPROVED", Actor: "r", Roles: []string{"agent"}, DecidedAt: at(2)},
		{ID: "b1", RequestID: "1", MergedSha: "s1", Decision: "APPROVED", Actor: "s", Roles: []string{}, DecidedAt: at(2)},
		{ID: "x", RequestID: "2", MergedSha: "s1", Decision: "APPROVED", Actor: "p", Roles: []string{}, DecidedAt: at(9), Kind: "REQUEST"},
		{ID: "c1", RequestID: "1", MergedSha: "s0", Decision: "APPROVED", Actor: "t", Roles: []string{}, DecidedAt: at(0), Kind: "REQUEST", Given: []byte(`{"base": "m"}`)},
		{ID: "c2", RequestID: "1", MergedSha: "s9", Decision: "APPROVED", Actor: "u", Roles: []string{}, DecidedAt: at(4), Kind: "SHA"},
	} {
		if a.Kind == "" {
			a.Kind = "SHA"
		}
		if err := q.InsertApproval(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.InsertApproval(ctx, store.InsertApprovalParams{ID: "a1", RequestID: "1", MergedSha: "s1", Decision: "APPROVED",
		Actor: "p", Roles: []string{}, DecidedAt: at(1), Kind: "SHA"}); code(err) != uniqueViolation {
		t.Fatalf("an id twice: %v", err)
	}
	approvalIDs := func(rows []store.ReleaseApproval) []string {
		out := []string{}
		for _, r := range rows {
			out = append(out, r.ID)
		}
		return out
	}
	all, err := q.ListApprovals(ctx, "1")
	if err != nil || !slices.Equal(approvalIDs(all), []string{"c2", "a3", "b1", "a2", "a1", "c1"}) || *all[1].Note != "no" {
		t.Fatalf("%v %v", err, approvalIDs(all))
	}
	// At s1: its own decisions and the REQUEST decision of another fold
	// (c1), never another fold's SHA decision (a3, c2) nor another
	// request's (x).
	fold, err := q.ListApprovalsStanding(ctx, store.ListApprovalsStandingParams{RequestID: "1", MergedSha: "s1"})
	if err != nil || !slices.Equal(approvalIDs(fold), []string{"c1", "a1", "a2", "b1"}) || !slices.Equal(fold[2].Roles, []string{"agent"}) ||
		fold[0].Kind != "REQUEST" || fold[1].Kind != "SHA" || string(fold[0].Given) != `{"base": "m"}` || fold[1].Given != nil {
		t.Fatalf("%v %+v", err, fold)
	}
	// The kind is one of two.
	if err := q.InsertApproval(ctx, store.InsertApprovalParams{ID: "k", RequestID: "1", MergedSha: "s1", Decision: "APPROVED",
		Actor: "p", Roles: []string{}, DecidedAt: at(1), Kind: "FOLD"}); code(err) != checkViolation {
		t.Fatalf("an unknown kind: %v", err)
	}
	// Revoking marks only matching active APPROVED rows and excludes them from
	// standing/timing queries while preserving ListApprovals history (qits-6100).
	revoked, err := q.RevokeApprovals(ctx, store.RevokeApprovalsParams{
		RevokedAt: at(10), RevokedBy: "alice", RevokedByAgentID: ptr("agent-1"), RequestID: "1", Ids: []string{"a1", "c1", "a3"},
	})
	if err != nil || revoked != 2 {
		t.Fatalf("revoke: rows=%d err=%v", revoked, err)
	}
	foldAfter, err := q.ListApprovalsStanding(ctx, store.ListApprovalsStandingParams{RequestID: "1", MergedSha: "s1"})
	if err != nil || !slices.Equal(approvalIDs(foldAfter), []string{"a2", "b1"}) {
		t.Fatalf("standing after revoke: %v %v", err, approvalIDs(foldAfter))
	}
	standingOf, err := q.ListApprovalsStandingOf(ctx, store.ListApprovalsStandingOfParams{Ids: []string{"1"}, Shas: []string{"s1"}})
	if err != nil || !slices.Equal(approvalIDs(standingOf), []string{"a2", "b1"}) {
		t.Fatalf("standingOf after revoke: %v %v", err, approvalIDs(standingOf))
	}
	allAfter, err := q.ListApprovals(ctx, "1")
	if err != nil || len(allAfter) != 6 {
		t.Fatalf("history after revoke: %v %d", err, len(allAfter))
	}
	for _, r := range allAfter {
		if r.ID == "a1" || r.ID == "c1" {
			if r.RevokedAt == nil || r.RevokedBy == nil || *r.RevokedBy != "alice" || r.RevokedByAgentID == nil || *r.RevokedByAgentID != "agent-1" {
				t.Fatalf("expected revoked metadata on %s: %+v", r.ID, r)
			}
		} else if r.RevokedAt != nil {
			t.Fatalf("row %s should not be revoked: %+v", r.ID, r)
		}
	}
}

// A notice is fresh once; a second one answers no row. The notices left
// behind are those of other folds not voided; the notices at a fold skip
// the empty requirement.
func TestNotices(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	put(t, q, row("2", "a", 2, "FOLDED", at(0)))
	notice := func(req, sha, id, state string) {
		t.Helper()
		fresh, err := q.InsertNotice(ctx, store.InsertNoticeParams{RequestID: req, Sha: sha, RequirementID: id, State: state, AnnouncedAt: at(1)})
		if err != nil || !fresh {
			t.Fatalf("%v %v", err, fresh)
		}
	}
	notice("1", "s1", "b", "OPEN")
	notice("1", "s1", "b", "SATISFIED")
	notice("1", "s1", "a", "OPEN")
	notice("1", "s1", "v", "OPEN")
	notice("1", "s1", "v", "VOID")
	notice("1", "s0", "a", "OPEN")
	notice("1", "s2", "c", "OPEN")
	notice("1", "s2", "", "OPEN")
	notice("2", "s1", "z", "OPEN")
	if fresh, err := q.InsertNotice(ctx, store.InsertNoticeParams{RequestID: "1", Sha: "s1", RequirementID: "a", State: "OPEN",
		AnnouncedAt: at(2)}); !errors.Is(err, pgx.ErrNoRows) || fresh {
		t.Fatalf("a notice twice: %v %v", err, fresh)
	}
	left, err := q.ListNoticesLeftBehind(ctx, store.ListNoticesLeftBehindParams{RequestID: "1", Sha: "s2"})
	want := []store.ListNoticesLeftBehindRow{{Sha: "s0", RequirementID: "a"}, {Sha: "s1", RequirementID: "a"}, {Sha: "s1", RequirementID: "b"}}
	if err != nil || !slices.Equal(left, want) {
		t.Fatalf("%v %+v", err, left)
	}
	at1, err := q.ListNoticesAt(ctx, store.ListNoticesAtParams{RequestID: "1", Sha: "s1"})
	if err != nil || !slices.Equal(at1, []string{"a", "b", "v"}) {
		t.Fatalf("%v %v", err, at1)
	}
	if at2, err := q.ListNoticesAt(ctx, store.ListNoticesAtParams{RequestID: "1", Sha: "s2"}); err != nil || !slices.Equal(at2, []string{"c"}) {
		t.Fatalf("%v %v", err, at2)
	}
	// Only the named requirements of that fold announced in one of the states
	// are forgotten, each whole.
	if err := q.ForgetNotices(ctx, store.ForgetNoticesParams{RequestID: "1", Sha: "s1", RequirementIds: []string{"a", "b"},
		States: []string{"SATISFIED", "VOID"}}); err != nil {
		t.Fatal(err)
	}
	if at1, err = q.ListNoticesAt(ctx, store.ListNoticesAtParams{RequestID: "1", Sha: "s1"}); err != nil || !slices.Equal(at1, []string{"a", "v"}) {
		t.Fatalf("%v %v", err, at1)
	}
	notice("1", "s1", "b", "OPEN")
}

// An override is one per pair; writing it again overwrites it.
func TestOverrides(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	put(t, q, row("2", "b", 1, "FOLDED", at(0)))
	put(t, q, row("3", "c", 1, "FOLDED", at(0)))
	for _, o := range []store.UpsertOverrideParams{
		{RequestID: "1", UpstreamRequestID: "3", DecidedBy: "p", DecidedAt: at(1)},
		{RequestID: "1", UpstreamRequestID: "2", DecidedBy: "p", DecidedAt: at(1)},
		{RequestID: "1", UpstreamRequestID: "2", DecidedBy: "desk", DecidedAt: at(2), Note: ptr("ok")},
	} {
		if err := q.UpsertOverride(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.UpsertOverride(ctx, store.UpsertOverrideParams{RequestID: "1", UpstreamRequestID: "nope", DecidedBy: "p",
		DecidedAt: at(1)}); code(err) != foreignKeyViolation {
		t.Fatalf("an unknown upstream: %v", err)
	}
	rows, err := q.ListOverrides(ctx, "1")
	if err != nil || len(rows) != 2 || rows[0].UpstreamRequestID != "2" || rows[0].DecidedBy != "desk" || *rows[0].Note != "ok" ||
		!rows[0].DecidedAt.Equal(at(2)) || rows[1].UpstreamRequestID != "3" {
		t.Fatalf("%v %+v", err, rows)
	}
	if rows, _ := q.ListOverrides(ctx, "2"); len(rows) != 0 {
		t.Fatalf("%+v", rows)
	}
}

// A project's requests in the given states, over every repository, oldest
// first.
func TestListProjectRequestsInStates(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(2)))
	put(t, q, row("2", "b", 1, "QUEUED", at(1)))
	put(t, q, row("3", "a", 2, "WITHDRAWN", at(0)))
	other := row("4", "c", 1, "FOLDED", at(0))
	other.ProjectID = "o"
	put(t, q, other)
	rows, err := q.ListProjectRequestsInStates(ctx, store.ListProjectRequestsInStatesParams{ProjectID: "p", States: []string{"FOLDED", "QUEUED"}})
	if err != nil || !slices.Equal(ids(rows), []string{"2", "1"}) {
		t.Fatalf("%v %v", err, ids(rows))
	}
}

// The requests to evaluate are in the given states and have a fold,
// least recently updated first.
func TestListRequestsToEvaluate(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	put(t, q, row("2", "a", 2, "FOLDED", at(0)))
	put(t, q, row("3", "a", 3, "FOLDED", at(0)))
	put(t, q, row("4", "a", 4, "WITHDRAWN", at(0)))
	_ = q.UpdateRequest(ctx, store.UpdateRequestParams{ID: "1", State: "FOLDED", MergedSha: ptr("m"), UpdatedAt: at(5)})
	_ = q.UpdateRequest(ctx, store.UpdateRequestParams{ID: "2", State: "FOLDED", MergedSha: ptr("m"), UpdatedAt: at(3)})
	_ = q.UpdateRequest(ctx, store.UpdateRequestParams{ID: "4", State: "WITHDRAWN", MergedSha: ptr("m"), UpdatedAt: at(1)})
	rows, err := q.ListRequestsToEvaluate(ctx, []string{"FOLDED"})
	if err != nil || !slices.Equal(ids(rows), []string{"2", "1"}) {
		t.Fatalf("%v %v", err, ids(rows))
	}
}

// Setting a request's state rewrites state, detail and updated_at only.
func TestSetRequestState(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	_ = q.UpdateRequest(ctx, store.UpdateRequestParams{ID: "1", State: "FOLDED", MergedSha: ptr("m"), UpdatedAt: at(1)})
	if err := q.SetRequestState(ctx, store.SetRequestStateParams{ID: "1", State: "QUEUED", Detail: ptr("gates passed"), UpdatedAt: at(4)}); err != nil {
		t.Fatal(err)
	}
	r, err := q.GetRequest(ctx, "1")
	if err != nil || r.State != "QUEUED" || *r.Detail != "gates passed" || !r.UpdatedAt.Equal(at(4)) || *r.MergedSha != "m" ||
		!r.CreatedAt.Equal(at(0)) {
		t.Fatalf("%v %+v", err, r)
	}
}

// The gates' queries are errors, never empty answers, on a database that
// does not answer.
func TestGateQueriesWithoutADatabase(t *testing.T) {
	q := store.New(testkit.Database(t))
	gone, cancel := context.WithCancel(ctx)
	cancel()
	calls := map[string]func() error{
		"GetVerdict":        func() error { _, err := q.GetVerdict(gone, store.GetVerdictParams{}); return err },
		"UpsertVerdict":     func() error { _, err := q.UpsertVerdict(gone, store.UpsertVerdictParams{}); return err },
		"SupersedeVerdicts": func() error { _, err := q.SupersedeVerdicts(gone, store.SupersedeVerdictsParams{}); return err },
		"ListFoldWorktrees": func() error { _, err := q.ListFoldWorktrees(gone); return err },
		"ListStepsOfMove":   func() error { _, err := q.ListStepsOfMove(gone, store.ListStepsOfMoveParams{}); return err },
		"SetStepFailure":    func() error { return q.SetStepFailure(gone, store.SetStepFailureParams{}) },
		"SetStepLogTail":    func() error { return q.SetStepLogTail(gone, store.SetStepLogTailParams{}) },
		"GetGate":           func() error { _, err := q.GetGate(gone, store.GetGateParams{}); return err },
		"ListGates":         func() error { _, err := q.ListGates(gone, store.ListGatesParams{}); return err },
		"UpsertGate":        func() error { return q.UpsertGate(gone, store.UpsertGateParams{}) },
		"InsertRequirement": func() error { return q.InsertRequirement(gone, store.InsertRequirementParams{}) },
		"ListRequirements":  func() error { _, err := q.ListRequirements(gone, store.ListRequirementsParams{}); return err },
		"MarkRequirementsRead": func() error {
			return q.MarkRequirementsRead(gone, store.MarkRequirementsReadParams{})
		},
		"DeleteRequirements": func() error { return q.DeleteRequirements(gone, store.DeleteRequirementsParams{}) },
		"GetRequirementsReading": func() error {
			_, err := q.GetRequirementsReading(gone, store.GetRequirementsReadingParams{})
			return err
		},
		"ForgetNotices":  func() error { return q.ForgetNotices(gone, store.ForgetNoticesParams{}) },
		"InsertApproval": func() error { return q.InsertApproval(gone, store.InsertApprovalParams{}) },
		"ListApprovals":  func() error { _, err := q.ListApprovals(gone, "1"); return err },
		"ListApprovalsStanding": func() error {
			_, err := q.ListApprovalsStanding(gone, store.ListApprovalsStandingParams{})
			return err
		},
		"InsertNotice":          func() error { _, err := q.InsertNotice(gone, store.InsertNoticeParams{}); return err },
		"ListNoticesLeftBehind": func() error { _, err := q.ListNoticesLeftBehind(gone, store.ListNoticesLeftBehindParams{}); return err },
		"UpsertOverride":        func() error { return q.UpsertOverride(gone, store.UpsertOverrideParams{}) },
		"ListOverrides":         func() error { _, err := q.ListOverrides(gone, "1"); return err },
		"ListProjectRequestsInStates": func() error {
			_, err := q.ListProjectRequestsInStates(gone, store.ListProjectRequestsInStatesParams{})
			return err
		},
		"ListRequestsToEvaluate": func() error { _, err := q.ListRequestsToEvaluate(gone, nil); return err },
		"SetRequestState":        func() error { return q.SetRequestState(gone, store.SetRequestStateParams{}) },
		"ListNoticesAt":          func() error { _, err := q.ListNoticesAt(gone, store.ListNoticesAtParams{}); return err },
	}
	for name, call := range calls {
		if err := call(); err == nil || errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A list of the gates the database stops while it runs is an error,
// never a short answer.
func TestAGateListTheDatabaseStopsIsAnError(t *testing.T) {
	pool := testkit.Database(t)
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	q := store.New(conn)
	lists := map[string]func() error{
		"SupersedeVerdicts": func() error {
			_, err := q.SupersedeVerdicts(ctx, store.SupersedeVerdictsParams{RequestID: "1", Sha: "s", Detail: "x", At: at(0)})
			return err
		},
		"ListFoldWorktrees": func() error { _, err := q.ListFoldWorktrees(ctx); return err },
		"ListStepsOfMove": func() error {
			_, err := q.ListStepsOfMove(ctx, store.ListStepsOfMoveParams{WorktreeID: 1, Generation: 1})
			return err
		},
		"ListGates": func() error { _, err := q.ListGates(ctx, store.ListGatesParams{RequestID: "1", Sha: "s"}); return err },
		"ListRequirements": func() error {
			_, err := q.ListRequirements(ctx, store.ListRequirementsParams{RequestID: "1", Sha: "s"})
			return err
		},
		"ListApprovals": func() error { _, err := q.ListApprovals(ctx, "1"); return err },
		"ListApprovalsStanding": func() error {
			_, err := q.ListApprovalsStanding(ctx, store.ListApprovalsStandingParams{RequestID: "1", MergedSha: "s"})
			return err
		},
		"ListNoticesLeftBehind": func() error {
			_, err := q.ListNoticesLeftBehind(ctx, store.ListNoticesLeftBehindParams{RequestID: "1", Sha: "s"})
			return err
		},
		"ListOverrides": func() error { _, err := q.ListOverrides(ctx, "1"); return err },
		"ListProjectRequestsInStates": func() error {
			_, err := q.ListProjectRequestsInStates(ctx, store.ListProjectRequestsInStatesParams{ProjectID: "p", States: open})
			return err
		},
		"ListRequestsToEvaluate": func() error { _, err := q.ListRequestsToEvaluate(ctx, open); return err },
		"ListNoticesAt": func() error {
			_, err := q.ListNoticesAt(ctx, store.ListNoticesAtParams{RequestID: "1", Sha: "s"})
			return err
		},
	}
	// Each list runs once first, so the lock stops it while it runs.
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
	if _, err := locker.Exec(ctx, "lock table release_request, release_worktree, release_step_run, release_build_verdict, "+
		"release_gate, release_approval_requirement, release_approval, release_approval_notice, release_upstream_override "+
		"in access exclusive mode"); err != nil {
		t.Fatal(err)
	}
	for name, list := range lists {
		if err := list(); code(err) != "55P03" {
			t.Errorf("%s: %v", name, err)
		}
	}
}

package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// at is a fixed instant plus n seconds, so orders do not depend on the
// clock.
func at(n int) time.Time {
	return time.Date(2026, 12, 7, 10, 0, n, 0, time.UTC)
}

func ptr[T any](v T) *T { return &v }

// row is a request with every column set, project p and slug qits.
func row(id, repo string, n int64, state string, created time.Time) store.InsertRequestParams {
	qid := "x-rr-" + id
	return store.InsertRequestParams{
		ID: id, RepoID: repo, ProjectID: "p", ProjectSlug: ptr("qits"), RepoName: ptr("qits-x"), ShortSlug: "x",
		Number: n, QualifiedID: qid, FoldBranch: "rel/" + qid + "/fold", MainBranch: "main", State: state,
		CreatedAt: created,
	}
}

func put(t *testing.T, q *store.Queries, p store.InsertRequestParams) {
	t.Helper()
	if err := q.InsertRequest(ctx, p); err != nil {
		t.Fatal(err)
	}
}

func source(t *testing.T, q *store.Queries, id, branch string, added time.Time, feature bool) {
	t.Helper()
	if err := q.InsertSource(ctx, store.InsertSourceParams{
		RequestID: id, Branch: branch, Priority: "MEDIUM", AddedBy: ptr("tester"), AddedAt: added, Feature: feature,
	}); err != nil {
		t.Fatal(err)
	}
}

// code is the SQLSTATE of a refusal; "" when err is not one.
func code(err error) string {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code
	}
	return ""
}

const (
	uniqueViolation     = "23505"
	foreignKeyViolation = "23503"
	checkViolation      = "23514"
)

func ids(rows []store.ReleaseRequest) []string {
	out := []string{}
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

// A request reads back as it was written; its updated_at starts as its
// created_at, and an update rewrites only the fields it names.
func TestARequestRoundTrips(t *testing.T) {
	q := store.New(testkit.Database(t))
	p := row("1", "a", 1, "PENDING", at(0))
	owed := at(5)
	p.FoldOwedAt = &owed
	put(t, q, p)
	r, err := q.GetRequest(ctx, "1")
	if err != nil {
		t.Fatal(err)
	}
	if r.QualifiedID != "x-rr-1" || *r.ProjectSlug != "qits" || *r.RepoName != "qits-x" || r.State != "PENDING" ||
		!r.CreatedAt.Equal(at(0)) || !r.UpdatedAt.Equal(at(0)) || !r.FoldOwedAt.Equal(owed) || r.QueuedBehind != nil {
		t.Fatalf("%+v", r)
	}
	conflict := []byte(`{"target": "refs/heads/rel/x-rr-1/fold", "conflicts": []}`)
	if err := q.UpdateRequest(ctx, store.UpdateRequestParams{
		ID: "1", State: "CONFLICTED", Detail: ptr("broken"), Conflict: conflict, MergedSha: ptr("abc"), UpdatedAt: at(9),
	}); err != nil {
		t.Fatal(err)
	}
	r, _ = q.GetRequest(ctx, "1")
	var c map[string]any
	if r.State != "CONFLICTED" || *r.Detail != "broken" || *r.MergedSha != "abc" || !r.UpdatedAt.Equal(at(9)) ||
		!r.CreatedAt.Equal(at(0)) || json.Unmarshal(r.Conflict, &c) != nil || c["target"] != "refs/heads/rel/x-rr-1/fold" {
		t.Fatalf("%+v", r)
	}
	if _, err := q.GetRequest(ctx, "2"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("an unknown request: %v", err)
	}
	if _, err := q.GetRequestByQualifiedID(ctx, store.GetRequestByQualifiedIDParams{RepoID: "b", QualifiedID: "x-rr-1"}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a qualified id of another repository: %v", err)
	}
}

// A request queued behind one that does not exist is refused.
func TestQueuedBehindMustExist(t *testing.T) {
	q := store.New(testkit.Database(t))
	p := row("1", "a", 1, "QUEUED", at(0))
	p.QueuedBehind = ptr("nope")
	if err := q.InsertRequest(ctx, p); code(err) != foreignKeyViolation {
		t.Fatalf("got %v", err)
	}
	put(t, q, row("1", "a", 1, "PENDING", at(0)))
	p.ID, p.Number, p.QualifiedID, p.QueuedBehind = "2", 2, "x-rr-2", ptr("1")
	put(t, q, p)
	if r, _ := q.GetRequest(ctx, "2"); *r.QueuedBehind != "1" {
		t.Fatalf("%+v", r)
	}
	if err := q.InsertRequest(ctx, row("1", "b", 1, "PENDING", at(0))); code(err) != uniqueViolation {
		t.Fatalf("an id twice: %v", err)
	}
}

// A project's request is found by the project's id or slug and by the
// request's id or qualified id, in any case; the newest wins a shared
// qualified id, and another project finds nothing.
func TestProjectRequest(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "PENDING", at(0)))
	newer := row("2", "b", 1, "PENDING", at(1))
	newer.QualifiedID = "x-rr-1"
	put(t, q, newer)
	for _, c := range []struct{ project, ref, want string }{
		{"p", "1", "1"}, {"qits", "1", "1"}, {"p", "X-RR-1", "2"}, {"qits", "x-rr-1", "2"}, {"p", "2", "2"},
	} {
		r, err := q.GetProjectRequest(ctx, store.GetProjectRequestParams{Project: c.project, Ref: c.ref})
		if err != nil || r.ID != c.want {
			t.Fatalf("%+v: %v %s", c, err, r.ID)
		}
	}
	if _, err := q.GetProjectRequest(ctx, store.GetProjectRequestParams{Project: "other", Ref: "1"}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("another project: %v", err)
	}
}

// The lists keep their orders and filters.
func TestListOrders(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "WITHDRAWN", at(0)))
	put(t, q, row("2", "a", 2, "FOLDED", at(1)))
	put(t, q, row("3", "a", 3, "PENDING", at(1))) // created with 2: the number decides
	put(t, q, row("4", "b", 1, "PENDING", at(2)))
	other := row("5", "c", 1, "PENDING", at(3))
	other.ProjectID, other.ProjectSlug = "o", nil
	put(t, q, other)
	_ = q.UpdateRequest(ctx, store.UpdateRequestParams{ID: "1", State: "WITHDRAWN", UpdatedAt: at(20)})

	rows, err := q.ListRepositoryRequests(ctx, "a")
	if err != nil || !slices.Equal(ids(rows), []string{"3", "2", "1"}) {
		t.Fatalf("newest first: %v %v", err, ids(rows))
	}
	every := []string{"PENDING", "FOLDED", "FINALIZED", "WITHDRAWN"}
	rows, err = q.ListProjectRequests(ctx, store.ListProjectRequestsParams{Projects: []string{"p"}, States: every})
	if err != nil || !slices.Equal(ids(rows), []string{"1", "4", "2", "3"}) {
		t.Fatalf("most recently changed first, then by id: %v %v", err, ids(rows))
	}
	if rows, _ = q.ListProjectRequests(ctx, store.ListProjectRequestsParams{Projects: []string{"qits"}, States: every}); len(rows) != 4 {
		t.Fatalf("by slug: %v", ids(rows))
	}
	rows, err = q.ListRequestsInStates(ctx, store.ListRequestsInStatesParams{RepoID: "a", States: []string{"PENDING", "FOLDED"}})
	if err != nil || !slices.Equal(ids(rows), []string{"2", "3"}) {
		t.Fatalf("oldest first, in the states: %v %v", err, ids(rows))
	}
	if rows, _ = q.ListRequestsInStates(ctx, store.ListRequestsInStatesParams{RepoID: "a", States: []string{}}); len(rows) != 0 {
		t.Fatalf("no states: %v", ids(rows))
	}
	if rows, _ = q.ListRepositoryRequests(ctx, "unknown"); len(rows) != 0 {
		t.Fatal(ids(rows))
	}
}

// The queue: who waits behind whom, and the names of the requests.
func TestTheQueue(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	for i, state := range []string{"QUEUED", "WITHDRAWN", "QUEUED"} {
		p := row(string(rune('2'+i)), "a", int64(i+2), state, at(i+1))
		p.QueuedBehind = ptr("1")
		put(t, q, p)
	}
	rows, err := q.ListRequestsQueuedBehind(ctx, store.ListRequestsQueuedBehindParams{QueuedBehind: ptr("1"), States: []string{"QUEUED"}})
	if err != nil || !slices.Equal(ids(rows), []string{"2", "4"}) {
		t.Fatalf("%v %v", err, ids(rows))
	}
	if rows, _ = q.ListRequestsQueuedBehind(ctx, store.ListRequestsQueuedBehindParams{QueuedBehind: ptr("2"), States: []string{"QUEUED"}}); len(rows) != 0 {
		t.Fatal(ids(rows))
	}
	next, err := q.QueuedNextOf(ctx, []string{"1", "2"})
	if err != nil || len(next) != 2 {
		t.Fatalf("only the queued ones: %v %+v", err, next)
	}
	for _, n := range next {
		if *n.QueuedBehind != "1" || n.ID == "3" || n.QualifiedID != "x-rr-"+n.ID {
			t.Fatalf("%+v", n)
		}
	}
	names, err := q.QualifiedIDsOf(ctx, []string{"1", "3", "nope"})
	slices.SortFunc(names, func(a, b store.QualifiedIDsOfRow) int { return strings.Compare(a.ID, b.ID) })
	if err != nil || len(names) != 2 || names[0].QualifiedID != "x-rr-1" || names[1].QualifiedID != "x-rr-3" {
		t.Fatalf("%v %+v", err, names)
	}
}

// Sources: their orders, their fields, and the request they need.
func TestSources(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	put(t, q, row("2", "a", 2, "QUEUED", at(1)))
	put(t, q, row("3", "b", 1, "FOLDED", at(2)))
	source(t, q, "1", "main", at(0), false)
	source(t, q, "1", "ticket/x-2", at(1), true)
	source(t, q, "1", "ticket/x-1", at(1), true) // added with x-2: the name decides
	source(t, q, "1", "docs", at(2), false)
	source(t, q, "2", "main", at(1), false)
	source(t, q, "2", "ticket/x-1", at(3), true)
	source(t, q, "3", "ticket/x-1", at(3), true)
	if err := q.InsertSource(ctx, store.InsertSourceParams{RequestID: "nope", Branch: "main", Priority: "LOW", AddedAt: at(0)}); code(err) != foreignKeyViolation {
		t.Fatalf("a source of no request: %v", err)
	}
	branches := func(rows []store.ReleaseRequestSource) []string {
		out := []string{}
		for _, s := range rows {
			out = append(out, s.RequestID+":"+s.Branch)
		}
		return out
	}
	rows, err := q.ListSources(ctx, "1")
	if err != nil || !slices.Equal(branches(rows), []string{"1:main", "1:ticket/x-1", "1:ticket/x-2", "1:docs"}) {
		t.Fatalf("%v %v", err, branches(rows))
	}
	rows, err = q.ListSourcesOf(ctx, []string{"2", "1"})
	if err != nil || !slices.Equal(branches(rows), []string{"1:main", "1:ticket/x-1", "1:ticket/x-2", "1:docs", "2:main", "2:ticket/x-1"}) {
		t.Fatalf("%v %v", err, branches(rows))
	}
	if n, err := q.CountFeatures(ctx, "1"); err != nil || n != 2 {
		t.Fatalf("features: %v %d", err, n)
	}
	if n, _ := q.CountFeatures(ctx, "nope"); n != 0 {
		t.Fatalf("features of no request: %d", n)
	}

	if err := q.SetSourcePriority(ctx, store.SetSourcePriorityParams{RequestID: "1", Branch: "docs", Priority: "HIGH"}); err != nil {
		t.Fatal(err)
	}
	if err := q.SetSourceHead(ctx, store.SetSourceHeadParams{RequestID: "1", Branch: "docs", HeadSha: ptr("abc")}); err != nil {
		t.Fatal(err)
	}
	s, err := q.GetSource(ctx, store.GetSourceParams{RequestID: "1", Branch: "docs"})
	if err != nil || s.Priority != "HIGH" || *s.HeadSha != "abc" || *s.AddedBy != "tester" || !s.AddedAt.Equal(at(2)) || s.Feature || s.ExplicitJoin {
		t.Fatalf("%v %+v", err, s)
	}
	if other, _ := q.GetSource(ctx, store.GetSourceParams{RequestID: "1", Branch: "main"}); other.Priority != "MEDIUM" || other.HeadSha != nil {
		t.Fatalf("another source changed: %+v", other)
	}
	if err := q.DeleteSource(ctx, store.DeleteSourceParams{RequestID: "1", Branch: "docs"}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.GetSource(ctx, store.GetSourceParams{RequestID: "1", Branch: "docs"}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a deleted source: %v", err)
	}

	open, err := q.OpenRequestsOfBranch(ctx, store.OpenRequestsOfBranchParams{RepoID: "a", Branch: "ticket/x-1", States: []string{"FOLDED", "QUEUED"}})
	if err != nil || !slices.Equal(ids(open), []string{"1", "2"}) {
		t.Fatalf("oldest first, this repository only: %v %v", err, ids(open))
	}
	if open, _ = q.OpenRequestsOfBranch(ctx, store.OpenRequestsOfBranchParams{RepoID: "a", Branch: "ticket/x-1", States: []string{"QUEUED"}}); !slices.Equal(ids(open), []string{"2"}) {
		t.Fatalf("in the states only: %v", ids(open))
	}
	if open, _ = q.OpenRequestsOfBranch(ctx, store.OpenRequestsOfBranchParams{RepoID: "a", Branch: "docs", States: []string{"FOLDED"}}); len(open) != 0 {
		t.Fatalf("a deleted source: %v", ids(open))
	}
}

// A participant is named once, however often it takes part, and is automatic
// only while every time was: asking wins, before or after. Its agent id is
// taken once known, and kept.
func TestParticipants(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	put(t, q, row("2", "a", 2, "FOLDED", at(1)))
	for _, p := range []store.AddParticipantParams{
		{"1", "zoe", true, nil}, {"1", "al", false, ptr("a1")}, {"1", "zoe", false, ptr("a2")}, {"1", "al", true, nil}, {"2", "al", true, nil}, {"2", "al", true, nil}} {
		if err := q.AddParticipant(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.AddParticipant(ctx, store.AddParticipantParams{RequestID: "nope", Principal: "al"}); code(err) != foreignKeyViolation {
		t.Fatalf("a participant of no request: %v", err)
	}
	rows, err := q.ListParticipantsOf(ctx, []string{"1", "2"})
	if err != nil || !reflect.DeepEqual(rows, []store.ReleaseRequestParticipant{{"1", "al", false, ptr("a1")}, {"1", "zoe", false, ptr("a2")}, {"2", "al", true, nil}}) {
		t.Fatalf("%v %+v", err, rows)
	}
}

// A move names both requests by their qualified ids, and is listed for
// either of them, oldest first.
func TestMoves(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	put(t, q, row("2", "a", 2, "QUEUED", at(1)))
	put(t, q, row("3", "a", 3, "QUEUED", at(2)))
	moves := []store.InsertMoveParams{
		{Branch: "b2", FromRequest: "1", ToRequest: "2", MovedBy: ptr("al"), Reason: "later", MovedAt: at(5)},
		{Branch: "b1", FromRequest: "1", ToRequest: "2", Minted: true, Reason: "first", MovedAt: at(4)},
		{Branch: "b3", FromRequest: "2", ToRequest: "3", Reason: "next", MovedAt: at(5)},
	}
	for _, m := range moves {
		if err := q.InsertMove(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.InsertMove(ctx, store.InsertMoveParams{Branch: "b", FromRequest: "1", ToRequest: "nope", Reason: "x", MovedAt: at(0)}); code(err) != foreignKeyViolation {
		t.Fatalf("a move to no request: %v", err)
	}
	rows, err := q.ListMovesOf(ctx, []string{"1"})
	if err != nil || len(rows) != 2 || rows[0].Branch != "b1" || rows[1].Branch != "b2" ||
		rows[0].FromQualifiedID != "x-rr-1" || rows[0].ToQualifiedID != "x-rr-2" || rows[0].MovedBy != nil ||
		*rows[1].MovedBy != "al" || rows[1].Reason != "later" || !rows[1].MovedAt.Equal(at(5)) {
		t.Fatalf("%v %+v", err, rows)
	}
	rows, _ = q.ListMovesOf(ctx, []string{"2"})
	var got []string
	for _, m := range rows {
		got = append(got, m.Branch)
	}
	if !slices.Equal(got, []string{"b1", "b2", "b3"}) {
		t.Fatalf("into and out of 2, by time then by id: %v", got)
	}
}

// Folds are recorded in order; the landed fold of a sha is the newest
// that folded or kept that sha.
func TestFolds(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "PENDING", at(0)))
	if _, err := q.LandedFold(ctx, store.LandedFoldParams{RequestID: "1", Sha: ptr("UNCHANGED-sha")}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("no fold yet: %v", err)
	}
	var last int64
	for i, outcome := range []string{"FOLDED", "UNCHANGED", "CONFLICTED", "UNREACHABLE", "SOURCE_MISSING"} {
		p := store.InsertFoldParams{
			RequestID: "1", StartedAt: at(i), FinishedAt: at(i + 1), Outcome: outcome, Parents: []string{},
			Heads: []byte(`[{"branch": "main", "sha": null}]`),
		}
		if outcome == "FOLDED" || outcome == "UNCHANGED" {
			p.Sha, p.Parents = ptr(outcome+"-sha"), []string{"p1", "p2"}
		}
		id, err := q.InsertFold(ctx, p)
		if err != nil || id <= last {
			t.Fatalf("%v: id %d after %d", err, id, last)
		}
		last = id
	}
	if _, err := q.LandedFold(ctx, store.LandedFoldParams{RequestID: "1", Sha: ptr("other-sha")}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("no fold landed on other-sha: %v", err)
	}
	if f, err := q.LandedFold(ctx, store.LandedFoldParams{RequestID: "1", Sha: ptr("FOLDED-sha")}); err != nil || f.Outcome != "FOLDED" {
		t.Fatalf("the FOLDED fold: %v %+v", err, f)
	}
	f, err := q.LandedFold(ctx, store.LandedFoldParams{RequestID: "1", Sha: ptr("UNCHANGED-sha")})
	var heads []map[string]any
	if err != nil || f.Outcome != "UNCHANGED" || *f.Sha != "UNCHANGED-sha" || !slices.Equal(f.Parents, []string{"p1", "p2"}) ||
		json.Unmarshal(f.Heads, &heads) != nil || heads[0]["branch"] != "main" || !f.StartedAt.Equal(at(1)) {
		t.Fatalf("%v %+v", err, f)
	}
	if _, err := q.InsertFold(ctx, store.InsertFoldParams{RequestID: "nope", Outcome: "FOLDED", Parents: []string{}, Heads: []byte("[]")}); code(err) != foreignKeyViolation {
		t.Fatalf("a fold of no request: %v", err)
	}
}

// A repository's counter: made once, with the platform's freeze until a
// placement sets one; a repository with none has nothing to lock or count.
func TestCounters(t *testing.T) {
	pool := testkit.Database(t)
	q := store.New(pool)
	for range 2 {
		if err := q.EnsureCounter(ctx, "a"); err != nil {
			t.Fatal(err)
		}
	}
	_ = q.EnsureCounter(ctx, "b")
	if err := q.SetFreeze(ctx, store.SetFreezeParams{RepoID: "b", FreezeThreshold: 0, FreezeSource: "REPOSITORY"}); err != nil {
		t.Fatal(err)
	}
	rows, err := q.CountersOf(ctx, []string{"a", "b", "c"})
	slices.SortFunc(rows, func(x, y store.RepositoryCounter) int { return strings.Compare(x.RepoID, y.RepoID) })
	if err != nil || !slices.Equal(rows, []store.RepositoryCounter{
		{RepoID: "a", FreezeThreshold: 3, FreezeSource: "PLATFORM"},
		{RepoID: "b", FreezeThreshold: 0, FreezeSource: "REPOSITORY"},
	}) {
		t.Fatalf("%v %+v", err, rows)
	}
	if _, err := q.LockRepository(ctx, "c"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a lock without a counter: %v", err)
	}
	if _, err := q.NextNumber(ctx, "c"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a number without a counter: %v", err)
	}
	if n, _ := q.NextNumber(ctx, "a"); n != 1 {
		t.Fatalf("first number %d", n)
	}
	if n, _ := q.LockRepository(ctx, "a"); n != 1 {
		t.Fatalf("the lock reads the last number: %d", n)
	}
}

// The repository lock holds a second writer until the first one ends, and
// holds no other repository.
func TestTheLockHoldsOneRepository(t *testing.T) {
	pool := testkit.Database(t)
	_ = store.New(pool).EnsureCounter(ctx, "a")
	_ = store.New(pool).EnsureCounter(ctx, "b")
	first, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Rollback(ctx) }()
	if _, err := store.New(pool).WithTx(first).LockRepository(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	second, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = second.Rollback(ctx) }()
	q := store.New(second)
	if _, err := q.LockRepository(ctx, "b"); err != nil {
		t.Fatalf("another repository: %v", err)
	}
	if _, err := second.Exec(ctx, "set local lock_timeout = '200ms'"); err != nil {
		t.Fatal(err)
	}
	if _, err := q.LockRepository(ctx, "a"); code(err) != "55P03" {
		t.Fatalf("the second writer was not held: %v", err)
	}
}

// RequestOfFoldBranch finds a request by its fold branch, in its
// repository only.
func TestRequestOfFoldBranch(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	r, err := q.RequestOfFoldBranch(ctx, store.RequestOfFoldBranchParams{RepoID: "a", FoldBranch: "rel/x-rr-1/fold"})
	if err != nil || r.ID != "1" {
		t.Fatalf("%v %+v", err, r)
	}
	if _, err := q.RequestOfFoldBranch(ctx, store.RequestOfFoldBranchParams{RepoID: "b", FoldBranch: "rel/x-rr-1/fold"}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("another repository: %v", err)
	}
}

// The owed folds are listed oldest cause first, in the given states only.
func TestOwedFoldOrder(t *testing.T) {
	q := store.New(testkit.Database(t))
	put(t, q, row("1", "a", 1, "FOLDED", at(0)))
	put(t, q, row("2", "a", 2, "PENDING", at(1)))
	put(t, q, row("3", "a", 3, "QUEUED", at(2)))
	for _, id := range []string{"2", "3", "1"} {
		if err := q.OweFold(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	got, err := q.ListOwedFolds(ctx, []string{"FOLDED", "PENDING"})
	if err != nil || !slices.Equal(got, []string{"2", "1"}) {
		t.Fatalf("%v %v", err, got)
	}
	first, _ := q.Clock(ctx)
	second, _ := q.Clock(ctx)
	if !second.After(first) {
		t.Fatalf("the clock stood still: %v %v", first, second)
	}
}

// A database that does not answer is an error for every query, never an
// empty answer.
func TestADatabaseThatDoesNotAnswer(t *testing.T) {
	q := store.New(testkit.Database(t))
	gone, cancel := context.WithCancel(ctx)
	cancel()
	calls := map[string]func() error{
		"EnsureCounter":  func() error { return q.EnsureCounter(gone, "a") },
		"LockRepository": func() error { _, err := q.LockRepository(gone, "a"); return err },
		"NextNumber":     func() error { _, err := q.NextNumber(gone, "a"); return err },
		"Clock":          func() error { _, err := q.Clock(gone); return err },
		"InsertRequest":  func() error { return q.InsertRequest(gone, row("1", "a", 1, "PENDING", at(0))) },
		"GetRequest":     func() error { _, err := q.GetRequest(gone, "1"); return err },
		"GetRequestByQualifiedID": func() error {
			_, err := q.GetRequestByQualifiedID(gone, store.GetRequestByQualifiedIDParams{})
			return err
		},
		"GetProjectRequest":      func() error { _, err := q.GetProjectRequest(gone, store.GetProjectRequestParams{}); return err },
		"ListRepositoryRequests": func() error { _, err := q.ListRepositoryRequests(gone, "a"); return err },
		"ListProjectRequests": func() error {
			_, err := q.ListProjectRequests(gone, store.ListProjectRequestsParams{Projects: []string{"p"}})
			return err
		},
		"ListAgentRequests":    func() error { _, err := q.ListAgentRequests(gone, store.ListAgentRequestsParams{}); return err },
		"ListRequestsInStates": func() error { _, err := q.ListRequestsInStates(gone, store.ListRequestsInStatesParams{}); return err },
		"ListRequestsQueuedBehind": func() error {
			_, err := q.ListRequestsQueuedBehind(gone, store.ListRequestsQueuedBehindParams{})
			return err
		},
		"UpdateRequest":        func() error { return q.UpdateRequest(gone, store.UpdateRequestParams{}) },
		"OweFold":              func() error { return q.OweFold(gone, "1") },
		"OweFoldsOfBranch":     func() error { _, err := q.OweFoldsOfBranch(gone, store.OweFoldsOfBranchParams{}); return err },
		"ListOwedFolds":        func() error { _, err := q.ListOwedFolds(gone, nil); return err },
		"ClearOwedFold":        func() error { return q.ClearOwedFold(gone, store.ClearOwedFoldParams{}) },
		"RequestOfFoldBranch":  func() error { _, err := q.RequestOfFoldBranch(gone, store.RequestOfFoldBranchParams{}); return err },
		"InsertSource":         func() error { return q.InsertSource(gone, store.InsertSourceParams{}) },
		"GetSource":            func() error { _, err := q.GetSource(gone, store.GetSourceParams{}); return err },
		"DeleteSource":         func() error { return q.DeleteSource(gone, store.DeleteSourceParams{}) },
		"ListSources":          func() error { _, err := q.ListSources(gone, "1"); return err },
		"ListSourcesOf":        func() error { _, err := q.ListSourcesOf(gone, nil); return err },
		"SetSourcePriority":    func() error { return q.SetSourcePriority(gone, store.SetSourcePriorityParams{}) },
		"SetSourceHead":        func() error { return q.SetSourceHead(gone, store.SetSourceHeadParams{}) },
		"OpenRequestsOfBranch": func() error { _, err := q.OpenRequestsOfBranch(gone, store.OpenRequestsOfBranchParams{}); return err },
		"CountFeatures":        func() error { _, err := q.CountFeatures(gone, "1"); return err },
		"AddParticipant":       func() error { return q.AddParticipant(gone, store.AddParticipantParams{}) },
		"LearnAgentID":         func() error { return q.LearnAgentID(gone, store.LearnAgentIDParams{}) },
		"ListParticipantsOf":   func() error { _, err := q.ListParticipantsOf(gone, nil); return err },
		"InsertMove":           func() error { return q.InsertMove(gone, store.InsertMoveParams{}) },
		"ListMovesOf":          func() error { _, err := q.ListMovesOf(gone, nil); return err },
		"QualifiedIDsOf":       func() error { _, err := q.QualifiedIDsOf(gone, nil); return err },
		"InsertFold":           func() error { _, err := q.InsertFold(gone, store.InsertFoldParams{}); return err },
		"LandedFold":           func() error { _, err := q.LandedFold(gone, store.LandedFoldParams{RequestID: "1"}); return err },
		"SetFreeze":            func() error { return q.SetFreeze(gone, store.SetFreezeParams{}) },
		"CountersOf":           func() error { _, err := q.CountersOf(gone, nil); return err },
		"QueuedNextOf":         func() error { _, err := q.QueuedNextOf(gone, nil); return err },
	}
	for name, call := range calls {
		if err := call(); err == nil || errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A list the database stops while it runs (here: a lock wait that times
// out) is an error, never a short answer.
func TestAListTheDatabaseStopsIsAnError(t *testing.T) {
	pool := testkit.Database(t)
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	q := store.New(conn)
	lists := map[string]func() error{
		"ListRepositoryRequests": func() error { _, err := q.ListRepositoryRequests(ctx, "a"); return err },
		"ListProjectRequests": func() error {
			_, err := q.ListProjectRequests(ctx, store.ListProjectRequestsParams{Projects: []string{"p"}})
			return err
		},
		"ListAgentRequests": func() error {
			_, err := q.ListAgentRequests(ctx, store.ListAgentRequestsParams{Projects: []string{"p"}, Agent: "a"})
			return err
		},
		"ListRequestsInStates": func() error {
			_, err := q.ListRequestsInStates(ctx, store.ListRequestsInStatesParams{RepoID: "a", States: []string{"PENDING"}})
			return err
		},
		"ListRequestsQueuedBehind": func() error {
			_, err := q.ListRequestsQueuedBehind(ctx, store.ListRequestsQueuedBehindParams{QueuedBehind: ptr("1"), States: []string{"QUEUED"}})
			return err
		},
		"OweFoldsOfBranch": func() error {
			_, err := q.OweFoldsOfBranch(ctx, store.OweFoldsOfBranchParams{RepoID: "a", Branch: "main", States: []string{"PENDING"}})
			return err
		},
		"ListOwedFolds":      func() error { _, err := q.ListOwedFolds(ctx, []string{"PENDING"}); return err },
		"ListSources":        func() error { _, err := q.ListSources(ctx, "1"); return err },
		"ListSourcesOf":      func() error { _, err := q.ListSourcesOf(ctx, []string{"1"}); return err },
		"ListParticipantsOf": func() error { _, err := q.ListParticipantsOf(ctx, []string{"1"}); return err },
		"ListMovesOf":        func() error { _, err := q.ListMovesOf(ctx, []string{"1"}); return err },
		"QualifiedIDsOf":     func() error { _, err := q.QualifiedIDsOf(ctx, []string{"1"}); return err },
		"QueuedNextOf":       func() error { _, err := q.QueuedNextOf(ctx, []string{"1"}); return err },
		"CountersOf":         func() error { _, err := q.CountersOf(ctx, []string{"a"}); return err },
		"OpenRequestsOfBranch": func() error {
			_, err := q.OpenRequestsOfBranch(ctx, store.OpenRequestsOfBranchParams{RepoID: "a", Branch: "main", States: []string{"PENDING"}})
			return err
		},
	}
	// Each list runs once first, so its statement is prepared and the
	// lock stops it while it runs, not while it is prepared.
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
	if _, err := locker.Exec(ctx, "lock table release_request, release_request_source, release_request_participant, "+
		"release_request_source_move, repository_counter in access exclusive mode"); err != nil {
		t.Fatal(err)
	}
	for name, list := range lists {
		if err := list(); code(err) != "55P03" {
			t.Errorf("%s: %v", name, err)
		}
	}
}

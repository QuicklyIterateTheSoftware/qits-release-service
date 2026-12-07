package store_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

var ctx = context.Background()

// number takes the repository's next number in one locked transaction.
func number(t *testing.T, pool *db.Pool, repo string) int64 {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Error(err)
		return 0
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := store.New(tx)
	if err := q.EnsureCounter(ctx, repo); err != nil {
		t.Error(err)
		return 0
	}
	if _, err := q.LockRepository(ctx, repo); err != nil {
		t.Error(err)
		return 0
	}
	n, err := q.NextNumber(ctx, repo)
	if err != nil {
		t.Error(err)
		return 0
	}
	if err := tx.Commit(ctx); err != nil {
		t.Error(err)
	}
	return n
}

// Numbers count from 1 per repository, and parallel writers never share one.
func TestNumbersPerRepository(t *testing.T) {
	pool := testkit.Database(t)
	var mu sync.Mutex
	var got []int64
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n := number(t, pool, "a")
			mu.Lock()
			got = append(got, n)
			mu.Unlock()
		}()
	}
	wg.Wait()
	slices.Sort(got)
	for i, n := range got {
		if n != int64(i+1) {
			t.Fatalf("%v", got)
		}
	}
	if n := number(t, pool, "b"); n != 1 {
		t.Fatalf("another repository starts at %d", n)
	}
}

func insert(t *testing.T, q *store.Queries, id, repo string, n int64, state string) {
	t.Helper()
	qid := "x-rr-" + string(rune('0'+n))
	if err := q.InsertRequest(ctx, store.InsertRequestParams{
		ID: id, RepoID: repo, ProjectID: "p", ShortSlug: "x", Number: n, QualifiedID: qid,
		FoldBranch: "rel/" + qid + "/fold", MainBranch: "main", State: state, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := q.InsertSource(ctx, store.InsertSourceParams{RequestID: id, Branch: "main", Priority: "MEDIUM", AddedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

// A push owes a fold to the requests that carry the branch in the given
// states; a fold clears it only when nothing came in after the fold began.
func TestOwedFolds(t *testing.T) {
	q := store.New(testkit.Database(t))
	insert(t, q, "1", "a", 1, "FOLDED")
	insert(t, q, "2", "a", 2, "QUEUED")
	insert(t, q, "3", "a", 3, "WITHDRAWN")
	_ = q.InsertSource(ctx, store.InsertSourceParams{RequestID: "1", Branch: "ticket/x-1", Priority: "MEDIUM", AddedAt: time.Now()})
	owed, err := q.OweFoldsOfBranch(ctx, store.OweFoldsOfBranchParams{RepoID: "a", Branch: "main", States: []string{"PENDING", "FOLDED"}})
	if err != nil || !slices.Equal(owed, []string{"1"}) {
		t.Fatalf("%v %v", err, owed)
	}
	if owed, _ := q.OweFoldsOfBranch(ctx, store.OweFoldsOfBranchParams{RepoID: "a", Branch: "ticket/x-2", States: []string{"FOLDED"}}); len(owed) != 0 {
		t.Fatalf("%v", owed)
	}
	started, _ := q.Clock(ctx)
	if err := q.OweFold(ctx, "1"); err != nil { // a cause after the fold began
		t.Fatal(err)
	}
	_ = q.ClearOwedFold(ctx, store.ClearOwedFoldParams{ID: "1", Started: started})
	if ids, _ := q.ListOwedFolds(ctx, []string{"FOLDED"}); !slices.Equal(ids, []string{"1"}) {
		t.Fatalf("cleared a newer cause: %v", ids)
	}
	started, _ = q.Clock(ctx)
	_ = q.ClearOwedFold(ctx, store.ClearOwedFoldParams{ID: "1", Started: started})
	if ids, _ := q.ListOwedFolds(ctx, []string{"FOLDED"}); len(ids) != 0 {
		t.Fatalf("%v", ids)
	}
}

// One branch is one source per request, and a number one request per
// repository.
func TestUniqueness(t *testing.T) {
	q := store.New(testkit.Database(t))
	insert(t, q, "1", "a", 1, "FOLDED")
	if err := q.InsertSource(ctx, store.InsertSourceParams{RequestID: "1", Branch: "main", Priority: "LOW", AddedAt: time.Now()}); err == nil {
		t.Fatal("a source twice")
	}
	if err := q.InsertRequest(ctx, store.InsertRequestParams{
		ID: "2", RepoID: "a", ProjectID: "p", ShortSlug: "x", Number: 1, QualifiedID: "x-rr-1b",
		FoldBranch: "f", MainBranch: "main", State: "PENDING", CreatedAt: time.Now(),
	}); err == nil {
		t.Fatal("a number twice")
	}
	r, err := q.GetRequestByQualifiedID(ctx, store.GetRequestByQualifiedIDParams{RepoID: "a", QualifiedID: "X-RR-1"})
	if err != nil || r.ID != "1" {
		t.Fatalf("%v %+v", err, r)
	}
}

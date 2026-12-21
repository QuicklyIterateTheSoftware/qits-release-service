package migrations_test

// V0053 drops what V0051 left of release_pipeline (qits-4251), beside the
// previous binary: it deploys start-first.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/migrations"
)

// cleanupVersion is the drop's migration.
const cleanupVersion = "V0053__"

// folds stages n requests r1 to r<n>, each with a fold worktree of the id n
// and two pipelines; jobs jobs spread over the pipelines.
func folds(t *testing.T, pool *db.Pool, n, jobs int) {
	t.Helper()
	exec(t, pool, fmt.Sprintf(`
insert into release_request (id, repo_id, project_id, project_slug, repo_name, short_slug, number, qualified_id,
    fold_branch, main_branch, state, merged_sha, created_at, updated_at, attempt_started_at, state_since)
select 'r' || n, 'repo-' || n, 'p-qits', 'qits', 'qnets-' || n, 'q' || n, 1, 'q' || n || '-rr-1', 'rel/q' || n || '-rr-1/fold',
       'main', 'FOLDED', lpad('f2x' || n, 40, '0'), now(), now(), now(), now()
from generate_series(1, %[1]d) n;

insert into release_worktree (id, request_id, kind, name, path, branch, state, updated_at)
select n, 'r' || n, 'FOLD', 'fold', '/workspace/fold', 'b', 'READY', now() from generate_series(1, %[1]d) n;

insert into release_pipeline (request_id, fold_sha, created_at)
select 'r' || n, lpad('f' || f || 'x' || n, 40, '0'), now() from generate_series(1, %[1]d) n, generate_series(1, 2) f order by n, f;

insert into release_job (pipeline_id, position, name, place, worktree_id, generation, sha, kind, created_at)
select p.id, j.position, 'build', 'CONTAINER', substr(p.request_id, 2)::bigint, 1, p.fold_sha, 'FOLD', now()
from (select i %% (2 * %[1]d) + 1 as nth, i / (2 * %[1]d) + 1 as position from generate_series(0, %[2]d - 1) i) j
join (select *, row_number() over (order by id) as nth from release_pipeline) p on p.nth = j.nth;

analyze`, n, jobs))
}

// planOf plans one more move of request n as the service does, in one
// transaction, with the statements the previous binary has too.
func planOf(ctx context.Context, pool *db.Pool, n int) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := store.Open(tx)
	sha, id := sha("f2", n), fmt.Sprintf("r%d", n)
	p, err := q.EnsurePipeline(ctx, store.EnsurePipelineParams{RequestID: id, FoldSha: sha, CreatedAt: time.Now()})
	if err != nil {
		return err
	}
	last, err := q.LastJobPosition(ctx, p.ID)
	if err != nil {
		return err
	}
	w, err := q.MoveWorktree(ctx, store.MoveWorktreeParams{ID: int64(n), WantedSha: &sha, UpdatedAt: time.Now()})
	if err != nil {
		return err
	}
	if _, err := q.InsertJob(ctx, store.InsertJobParams{PipelineID: p.ID, Position: last + 1, Name: "build", Place: "CONTAINER",
		WorktreeID: w.ID, Generation: w.Generation, Sha: sha, Kind: "FOLD", CreatedAt: time.Now()}); err != nil {
		return err
	}
	if _, err := q.ListPipelines(ctx, id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// At the live volume, with four writers planning moves throughout, the drop
// takes well under a second and fails none of them, on the connections and
// prepared statements they had before it.
func TestTheRetiredColumnsGoBesideLiveWriters(t *testing.T) {
	const requests, jobs, writers = 11500, 80000, 4 // 23,000 pipelines
	pool := before(t, cleanupVersion)
	folds(t, pool, requests, jobs)
	if p, j := count(t, pool, `select count(*) from release_pipeline`), count(t, pool, `select count(*) from release_job`); p != 2*requests || j != jobs {
		t.Fatalf("%d pipelines, %d jobs staged", p, j)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var slowest time.Duration
	var planned int
	var failed error
	for k := range writers {
		wg.Go(func() {
			for i := k; ; i += writers {
				select {
				case <-stop:
					return
				default:
				}
				at := time.Now()
				err := planOf(ctx, pool, i%requests+1)
				mu.Lock()
				slowest, planned = max(slowest, time.Since(at)), planned+1
				if err != nil && failed == nil {
					failed = err
				}
				mu.Unlock()
			}
		})
	}
	time.Sleep(500 * time.Millisecond)
	mu.Lock()
	usual, beforeIt := slowest, planned
	slowest = 0
	mu.Unlock()
	started := time.Now()
	_, err := db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{})
	took := time.Since(started)
	time.Sleep(500 * time.Millisecond)
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("dropped in %s; %d moves planned before, %d in all; the slowest took %s before, %s from then on", took, beforeIt, planned, usual, slowest)
	if failed != nil {
		t.Fatalf("a writer beside the drop: %v", failed)
	}
	if took > 3*time.Second || slowest > 3*time.Second || beforeIt == 0 || planned == beforeIt {
		t.Fatalf("the drop took %s, the slowest write beside it %s", took, slowest)
	}
	if got := count(t, pool, `select count(*) from information_schema.columns where table_schema = current_schema()
		and table_name = 'release_pipeline' and column_name in ('worktree_id', 'generation', 'sha')`); got != 0 {
		t.Fatalf("%d retired columns are left", got)
	}
	if got := count(t, pool, `select count(*) from pg_constraint where conrelid = 'release_pipeline'::regclass and conname = 'uk_release_pipeline'`); got != 0 {
		t.Fatal("uk_release_pipeline is left")
	}
	if got := count(t, pool, `select count(*) from release_job`); got != jobs+planned {
		t.Fatalf("%d jobs, %d planned", got, planned)
	}
}

// Behind a transaction that holds release_worktree, the second table it
// locks, the drop gives up within seconds and leaves the schema; it runs
// once the lock is free.
func TestTheDropGivesUpOnAHeldLock(t *testing.T) {
	pool := before(t, cleanupVersion)
	folds(t, pool, 2, 4)
	old, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Rollback(ctx) }()
	if _, err := old.Exec(ctx, `select count(*) from release_worktree`); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	_, err = db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{})
	took := time.Since(started)
	if err == nil || !strings.Contains(err.Error(), "lock timeout") || took > 8*time.Second {
		t.Fatalf("the drop behind a held lock, after %s: %v", took, err)
	}
	if err := planOf(ctx, pool, 1); err != nil {
		t.Fatalf("a write after the drop gave up: %v", err)
	}
	if err := old.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := planOf(ctx, pool, 2); err != nil {
		t.Fatal(err)
	}
}

package migrations_test

// V0051 merges the pipelines of each fold into one (qits-4251). The fixture
// is qnets-rr-27's shape, per request: two folds, the first with a source
// moved before its fold's first move and an automation, the second with two
// sources, three automations, a replan, a release commit and a release.

import (
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
	"qits.wohlben.eu/qits-release-service/migrations"
)

// pipelineVersion is the merge's migration.
const pipelineVersion = "V0051__"

// before is a fresh schema migrated to just before version.
func before(t *testing.T, version string) *db.Pool {
	t.Helper()
	admin, err := pgxpool.New(ctx, pgtest.DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("t_pipe_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "create schema "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		defer admin.Close()
		_, _ = admin.Exec(ctx, "drop schema "+schema+" cascade")
	})
	cfg := admin.Config()
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	all, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		t.Fatal(err)
	}
	upTo := fstest.MapFS{}
	for _, e := range all {
		if e.Name() >= version {
			continue
		}
		b, err := fs.ReadFile(migrations.FS, e.Name())
		if err != nil {
			t.Fatal(err)
		}
		upTo[e.Name()] = &fstest.MapFile{Data: b}
	}
	if _, err := db.Migrate(ctx, pool, upTo, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	return pool
}

// shapes stages n requests of qnets-rr-27's shape, r1 to r<n>, each pipeline
// with jobs jobs (at most 10). Request n's worktrees, pipelines and jobs have
// the ids n*100+k, n*100+i and (n*100+i)*10+j; each job has one step of the
// same id.
func shapes(t *testing.T, pool *db.Pool, n, jobs int) {
	t.Helper()
	exec(t, pool, fmt.Sprintf(`
create temp table shape_n as select n from generate_series(1, %d) n;

insert into release_request (id, repo_id, project_id, project_slug, repo_name, short_slug, number, qualified_id,
    fold_branch, main_branch, state, merged_sha, version, created_at, updated_at, attempt_started_at, state_since)
select 'r' || n, 'repo-' || n, 'p-qits', 'qits', 'qnets-' || n, 'q' || n, 1, 'q' || n || '-rr-1', 'rel/q' || n || '-rr-1/fold',
       'main', 'FAILED', lpad('f2x' || n, 40, '0'), 'v' || n, timestamptz '2026-12-01', timestamptz '2026-12-01',
       timestamptz '2026-12-01', timestamptz '2026-12-01'
from shape_n;

insert into release_release (request_id, fold_sha, mode, stage, version, tag, plan, release_sha, created_at, updated_at)
select 'r' || n, lpad('f2x' || n, 40, '0'), 'REAL', 'FAILED', 'v' || n, 'v' || n, '{}', lpad('relx' || n, 40, '0'),
       timestamptz '2026-12-01', timestamptz '2026-12-01'
from shape_n;

insert into release_worktree (id, request_id, kind, name, path, branch, state, updated_at)
select n * 100 + k, 'r' || n, kind, case when kind in ('RELEASE', 'RELEASE_COMMIT') then 'v' || n else name end,
       'p' || k, 'b', 'READY', timestamptz '2026-12-01'
from shape_n, (values (1, 'FOLD', 'fold'), (2, 'SOURCE', 'a'), (3, 'SOURCE', 'b'), (4, 'AUTOMATION', 'auto1'),
                      (5, 'AUTOMATION', 'auto2'), (6, 'AUTOMATION', 'auto3'), (7, 'RELEASE_COMMIT', ''), (8, 'RELEASE', '')) w (k, kind, name);

-- i, worktree k, generation, commit, minute, CLI version
create temp table shape_pipe as
select * from (values
    (1, 2, 1, 'sa1', 1, null),   -- a source's move before its fold's first: the oldest fold
    (2, 4, 1, 'f1', 2, 'cX'),    -- an automation of the first fold, its CLI earlier than the fold's
    (3, 1, 1, 'f1', 3, 'c1'),    -- the first fold
    (4, 2, 2, 'sa2', 4, null),   -- the source moves under the first fold
    (5, 1, 2, 'f2', 10, null),   -- the second fold
    (6, 2, 3, 'sa2', 11, null),
    (7, 3, 1, 'sb', 12, null),
    (8, 4, 2, 'f2', 13, 'c2'),
    (9, 5, 1, 'f2', 14, null),
    (10, 6, 1, 'f2', 15, null),
    (11, 1, 3, 'f2', 16, null),  -- a replan
    (12, 7, 1, 'f2', 20, null),  -- the release commit, at the fold
    (13, 8, 1, 'rel', 21, null)  -- the release, at its tag commit
) p (i, k, generation, sha, minute, cli);

insert into release_pipeline (id, request_id, worktree_id, generation, sha, created_at, cli_version)
select n * 100 + i, 'r' || n, n * 100 + k, generation, lpad(sha || 'x' || n, 40, '0'),
       timestamptz '2026-12-01' + minute * interval '1 minute', cli
from shape_n, shape_pipe;

insert into release_job (id, pipeline_id, position, name, place)
select (n * 100 + i) * 10 + j, n * 100 + i, j, case j when 0 then 'prepare' else 'build' end,
       case j when 0 then 'PREPARER' else 'CONTAINER' end
from shape_n, shape_pipe, generate_series(0, %d - 1) j;

insert into release_step_run (id, request_id, worktree_id, generation, position, phase, step, owner, sha, digest, state,
    created_at, updated_at, job_id)
select j.id, p.request_id, p.worktree_id, p.generation, 0, 'build', j.name, 'platform', p.sha, 'd', 'SUCCEEDED',
       p.created_at, p.created_at, j.id
from release_job j join release_pipeline p on p.id = j.pipeline_id;

drop table shape_pipe;
drop table shape_n;`, n, jobs))
}

type mergedJob struct {
	pipeline, id   int64
	position       int32
	worktree, gen  int64
	sha, kind      string
	createdMinutes int
}

// jobsOf are request n's jobs in their pipelines' order.
func jobsOf(t *testing.T, pool *db.Pool, n int) []mergedJob {
	t.Helper()
	rows, err := pool.Query(ctx, `
select j.pipeline_id, j.id, j.position, j.worktree_id, j.generation, j.sha, j.kind,
       (extract(epoch from j.created_at - timestamptz '2026-12-01') / 60)::int
from release_job j join release_pipeline p on p.id = j.pipeline_id
where p.request_id = $1 order by j.pipeline_id, j.position`, fmt.Sprintf("r%d", n))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []mergedJob
	for rows.Next() {
		var j mergedJob
		if err := rows.Scan(&j.pipeline, &j.id, &j.position, &j.worktree, &j.gen, &j.sha, &j.kind, &j.createdMinutes); err != nil {
			t.Fatal(err)
		}
		out = append(out, j)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func sha(s string, n int) string { return fmt.Sprintf("%040s", fmt.Sprintf("%sx%d", s, n)) }

// Each fold's earlier pipelines merge into one, its earliest: a source's
// move goes to the fold that stood when it was planned (the oldest fold
// when none stood yet), the release commit and the release to the fold of
// their release; every job keeps its move and its step, in the order the
// moves were made; the fold's move's CLI version is kept.
func TestTheBackfillMergesAFoldsPipelines(t *testing.T) {
	pool := before(t, pipelineVersion)
	shapes(t, pool, 2, 2)
	if _, err := db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := count(t, pool, `select count(*) from release_pipeline`); got != 4 {
		t.Fatalf("%d pipelines, want 2 per request", got)
	}
	type pipe struct {
		id        int64
		fold, cli string
		minute    int
	}
	rows, err := pool.Query(ctx, `
select id, fold_sha, coalesce(cli_version, ''), (extract(epoch from created_at - timestamptz '2026-12-01') / 60)::int
from release_pipeline where request_id = 'r1' order by id`)
	if err != nil {
		t.Fatal(err)
	}
	var pipes []pipe
	for rows.Next() {
		var p pipe
		if err := rows.Scan(&p.id, &p.fold, &p.cli, &p.minute); err != nil {
			t.Fatal(err)
		}
		pipes = append(pipes, p)
	}
	rows.Close()
	want := []pipe{{101, sha("f1", 1), "c1", 1}, {105, sha("f2", 1), "c2", 10}}
	if fmt.Sprint(pipes) != fmt.Sprint(want) {
		t.Fatalf("pipelines\n got %v\nwant %v", pipes, want)
	}

	// The jobs, appended in the order of their old pipelines and positions.
	type move struct {
		i, k, gen int64
		sha       string
		kind      string
		minute    int
	}
	first := []move{{1, 2, 1, "sa1", "SOURCE", 1}, {2, 4, 1, "f1", "AUTOMATION", 2}, {3, 1, 1, "f1", "FOLD", 3}, {4, 2, 2, "sa2", "SOURCE", 4}}
	second := []move{{5, 1, 2, "f2", "FOLD", 10}, {6, 2, 3, "sa2", "SOURCE", 11}, {7, 3, 1, "sb", "SOURCE", 12},
		{8, 4, 2, "f2", "AUTOMATION", 13}, {9, 5, 1, "f2", "AUTOMATION", 14}, {10, 6, 1, "f2", "AUTOMATION", 15},
		{11, 1, 3, "f2", "FOLD", 16}, {12, 7, 1, "f2", "RELEASE_COMMIT", 20}, {13, 8, 1, "rel", "RELEASE", 21}}
	var wantJobs []mergedJob
	for _, part := range []struct {
		pipeline int64
		moves    []move
	}{{101, first}, {105, second}} {
		pos := int32(0)
		for _, m := range part.moves {
			for j := int64(0); j < 2; j++ {
				pos++
				wantJobs = append(wantJobs, mergedJob{pipeline: part.pipeline, id: (100+m.i)*10 + j, position: pos, worktree: 100 + m.k,
					gen: m.gen, sha: sha(m.sha, 1), kind: m.kind, createdMinutes: m.minute})
			}
		}
	}
	if got := jobsOf(t, pool, 1); fmt.Sprint(got) != fmt.Sprint(wantJobs) {
		t.Fatalf("jobs\n got %v\nwant %v", got, wantJobs)
	}
	// Every step keeps its job.
	if got := count(t, pool, `select count(*) from release_step_run where job_id is null or job_id <> id`); got != 0 {
		t.Fatalf("%d steps lost their job", got)
	}
	// The old move columns are empty, kept one release for a previous
	// binary still running beside this schema.
	if got := count(t, pool, `select count(*) from release_pipeline where worktree_id is not null or generation is not null or sha is not null`); got != 0 {
		t.Fatalf("%d pipelines keep a move", got)
	}
	// One pipeline per fold, from now on.
	if _, err := pool.Exec(ctx, `insert into release_pipeline (request_id, fold_sha, created_at) values ('r1', $1, now())`, sha("f1", 1)); err == nil {
		t.Fatal("a second pipeline of a fold was stored")
	}
}

// The backfill is set-based: the live database's size (about 19,600
// pipelines on 2026-12-21, five jobs and steps to a pipeline) merges in a few
// seconds, well inside a deploy's start and its statement_timeout.
func TestTheBackfillTakesALiveVolume(t *testing.T) {
	const deleted = 75             // the requests whose jobs leave pages with free space
	const requests, jobs = 1510, 5 // 19,630 pipelines, 98,150 jobs and steps
	pool := before(t, pipelineVersion)
	shapes(t, pool, requests, jobs)
	if got := count(t, pool, `select count(*) from release_job`); got != requests*13*jobs {
		t.Fatalf("%d jobs staged", got)
	}
	// Pages of release_job with free space, as aborted moves leave: some job
	// then moves within its page, and Postgres does not use an index this
	// migration builds on release_job. qrels-rr-245 most likely failed on that.
	exec(t, pool, `create index tmp_step_job on release_step_run (job_id)`)
	exec(t, pool, `delete from release_request where substr(id, 2)::int % 20 = 0 and id <> 'r1510'`)
	exec(t, pool, `drop index tmp_step_job`)
	exec(t, pool, `vacuum release_job`)
	exec(t, pool, `analyze`)
	started := time.Now()
	if _, err := db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	took := time.Since(started)
	t.Logf("merged %d pipelines and %d jobs into %d pipelines in %s", (requests-deleted)*13, (requests-deleted)*13*jobs, (requests-deleted)*2, took)
	if took > 15*time.Second {
		t.Fatalf("the backfill took %s", took)
	}
	if got := count(t, pool, `select count(*) from release_pipeline`); got != (requests-deleted)*2 {
		t.Fatalf("%d pipelines", got)
	}
	if got := count(t, pool, `select count(*) from release_job`); got != (requests-deleted)*13*jobs {
		t.Fatalf("%d jobs", got)
	}
	if got := count(t, pool, `
select count(*) from (select pipeline_id, count(*) c, min(position) lo, max(position) hi from release_job group by pipeline_id) p
where lo <> 1 or hi <> c`); got != 0 {
		t.Fatalf("%d pipelines with gaps in their jobs' positions", got)
	}
	if got := count(t, pool, `select count(*) from release_step_run where job_id is null`); got != 0 {
		t.Fatalf("%d steps lost their job", got)
	}
	// Every foreign key is back.
	if got := count(t, pool, `select count(*) from pg_constraint where conrelid = 'release_job'::regclass and contype = 'f' and convalidated and confdeltype = 'c'`); got != 2 {
		t.Fatalf("%d foreign keys on release_job", got)
	}
	last := jobsOf(t, pool, requests)
	if last[len(last)-1].kind != "RELEASE" {
		t.Fatal("the last request's release job is not its pipeline's last")
	}
}

// A transaction of the previous binary that holds release_job does not
// freeze the platform behind the merge: the merge gives up on
// the lock after a few seconds, rolls back and leaves the old schema, which
// that binary keeps writing; once the lock is free it runs.
func TestTheBackfillGivesUpOnAHeldLock(t *testing.T) {
	pool := before(t, pipelineVersion)
	shapes(t, pool, 2, 2)
	old, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Rollback(ctx) }()
	if _, err := old.Exec(ctx, `select count(*) from release_job`); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	_, err = db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{})
	took := time.Since(started)
	if err == nil || !strings.Contains(err.Error(), "lock timeout") {
		t.Fatalf("the merge behind a held lock: %v", err)
	}
	if took > 15*time.Second {
		t.Fatalf("the merge waited %s for the lock", took)
	}
	if got := count(t, pool, `select count(*) from information_schema.columns where table_name = 'release_pipeline' and column_name = 'fold_sha' and table_schema = current_schema()`); got != 0 {
		t.Fatal("the merge left part of its schema")
	}
	if _, err := old.Exec(ctx, `insert into release_job (id, pipeline_id, position, name, place) values (99999, 101, 9, 'late', 'CONTAINER')`); err != nil {
		t.Fatalf("the previous binary's write after the merge gave up: %v", err)
	}
	if err := old.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := count(t, pool, `select count(*) from release_pipeline`); got != 4 {
		t.Fatalf("%d pipelines", got)
	}
}

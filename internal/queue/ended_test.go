package queue_test

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The ended steps are the same rows in the same order whether they are among
// the newest of all projects or not (qits-5892): endedSteps answers what
// ListQueueEndedSteps, which reads them all, does. 2,000 is how many
// ListQueueNewestEndedSteps looks at.
func TestEndedStepsAreThoseOfAllSteps(t *testing.T) {
	f := &fixture{t: t, pool: testkit.Database(t)}
	// big has nearly all steps, some has one in fifty, and those of old are all
	// older than the newest 2,000.
	for i, p := range []string{"big", "some", "old"} {
		for n := range 2 {
			f.request(fmt.Sprintf("%s-%d", p, n), p, fmt.Sprintf("r-%s-%d", p, n), fmt.Sprintf("app-%d", n), 10*i+n, "FOLDED")
		}
	}
	f.job(1, "big-0", 1, "PREPARER")
	// Four steps end in the same second, one in seven has no end, and one in
	// eleven has not ended. The newest have the lowest ids.
	f.exec(`insert into release_step_run (id, request_id, worktree_id, generation, position, phase, step, owner, sha, digest, state, created_at, started_at, finished_at, updated_at, job_id)
		select i, w.request_id, w.id, 1, i, 'build', 'step ' || i % 5, 'archetype', 'sha', 'digest',
			case when i % 11 = 0 then 'RUNNING' else (array['SUCCEEDED', 'SUCCEEDED', 'FAILED', 'SKIPPED', 'SUPERSEDED', 'OWED'])[1 + i % 6] end,
			$1, $1, case when i % 7 > 0 and i % 11 > 0 then $1::timestamptz - i / 4 * interval '1 second' end, $1::timestamptz - i / 4 * interval '1 second',
			case when i % 3 = 0 and w.request_id = 'big-0' then 1 end
		from generate_series(1, 2800) as i
		join release_worktree w on w.request_id = case when i > 2700 then 'old' when i % 50 = 0 then 'some' else 'big' end || '-' || i / 2 % 2`, at(0))
	q := store.Open(f.pool)
	all, bigs := []string{}, 0
	for _, projects := range [][]string{all, {"big"}, {"big-slug"}, {"some"}, {"old"}, {"some", "old"}, {"nobody"}} {
		for _, states := range [][]string{queue.EndedStates, {"FAILED"}, {"OWED", "SKIPPED"}} {
			for _, by := range []struct{ repository, request *string }{{}, {repository: ptr("app-1")}, {repository: ptr("r-big-0")}, {request: ptr("X-RR-1")}, {request: ptr("old-0")}} {
				for _, limit := range []int32{1, 20, 500} {
					p := store.ListQueueEndedStepsParams{EveryProject: len(projects) == 0, Projects: projects, States: states, Repository: by.repository, Request: by.request, MaxRows: limit}
					want, err := q.ListQueueEndedSteps(ctx, p)
					if err != nil {
						t.Fatal(err)
					}
					got, err := queue.EndedSteps(ctx, q, p)
					if err != nil {
						t.Fatal(err)
					}
					if len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
						t.Fatalf("%+v: %d rows, of all steps %d, or not the same", p, len(got), len(want))
					}
					if len(want) == int(limit) {
						bigs++
					}
				}
			}
		}
	}
	if bigs < 50 {
		t.Errorf("only %d answers were full", bigs)
	}
	// The first page of the largest project and of all takes the newest alone.
	for _, p := range []store.ListQueueNewestEndedStepsParams{{EveryProject: true, Projects: all, States: queue.EndedStates, MaxRows: 50}, {Projects: []string{"big"}, States: queue.EndedStates, MaxRows: 50}} {
		if got, err := q.ListQueueNewestEndedSteps(ctx, p); err != nil || len(got) != 50 {
			t.Errorf("%+v: %d of the newest, %v", p, len(got), err)
		}
	}
}

// recorded keeps the last query it passed on.
type recorded struct {
	store.DBTX
	sql string
}

func (r *recorded) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	r.sql = sql
	return r.DBTX.Query(ctx, sql, args...)
}

// The plan that a connection keeps for ListQueueNewestEndedSteps, for any
// parameters, reads the newest steps from their index, whose order and states
// are the query's, and then those steps by their key. Without the index every
// read sorts all ended steps, 2 s for 600,000; a plain join of the newest with
// the other tables took minutes there.
func TestNewestEndedStepsTakeTheirIndex(t *testing.T) {
	f := &fixture{t: t, pool: testkit.Database(t)}
	// Enough rows that reading a table whole is not the cheapest anyway.
	f.exec(`insert into release_request (id, repo_id, project_id, project_slug, repo_name, short_slug, number, qualified_id, fold_branch, main_branch, state, created_at, updated_at)
		select 'r' || i, 'repo', 'p', 'p', 'app', 'x', i, 'x-rr-' || i, 'f', 'main', 'FINALIZED', $1, $1 from generate_series(1, 1000) as i`, at(0))
	f.exec(`insert into release_worktree (id, request_id, kind, name, path, branch, generation, planned, state, updated_at)
		select number, id, 'FOLD', 'w', 'p', 'b', 1, 1, 'BUILD', $1 from release_request`, at(0))
	f.exec(`insert into release_step_run (request_id, worktree_id, generation, position, phase, step, owner, sha, digest, state, detail, created_at, finished_at, updated_at)
		select 'r' || 1 + i % 1000, 1 + i % 1000, 1, i, 'build', 'test', 'archetype', 'sha', 'digest', 'SUCCEEDED', repeat('x', 300), $1, $1::timestamptz + i * interval '1 second', $1
		from generate_series(1, 20000) as i`, at(0))
	f.exec("analyze")
	conn, err := f.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	asked := &recorded{DBTX: conn}
	if _, err := store.New(asked).ListQueueNewestEndedSteps(ctx, store.ListQueueNewestEndedStepsParams{EveryProject: true, Projects: []string{}, States: queue.EndedStates, MaxRows: 50}); err != nil {
		t.Fatal(err)
	}
	// The kept plan is asked for without parameters, which pgx's own calls refuse.
	res, err := conn.Conn().PgConn().Exec(ctx, "explain (generic_plan) "+asked.sql).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, row := range res[0].Rows {
		lines = append(lines, string(row[0]))
	}
	plan := strings.Join(lines, "\n")
	if !strings.Contains(plan, "Index Scan using ix_release_step_run_ended ") {
		t.Errorf("the plan does not take ix_release_step_run_ended:\n%s", plan)
	}
	if n := strings.Count(plan, "Sort Key"); n != 1 {
		t.Errorf("%d sorts; the last one alone is needed, the index has the order:\n%s", n, plan)
	}
	for _, kept := range []string{"CTE newest", "CTE page", "Subquery Scan on r", "Index Scan using release_request_pkey on release_request q "} {
		if !strings.Contains(plan, kept) {
			t.Errorf("the newest steps are not read by themselves (no %q):\n%s", kept, plan)
		}
	}
	for _, whole := range []string{"Seq Scan on release_step_run", "using ix_release_step_run_request "} {
		if strings.Contains(plan, whole) {
			t.Errorf("the plan reads more than the newest steps (%s):\n%s", whole, plan)
		}
	}
}

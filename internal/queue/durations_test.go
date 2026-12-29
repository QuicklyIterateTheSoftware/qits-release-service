package queue_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// durationReads counts the reads of the run times, and breaks them while
// broken is set.
type durationReads struct {
	n      atomic.Int32
	broken atomic.Bool
}

func (d *durationReads) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if strings.Contains(q.SQL, "name: ListStepDurations ") {
		d.n.Add(1)
		if d.broken.Load() {
			ctx, cancel := context.WithCancel(ctx)
			cancel()
			return ctx
		}
	}
	return ctx
}

func (d *durationReads) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// Callers at once read each project's run times once and get their own
// project's, a reader that changes its plan changes nobody else's, and a read
// that fails is not kept (qits-5573).
func TestPlanKeepsRunTimes(t *testing.T) {
	f := &fixture{t: t, pool: testkit.Database(t)}
	// The same step in two projects takes 100 s and 300 s.
	for i, project := range []string{"p", "q"} {
		w := f.request(project+"-rr", project, "repo-"+project, "app", 1, "FOLDED")
		f.step(stepRow{id: int64(10*i + 1), request: project + "-rr", worktree: w, pos: 0, name: "test", state: "SUCCEEDED", started: ptr(0), finished: ptr(100 + 200*i)})
		f.step(stepRow{id: int64(10*i + 2), request: project + "-rr", worktree: w, pos: 1, name: "test", state: "RUNNING", started: ptr(500)})
	}
	ends := map[string]time.Time{"p": at(600), "q": at(800)}
	step := map[string]int64{"p": 2, "q": 12}
	reads := &durationReads{}
	cfg := f.pool.Config()
	cfg.ConnConfig.Tracer = reads
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	q := store.Open(pool)
	var now atomic.Int64
	now.Store(510)
	r := &queue.Reader{DB: pool, Now: func() time.Time { return at(int(now.Load())) }}

	reads.broken.Store(true)
	if _, err := r.Plan(ctx, q, []string{"p"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("a read that fails: %v", err)
	}
	reads.broken.Store(false)
	reads.n.Store(0)

	all := func() {
		t.Helper()
		var wg sync.WaitGroup
		for i := range 40 {
			wg.Go(func() {
				project := []string{"p", "q"}[i%2]
				plan, err := r.Plan(ctx, q, []string{project})
				if err != nil {
					t.Error(err)
					return
				}
				end := plan.Places[step[project]].PredictedFinishAt
				if len(plan.Rows) != 1 || end == nil || !end.Equal(ends[project]) {
					t.Errorf("%s: %d steps, the end %v, not %v", project, len(plan.Rows), end, ends[project])
					return
				}
				*end = at(0)
				plan.Rows[0].RepoID = "another"
				clear(plan.Places)
			})
		}
		wg.Wait()
	}
	all()
	if n := reads.n.Load(); n != 2 {
		t.Errorf("40 callers of two projects read the run times %d times, not 2", n)
	}
	// They are kept for a minute, whatever ends meanwhile.
	f.exec(`update release_step_run set finished_at = finished_at + interval '50 seconds' where state = 'SUCCEEDED'`)
	now.Store(569)
	all()
	if n := reads.n.Load(); n != 2 {
		t.Errorf("read again within the minute: %d", n)
	}
	now.Store(570)
	ends = map[string]time.Time{"p": at(650), "q": at(850)}
	all()
	if n := reads.n.Load(); n != 4 {
		t.Errorf("%d reads after the minute, not 4", n)
	}
}

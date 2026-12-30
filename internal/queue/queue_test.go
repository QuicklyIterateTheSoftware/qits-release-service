package queue_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

var t0 = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

func at(s int) time.Time   { return t0.Add(time.Duration(s) * time.Second) }
func ptr[T any](v T) *T    { return &v }
func atp(s int) *time.Time { return ptr(at(s)) }

// row is a live step of a request's worktree, its turn come at turn.
func row(id int64, request string, worktree int64, position int32, step, state string, turn int) queue.Row {
	return queue.Row{
		Step: store.ReleaseStepRun{ID: id, RequestID: request, WorktreeID: worktree, Generation: 1, Position: position,
			Phase: "build", Step: step, State: state, CreatedAt: at(0)},
		QualifiedID: request, RequestState: "FOLDED", RepoID: "repo", TurnAt: at(turn),
	}
}

func running(r queue.Row, started int, target string) queue.Row {
	r.Step.StartedAt, r.Step.TargetID = atp(started), ptr(target)
	return r
}

func leased(r queue.Row, target, detail string) queue.Row {
	r.Step.TargetID, r.Step.Detail = ptr(target), ptr(detail)
	return r
}

func ids(p queue.Plan) []int64 {
	var out []int64
	for _, r := range p.Rows {
		out = append(out, r.Step.ID)
	}
	return out
}

// The plan answers what runs (oldest start first), then what waits for its
// lease in the order its turn came, whatever its id, then what waits for an
// earlier step of its own pipeline.
func TestComputeOrdersAsTheSchedulerRuns(t *testing.T) {
	rows := []queue.Row{
		row(1, "a", 10, 2, "report", "QUEUED", 50),
		leased(row(2, "b", 20, 1, "test", "LEASED", 90), "t1", "Waiting: target ws has 4000 of 10000 MB free"),
		leased(row(3, "c", 30, 1, "test", "LEASED", 30), "t1", "Waiting: target ws has 4000 of 10000 MB free"),
		running(row(4, "a", 10, 1, "test", "RUNNING", 40), 45, "t1"),
		running(row(5, "d", 40, 1, "test", "RUNNING", 10), 15, "t2"),
		row(6, "e", 50, 0, "checkout", "STARTING", 95),
	}
	p := queue.Compute(rows, queue.Durations{}, at(100))
	if got, want := ids(p), []int64{5, 4, 3, 2, 6, 1}; !slices.Equal(got, want) {
		t.Fatalf("order %v, want %v", got, want)
	}
	for id, want := range map[int64]struct {
		group    queue.Group
		position int32
	}{5: {queue.Running, 0}, 4: {queue.Running, 0}, 3: {queue.Next, 1}, 2: {queue.Next, 2}, 6: {queue.Next, 3}, 1: {queue.Waiting, 0}} {
		pl := p.Places[id]
		if pl.Group != want.group {
			t.Errorf("step %d: group %s, want %s", id, pl.Group, want.group)
		}
		if got := pl.Position; want.position == 0 && got != nil || want.position != 0 && (got == nil || *got != want.position) {
			t.Errorf("step %d: position %v, want %d", id, got, want.position)
		}
	}
	if r := p.Places[3].Reason; r == nil || *r != "Waiting: target ws has 4000 of 10000 MB free" {
		t.Errorf("a lease's wait: %v", r)
	}
	if r := p.Places[6].Reason; r == nil || *r != "Asking for its container." {
		t.Errorf("a step asking for its lease: %v", r)
	}
	if r := p.Places[1].Reason; r == nil || *r != "Waits for build/test, the step before it." {
		t.Errorf("a step behind another: %v", r)
	}
}

// A lease granted on a target and not started yet runs: it holds its
// memory. One that only asked waits.
func TestGroupOf(t *testing.T) {
	for _, c := range []struct {
		s    store.ReleaseStepRun
		want queue.Group
	}{
		{store.ReleaseStepRun{State: "RUNNING"}, queue.Running},
		{store.ReleaseStepRun{State: "ENDING"}, queue.Running},
		{store.ReleaseStepRun{State: "LEASED", GrantedAt: atp(1)}, queue.Running},
		{store.ReleaseStepRun{State: "LEASED"}, queue.Next},
		{store.ReleaseStepRun{State: "STARTING"}, queue.Next},
		{store.ReleaseStepRun{State: "QUEUED"}, queue.Waiting},
		{store.ReleaseStepRun{State: "FAILED"}, queue.Finished},
		{store.ReleaseStepRun{State: "OWED"}, queue.Finished},
	} {
		if got := queue.GroupOf(c.s); got != c.want {
			t.Errorf("%s (granted %v): %s, want %s", c.s.State, c.s.GrantedAt != nil, got, c.want)
		}
	}
}

// A running step ends at its start and its expected time; a step that
// waits for room on a target starts when the k-th running step there ends;
// a step behind another starts when that one ends.
func TestComputePredicts(t *testing.T) {
	d := queue.Durations{{RepoID: "repo", Phase: "build", Step: "test"}: 300 * time.Second,
		{RepoID: "repo", Phase: "build", Step: "report"}: 20 * time.Second}
	rows := []queue.Row{
		running(row(1, "a", 10, 1, "test", "RUNNING", 0), 0, "t1"),
		running(row(2, "b", 20, 1, "test", "RUNNING", 0), 100, "t1"),
		row(3, "a", 10, 2, "report", "QUEUED", 0),
		leased(row(4, "c", 30, 1, "test", "LEASED", 10), "t1", "Waiting"),
		leased(row(5, "d", 40, 1, "test", "LEASED", 20), "t1", "Waiting"),
		leased(row(6, "e", 50, 1, "test", "LEASED", 30), "t1", "Waiting"),
		leased(row(7, "f", 60, 1, "test", "LEASED", 40), "t2", "Waiting"),
		row(8, "g", 70, 1, "unknown", "RUNNING", 0),
	}
	rows[7].Step.StartedAt = atp(50)
	p := queue.Compute(rows, d, at(200))
	check := func(id int64, field string, got *time.Time, want *time.Time) {
		t.Helper()
		if (got == nil) != (want == nil) || got != nil && !got.Equal(*want) {
			t.Errorf("step %d %s: %v, want %v", id, field, got, want)
		}
	}
	check(1, "finish", p.Places[1].PredictedFinishAt, atp(300))
	check(2, "finish", p.Places[2].PredictedFinishAt, atp(400))
	check(3, "start", p.Places[3].PredictedStartAt, atp(300))
	check(3, "finish", p.Places[3].PredictedFinishAt, atp(320))
	check(4, "start", p.Places[4].PredictedStartAt, atp(300))
	check(4, "finish", p.Places[4].PredictedFinishAt, atp(600))
	check(5, "start", p.Places[5].PredictedStartAt, atp(400))
	// No third running step on t1 to wait for: no guess.
	check(6, "start", p.Places[6].PredictedStartAt, nil)
	check(7, "start", p.Places[7].PredictedStartAt, nil)
	// No good run of the step: nothing predicted.
	check(8, "finish", p.Places[8].PredictedFinishAt, nil)

	// A step past its expected time is predicted to end now, not in the past.
	late := queue.Compute(rows[:1], d, at(1000))
	check(1, "late finish", late.Places[1].PredictedFinishAt, atp(1000))
}

// A request runs when one of its steps runs, is next (numbered in the
// order of its first waiting lease) when one waits for its lease, and
// waits when its steps wait for each other.
func TestRequests(t *testing.T) {
	d := queue.Durations{{RepoID: "repo", Phase: "build", Step: "test"}: 100 * time.Second}
	rows := []queue.Row{
		running(row(1, "a", 10, 1, "test", "RUNNING", 0), 0, "t1"),
		row(2, "a", 10, 2, "report", "QUEUED", 0),
		running(row(3, "a", 11, 1, "test", "RUNNING", 0), 50, "t1"),
		leased(row(4, "c", 30, 1, "test", "LEASED", 30), "t1", "Waiting: no room"),
		leased(row(5, "b", 20, 1, "test", "LEASED", 10), "t1", "Waiting: no room"),
		row(6, "e", 50, 1, "test", "QUEUED", 0),
	}
	rows[5].Step.Detail = ptr("Waiting for \"checkout\" of another worktree")
	sum := queue.Compute(rows, d, at(10)).Requests()
	if g := sum["a"].Group; g != queue.Running {
		t.Errorf("a: %s", g)
	}
	// Its report has no expected time: its end is not known.
	if sum["a"].PredictedFinishAt != nil {
		t.Errorf("a's end: %v", sum["a"].PredictedFinishAt)
	}
	if s := sum["b"]; s.Group != queue.Next || s.Position == nil || *s.Position != 1 || *s.Reason != "build/test: Waiting: no room" {
		t.Errorf("b: %+v", s)
	}
	if s := sum["c"]; s.Group != queue.Next || s.Position == nil || *s.Position != 2 {
		t.Errorf("c: %+v", s)
	}
	if s := sum["e"]; s.Group != queue.Waiting || s.Position != nil || *s.Reason != "build/test: Waiting for \"checkout\" of another worktree" {
		t.Errorf("e: %+v", s)
	}
	if sum["a"].Rank >= sum["b"].Rank || sum["b"].Rank >= sum["c"].Rank || sum["c"].Rank >= sum["e"].Rank {
		t.Errorf("ranks: a %d, b %d, c %d, e %d", sum["a"].Rank, sum["b"].Rank, sum["c"].Rank, sum["e"].Rank)
	}
	// Both of a's tests predicted: it ends with the later one.
	only := queue.Compute([]queue.Row{rows[0], rows[2]}, d, at(10)).Requests()
	if f := only["a"].PredictedFinishAt; f == nil || !f.Equal(at(150)) {
		t.Errorf("a's end with both tests known: %v", f)
	}
}

// A QUEUED step of a request queued behind another says so.
func TestWaitingOfAQueuedRequest(t *testing.T) {
	r := row(1, "a", 10, 0, "checkout", "QUEUED", 0)
	r.RequestState = "QUEUED"
	p := queue.Compute([]queue.Row{r}, nil, at(0))
	if got := *p.Places[1].Reason; got != "Its request is queued behind another request." {
		t.Errorf("reason %q", got)
	}
}

func TestParseFilter(t *testing.T) {
	f, err := queue.ParseFilter("live, failed", " repo ", "csa-rr-1", "20")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.Groups, []queue.Group{queue.Running, queue.Next, queue.Waiting}) || !slices.Equal(f.States, []string{"FAILED"}) ||
		f.Repository != "repo" || f.Request != "csa-rr-1" || f.Limit != 20 {
		t.Errorf("filter %+v", f)
	}
	if f, _ := queue.ParseFilter("", "", "", ""); f.Limit != queue.DefaultLimit || f.Groups != nil || f.States != nil {
		t.Errorf("default filter %+v", f)
	}
	if f, _ := queue.ParseFilter("stopped", "", "", ""); !slices.Equal(f.Groups, []queue.Group{queue.Stopped}) {
		t.Errorf("stopped filter %+v", f)
	}
	for _, bad := range [][2]string{{"BUSY", ""}, {"", "0"}, {"", "501"}, {"", "many"}} {
		if _, err := queue.ParseFilter(bad[0], "", "", bad[1]); !errors.Is(err, queue.ErrFilter) {
			t.Errorf("state %q limit %q: %v", bad[0], bad[1], err)
		}
	}
}

// The waiting steps of a request that does not move by itself are STOPPED
// (qits-3973), with the request's state and detail, after the WAITING
// ones; a step behind one that runs still waits, and so does every step of
// a request that moves.
func TestWithStopped(t *testing.T) {
	rejected := func(r queue.Row) queue.Row {
		r.RequestState, r.RequestDetail = "REJECTED", ptr("An automation failed on abc1234: Golden recordings (maven)")
		return r
	}
	rows := []queue.Row{
		rejected(row(1, "a", 10, 1, "test", "QUEUED", 0)),
		rejected(row(2, "a", 10, 2, "report", "QUEUED", 0)),
		rejected(running(row(3, "a", 20, 0, "bump", "RUNNING", 0), 5, "t1")),
		rejected(row(4, "a", 20, 1, "commit", "QUEUED", 0)),
		row(5, "b", 30, 0, "test", "QUEUED", 10),
	}
	conflicted := row(6, "c", 40, 0, "checkout", "QUEUED", 20)
	conflicted.RequestState = "CONFLICTED"
	rows = append(rows, conflicted)
	p := queue.Compute(rows, nil, at(100)).WithStopped()
	if got, want := ids(p), []int64{3, 4, 5, 1, 2, 6}; !slices.Equal(got, want) {
		t.Fatalf("order %v, want %v", got, want)
	}
	for id, want := range map[int64]queue.Group{1: queue.Stopped, 2: queue.Stopped, 3: queue.Running, 4: queue.Waiting, 5: queue.Waiting, 6: queue.Stopped} {
		if got := p.Places[id].Group; got != want {
			t.Errorf("step %d: %s, want %s", id, got, want)
		}
	}
	if got := *p.Places[2].Reason; got != "The request is REJECTED: An automation failed on abc1234: Golden recordings (maven)" {
		t.Errorf("reason %q", got)
	}
	if got := *p.Places[6].Reason; got != "The request is CONFLICTED." {
		t.Errorf("reason without a detail %q", got)
	}
}

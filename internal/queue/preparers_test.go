package queue_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

type fakePreparers struct {
	got   []system.Preparer
	err   error
	reads int
}

func (f *fakePreparers) Preparers(context.Context) ([]system.Preparer, error) {
	f.reads++
	return f.got, f.err
}

func commandIDs(cs []queue.PreparerCommand) []int64 {
	out := []int64{}
	for _, c := range cs {
		out = append(out, c.StepID)
	}
	return out
}

// Each preparer has what runs and waits on its target, of every project,
// and what finished there last; a step in a request's container, one behind
// another step and one that never ran are no commands of it.
func TestPreparers(t *testing.T) {
	f := &fixture{t: t, pool: testkit.Database(t)}
	a := f.request("a", "p", "r1", "app-one", 1, "FOLDED")
	b := f.request("b", "q", "r2", "app-two", 1, "FOLDED")
	f.job(71, "a", a, "PREPARER")
	f.job(72, "a", a, "CONTAINER")
	f.job(73, "b", b, "PREPARER")
	// The volume of b is on t1: its step that waits names no target yet.
	f.exec(`insert into release_volume (request_id, work_key, state, target_id, volume_name, attempts, due_at, created_at, updated_at)
		values ('b', 'rel-b', 'HELD', 't1', 'rel-b', 0, $1, $1, $1)`, at(0))
	t1, t2 := ptr("t1"), ptr("t2")
	in := func(job int, s stepRow) {
		f.step(s)
		f.exec(`update release_step_run set job_id = $2 where id = $1`, s.id, job)
	}
	in(71, stepRow{id: 1, request: "a", worktree: a, pos: 0, name: "old", state: "SUCCEEDED", started: ptr(0), finished: ptr(10), target: t1})
	in(71, stepRow{id: 2, request: "a", worktree: a, pos: 1, name: "newest", state: "FAILED", started: ptr(20), finished: ptr(90), target: t1, detail: ptr("It exited with 1.")})
	in(71, stepRow{id: 3, request: "a", worktree: a, pos: 2, name: "second", state: "SUCCEEDED", started: ptr(20), finished: ptr(60), target: t1})
	in(72, stepRow{id: 4, request: "a", worktree: a, pos: 3, name: "in the container", state: "SUCCEEDED", started: ptr(90), finished: ptr(99), target: t1})
	in(71, stepRow{id: 5, request: "a", worktree: a, pos: 4, name: "kept", state: "SKIPPED", finished: ptr(100), target: t1})
	in(73, stepRow{id: 6, request: "b", worktree: b, pos: 0, name: "waits", state: "LEASED", detail: ptr("Waiting: the preparer runs 4 commands; this one waits for its turn")})
	in(71, stepRow{id: 7, request: "a", worktree: a, pos: 5, name: "later start", state: "RUNNING", started: ptr(300), target: t1})
	in(73, stepRow{id: 8, request: "b", worktree: b, pos: 1, name: "earlier start", state: "RUNNING", started: ptr(200), target: t1, memory: 320})
	in(71, stepRow{id: 9, request: "a", worktree: a, pos: 6, name: "behind another", state: "QUEUED"})
	in(72, stepRow{id: 10, request: "a", worktree: a, pos: 7, name: "container", state: "RUNNING", started: ptr(300), target: t1})
	in(71, stepRow{id: 11, request: "a", worktree: a, pos: 8, name: "on t2", state: "SUCCEEDED", started: ptr(0), finished: ptr(1), target: t2})
	f.step(stepRow{id: 12, request: "a", worktree: a, pos: 9, name: "older than jobs", state: "SUCCEEDED", started: ptr(400), finished: ptr(401), target: t1})

	sys := &fakePreparers{got: []system.Preparer{
		{LeaseID: "gone", TargetID: "t9", State: "QUEUED", Detail: "the target it is pinned to is gone"},
		{LeaseID: "busy", TargetID: "t1", State: "RUNNING", HeldMB: 640, AskedMB: 960, LimitMB: ptr(640), StartedAt: ptr(at(-100))},
		{LeaseID: "replaced", TargetID: "t1", State: "ENDING"},
		{LeaseID: "idle", TargetID: "t2", State: "RUNNING", LimitMB: ptr(128), StartedAt: ptr(at(-100))},
	}}
	now := at(600)
	r := &queue.Reader{DB: f.pool, Targets: names{"t1": "workstation", "t2": "laptop"}, Preparers: sys, Now: func() time.Time { return now }}
	got, err := r.ReadPreparers(ctx)
	if err != nil || len(got.Preparers) != 4 {
		t.Fatalf("%+v, %v", got, err)
	}
	idle, busy, replaced, gone := got.Preparers[0], got.Preparers[1], got.Preparers[2], got.Preparers[3]
	if idle.LeaseID != "idle" || busy.LeaseID != "busy" || replaced.LeaseID != "replaced" || gone.LeaseID != "gone" {
		t.Fatalf("not by target name, the unnamed last: %+v", got.Preparers)
	}
	if ids := commandIDs(busy.Commands); !slices.Equal(ids, []int64{8, 7, 6}) {
		t.Errorf("the busy preparer's commands %v", ids)
	}
	if c := busy.Commands[0]; c.State.String() != "RUNNING" || c.ProjectSlug == nil || *c.ProjectSlug != "q-slug" || c.Repository != "app-two" || c.RequestQualifiedID != "x-rr-1" ||
		c.Phase != "build" || c.Step != "earlier start" || c.StartedAt == nil || !c.StartedAt.Equal(at(200)) || c.FinishedAt != nil || *c.MemoryMb != 320 {
		t.Errorf("a running command %+v", c)
	}
	if c := busy.Commands[2]; c.State.String() != "WAITING" || c.StartedAt != nil || c.Detail == nil || !strings.Contains(*c.Detail, "waits for its turn") {
		t.Errorf("a waiting command %+v", c)
	}
	if l := busy.LastCommand; l == nil || l.StepID != 2 || l.State.String() != "FAILED" || l.FinishedAt == nil || !l.FinishedAt.Equal(at(90)) || *l.Detail != "It exited with 1." {
		t.Errorf("the busy preparer's last command %+v", l)
	}
	if *busy.TargetName != "workstation" || busy.State != "RUNNING" || busy.MemoryHeldMb != 640 || busy.MemoryAskedMb != 960 || *busy.MemoryLimitMb != 640 || busy.Detail != nil {
		t.Errorf("the busy preparer %+v", busy)
	}
	// The one that goes shows nothing of its successor's.
	if len(replaced.Commands) != 0 || replaced.LastCommand != nil {
		t.Errorf("the replaced preparer %+v", replaced)
	}
	if idle.Commands == nil || len(idle.Commands) != 0 || idle.LastCommand == nil || idle.LastCommand.StepID != 11 {
		t.Errorf("the idle preparer %+v", idle)
	}
	if gone.LeaseID != "gone" || gone.TargetName != nil || gone.LastCommand != nil || *gone.Detail != "the target it is pinned to is gone" {
		t.Errorf("the preparer whose target is gone %+v", gone)
	}
	raw, _ := json.Marshal(got)
	for _, field := range []string{`"spec"`, `"env"`, `"argv"`, `"image"`} {
		if strings.Contains(string(raw), field) {
			t.Errorf("the answer names %s", field)
		}
	}

	// qits-system is asked once in 5 seconds, and what it said before does
	// not stand in for a failed read; a failed one is asked again.
	now = at(604)
	if _, err := r.ReadPreparers(ctx); err != nil || sys.reads != 1 {
		t.Errorf("within 5 s: %d reads, %v", sys.reads, err)
	}
	now, sys.err = at(606), errors.New("qits-system is down")
	if _, err := r.ReadPreparers(ctx); !errors.Is(err, queue.ErrNoPreparers) || sys.reads != 2 {
		t.Errorf("a failed read: %v, %d reads", err, sys.reads)
	}
	sys.err = nil
	if _, err := r.ReadPreparers(ctx); err != nil || sys.reads != 3 {
		t.Errorf("after a failed read: %v, %d reads", err, sys.reads)
	}
	if _, err := (&queue.Reader{DB: f.pool}).ReadPreparers(ctx); !errors.Is(err, queue.ErrNoPreparers) {
		t.Errorf("a reader of no qits-system: %v", err)
	}
}

package queue_test

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The steps of several projects stand in one queue (qits-5892), each with its
// project; what a step waits for and its group are those of its own project's
// list. Two projects with a repository of the same name are not mixed.
func TestStepsOfSeveralProjects(t *testing.T) {
	f := &fixture{t: t, pool: testkit.Database(t)}
	a, b, c := f.request("a", "p", "r1", "app", 1, "FOLDED"), f.request("b", "q", "r2", "app", 1, "FOLDED"), f.request("c", "z", "r3", "app", 1, "FOLDED")
	f.exec(`update release_request set qualified_id = id || '-rr-1', attempt_started_at = $1::timestamptz + number * interval '1 second'`, at(0))
	f.exec(`update release_request set attempt_started_at = $1 where id = 'b'`, at(0))
	f.step(stepRow{id: 1, request: "a", worktree: a, pos: 0, name: "test", state: "SUCCEEDED", started: ptr(0), finished: ptr(100)})
	f.step(stepRow{id: 2, request: "a", worktree: a, pos: 1, name: "test", state: "LEASED", detail: ptr("no room")})
	f.step(stepRow{id: 3, request: "b", worktree: b, pos: 0, name: "test", state: "SUCCEEDED", started: ptr(0), finished: ptr(200)})
	f.step(stepRow{id: 4, request: "b", worktree: b, pos: 1, name: "test", state: "LEASED", detail: ptr("no room")})
	f.step(stepRow{id: 5, request: "b", worktree: b, pos: 2, name: "report", state: "QUEUED"})
	f.step(stepRow{id: 6, request: "c", worktree: c, pos: 0, name: "test", state: "LEASED"})
	r := &queue.Reader{DB: f.pool, Now: func() time.Time { return at(600) }}
	read := func(projects ...string) queue.Answer {
		t.Helper()
		got, err := r.Steps(ctx, projects, queue.Filter{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	position := func(a queue.Answer, id int64) int32 {
		i := slices.IndexFunc(a.Steps, func(s queue.StepView) bool { return s.ID == id })
		if i < 0 || a.Steps[i].Queue.Position == nil {
			t.Fatalf("step %d has no position in %v", id, stepIDs(a))
		}
		return *a.Steps[i].Queue.Position
	}
	// b's run started first, so it is next before a's.
	two := read("p", "q-slug")
	if got := stepIDs(two); !slices.Equal(got, []int64{4, 2, 5, 3, 1}) || position(two, 4) != 1 || position(two, 2) != 2 || two.Counts.Next != 2 {
		t.Fatalf("two projects: %v, %+v", got, two.Counts)
	}
	all := read()
	if len(all.Steps) != 6 || all.Counts.Next != 3 {
		t.Fatalf("all projects: %v, %+v", stepIDs(all), all.Counts)
	}
	for _, s := range all.Steps {
		own := read(map[string]string{"p-slug": "p", "q-slug": "q", "z-slug": "z"}[*s.ProjectSlug])
		i := slices.IndexFunc(own.Steps, func(o queue.StepView) bool { return o.ID == s.ID })
		if i < 0 {
			t.Fatalf("step %d is not in the list of %s", s.ID, *s.ProjectSlug)
		}
		if o := own.Steps[i]; o.Queue.Group != s.Queue.Group || !reflect.DeepEqual(o.Queue.Reason, s.Queue.Reason) || o.RequestQualifiedID != s.RequestQualifiedID {
			t.Errorf("step %d: %+v, in its project's list %+v", s.ID, s, o)
		}
	}
	if one := read("p"); position(one, 2) != 1 || len(one.Steps) != 2 {
		t.Errorf("one project: %v", stepIDs(one))
	}
	// The newest ended ones of all projects together.
	if got, err := r.Steps(ctx, []string{"p", "q"}, queue.Filter{Groups: []queue.Group{queue.Finished}, Limit: 1}); err != nil || !slices.Equal(stepIDs(got), []int64{3}) {
		t.Errorf("the newest ended one: %v %v", stepIDs(got), err)
	}
}

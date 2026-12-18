package queue_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

var ctx = context.Background()

// fixture writes requests and step runs straight into the tables.
type fixture struct {
	t    *testing.T
	pool *db.Pool
	wt   int
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(ctx, sql, args...); err != nil {
		f.t.Fatalf("%v\n%s", err, sql)
	}
}

// request stores a request of project p, repository repo, with one fold
// worktree; it answers the worktree's id.
func (f *fixture) request(id, project, repo, repoName string, number int, state string) int {
	f.exec(`insert into release_request (id, repo_id, project_id, project_slug, repo_name, short_slug, number, qualified_id,
		fold_branch, main_branch, state, created_at, updated_at) values ($1, $2, $3, $4, $5, 'x', $6, $7, $8, 'main', $9, $10, $10)`,
		id, repo, project, project+"-slug", repoName, number, fmt.Sprintf("x-rr-%d", number), fmt.Sprintf("rel/x-rr-%d/fold", number), state, at(0))
	f.wt++
	f.exec(`insert into release_worktree (id, request_id, kind, name, path, branch, generation, planned, state, updated_at)
		values ($1, $2, 'FOLD', $3, '/workspace/fold', $3, 1, 1, 'BUILD', $4)`, f.wt, id, fmt.Sprintf("rel/x-rr-%d/fold", number), at(0))
	return f.wt
}

type stepRow struct {
	id                int64
	request           string
	worktree, pos     int
	name, state       string
	started, finished *int
	target            *string
	memory            int
	detail            *string
}

func (f *fixture) step(s stepRow) {
	var started, finished any
	if s.started != nil {
		started = at(*s.started)
	}
	if s.finished != nil {
		finished = at(*s.finished)
	}
	f.exec(`insert into release_step_run (id, request_id, worktree_id, generation, position, phase, step, owner, sha, digest, state,
		attempt, detail, created_at, started_at, finished_at, updated_at, memory_mb, target_id)
		values ($1, $2, $3, 1, $4, 'build', $5, 'archetype', 'sha', 'digest', $6, 1, $7, $8, $9, $10, $8, $11, $12)`,
		s.id, s.request, s.worktree, s.pos, s.name, s.state, s.detail, at(0), started, finished, s.memory, s.target)
}

type names map[string]string

func (n names) TargetNames(context.Context) (map[string]string, error) { return n, nil }

type noNames struct{}

func (noNames) TargetNames(context.Context) (map[string]string, error) {
	return nil, errors.New("qits-system is down")
}

func stepIDs(a queue.Answer) []int64 {
	var out []int64
	for _, s := range a.Steps {
		out = append(out, s.ID)
	}
	return out
}

// The project's steps come in execution order: the running one, the one
// whose lease waits (its turn came when the step before it ended), the
// one behind it in its pipeline, then the ended ones, newest first. Each
// names its request, repository, target and expected time.
func TestSteps(t *testing.T) {
	f := &fixture{t: t, pool: testkit.Database(t)}
	a := f.request("a", "p", "r1", "app-one", 1, "FOLDED")
	b := f.request("b", "p", "r2", "app-two", 1, "FOLDED")
	other := f.request("o", "q", "r3", "elsewhere", 1, "FOLDED")
	tgt := ptr("t1")
	f.step(stepRow{id: 1, request: "a", worktree: a, pos: 0, name: "test", state: "SUCCEEDED", started: ptr(0), finished: ptr(100), target: tgt})
	f.step(stepRow{id: 2, request: "a", worktree: a, pos: 1, name: "test", state: "SUCCEEDED", started: ptr(100), finished: ptr(400), target: tgt})
	f.step(stepRow{id: 3, request: "a", worktree: a, pos: 2, name: "test", state: "RUNNING", started: ptr(500), target: tgt, memory: 6000})
	f.step(stepRow{id: 4, request: "a", worktree: a, pos: 3, name: "report", state: "QUEUED"})
	f.step(stepRow{id: 5, request: "b", worktree: b, pos: 0, name: "lint", state: "SUCCEEDED", started: ptr(10), finished: ptr(20), target: tgt})
	f.step(stepRow{id: 6, request: "b", worktree: b, pos: 1, name: "test", state: "LEASED", target: tgt, memory: 6000,
		detail: ptr("Waiting: target ws has 4000 of 10000 MB free")})
	f.step(stepRow{id: 7, request: "o", worktree: other, pos: 0, name: "test", state: "RUNNING", started: ptr(0)})
	r := &queue.Reader{DB: f.pool, Targets: names{"t1": "workstation"}, Now: func() time.Time { return at(600) }}

	all, err := r.Steps(ctx, "p", queue.Filter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := stepIDs(all), []int64{3, 6, 4, 2, 1, 5}; !slices.Equal(got, want) {
		t.Fatalf("order %v, want %v", got, want)
	}
	if all.Counts != (queue.Counts{Running: 1, Next: 1, Waiting: 1, Finished: 3}) {
		t.Errorf("counts %+v", all.Counts)
	}
	run, next := all.Steps[0], all.Steps[1]
	if run.Repository != "app-one" || run.RequestQualifiedID != "x-rr-1" || run.TargetName == nil || *run.TargetName != "workstation" ||
		run.MemoryHeldMB != 6000 || *run.DurationSeconds != 100 || *run.ExpectedSeconds != 200 ||
		run.LogPath != "/release/api/repositories/r1/release-requests/a/steps/3/log" {
		t.Errorf("running step %+v", run)
	}
	// The median of 100 s and 300 s, from 500 s: ends at 700 s.
	if f := run.Queue.PredictedFinishAt; f == nil || !f.Equal(at(700)) {
		t.Errorf("running step's end %v", f)
	}
	if next.Queue.Position == nil || *next.Queue.Position != 1 || next.MemoryHeldMB != 0 ||
		*next.Queue.Reason != "Waiting: target ws has 4000 of 10000 MB free" {
		t.Errorf("next step %+v", next)
	}
	// Its repository has no good run of the test: no time is expected.
	if next.ExpectedSeconds != nil || next.Queue.PredictedStartAt == nil || !next.Queue.PredictedStartAt.Equal(at(700)) {
		t.Errorf("next step's times: expected %v, start %v", next.ExpectedSeconds, next.Queue.PredictedStartAt)
	}

	// By the project's slug, a repository's name and the live groups.
	live, err := r.Steps(ctx, "p-slug", queue.Filter{Repository: "app-two", Groups: []string{queue.Running, queue.Next, queue.Waiting}, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got := stepIDs(live); !slices.Equal(got, []int64{6}) {
		t.Errorf("app-two's live steps %v", got)
	}
	// A request's qualified id, its ended steps, at most one.
	ended, err := r.Steps(ctx, "p", queue.Filter{Request: "a", States: []string{"SUCCEEDED"}, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if got := stepIDs(ended); !slices.Equal(got, []int64{2}) {
		t.Errorf("a's newest good step %v", got)
	}

	// One step: a live one keeps its place in the project.
	one, err := r.Step(ctx, "p", 6)
	if err != nil {
		t.Fatal(err)
	}
	if one.Queue.Group != queue.Next || *one.Queue.Position != 1 {
		t.Errorf("one step %+v", one.Queue)
	}
	if done, err := r.Step(ctx, "p", 1); err != nil || done.Queue.Group != queue.Finished || *done.DurationSeconds != 100 {
		t.Errorf("an ended step %+v, %v", done, err)
	}
	if _, err := r.Step(ctx, "p", 7); !errors.Is(err, queue.ErrNoStep) {
		t.Errorf("another project's step: %v", err)
	}

	// A REJECTED request's steps that wait are STOPPED, with its detail:
	// apart in the counts, after the waiting ones, left out of LIVE
	// (qits-3973).
	c := f.request("c", "p", "r1", "app-one", 2, "REJECTED")
	f.exec(`update release_request set detail = 'An automation failed on abc1234: Golden recordings (maven)' where id = 'c'`)
	f.step(stepRow{id: 8, request: "c", worktree: c, pos: 0, name: "test", state: "QUEUED", detail: ptr("the automations gate: Failed")})
	f.step(stepRow{id: 9, request: "c", worktree: c, pos: 1, name: "report", state: "QUEUED"})
	all, err = r.Steps(ctx, "p", queue.Filter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := stepIDs(all), []int64{3, 6, 4, 8, 9, 2, 1, 5}; !slices.Equal(got, want) {
		t.Fatalf("order with a rejected request %v, want %v", got, want)
	}
	if all.Counts != (queue.Counts{Running: 1, Next: 1, Waiting: 1, Stopped: 2, Finished: 3}) {
		t.Errorf("counts with a rejected request %+v", all.Counts)
	}
	if s := all.Steps[4]; s.RequestState != "REJECTED" || s.Queue.Group != queue.Stopped ||
		*s.Queue.Reason != "The request is REJECTED: An automation failed on abc1234: Golden recordings (maven)" {
		t.Errorf("stopped step %+v %+v", s, s.Queue)
	}
	if live, err := r.Steps(ctx, "p", queue.Filter{Groups: []string{queue.Running, queue.Next, queue.Waiting}, Limit: 10}); err != nil ||
		!slices.Equal(stepIDs(live), []int64{3, 6, 4}) {
		t.Errorf("live steps with a rejected request %v, %v", stepIDs(live), err)
	}
	if stopped, err := r.Steps(ctx, "p", queue.Filter{Groups: []string{queue.Stopped}, Limit: 10}); err != nil ||
		!slices.Equal(stepIDs(stopped), []int64{8, 9}) || stopped.Counts != (queue.Counts{Stopped: 2}) {
		t.Errorf("stopped steps %v %+v, %v", stepIDs(stopped), stopped.Counts, err)
	}
	if one, err := r.Step(ctx, "p", 9); err != nil || one.Queue.Group != queue.Stopped {
		t.Errorf("one stopped step %+v, %v", one.Queue, err)
	}

	// A target qits-system does not name is answered by its id alone.
	blind := &queue.Reader{DB: f.pool, Targets: noNames{}, Now: func() time.Time { return at(600) }}
	got, err := blind.Steps(ctx, "p", queue.Filter{Limit: 1})
	if err != nil || got.Steps[0].TargetName != nil || *got.Steps[0].TargetID != "t1" {
		t.Errorf("without names: %+v, %v", got.Steps[0], err)
	}
}

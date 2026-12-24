package checkout_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// A fold has exactly one pipeline (qits-4251): its fold worktree's move,
// two sources', three automations', a replan, the release commit's and the
// release's each append their jobs to it, in the order they were planned,
// each job naming its move. A new fold makes a second pipeline; a
// source moved under it belongs to it.
func TestAFoldHasOnePipeline(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.Open(pool)
	at := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	fold1, fold2 := strings.Repeat("f", 40), strings.Repeat("e", 40)
	if err := q.InsertRequest(ctx, store.InsertRequestParams{ID: "r", RepoID: "repo", ProjectID: "p", ShortSlug: "x", Number: 1,
		QualifiedID: "x-rr-1", FoldBranch: "rel/x-rr-1/fold", MainBranch: "main", State: "FOLDED", CreatedAt: at}); err != nil {
		t.Fatal(err)
	}
	setFold := func(sha string) store.ReleaseRequest {
		t.Helper()
		if _, err := pool.Exec(ctx, `update release_request set merged_sha = $2 where id = $1`, "r", sha); err != nil {
			t.Fatal(err)
		}
		r, err := q.GetRequest(ctx, "r")
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	worktrees := map[string]store.ReleaseWorktree{}
	steps := []dsl.PlanStep{
		{Phase: dsl.Checkout, Name: "checkout", Owner: dsl.OwnerPlatform},
		{Phase: dsl.Dependencies, Name: "fetch", Owner: dsl.OwnerArchetype},
	}
	minute := 0
	// move moves worktree kind/name to sha and plans its jobs.
	move := func(r store.ReleaseRequest, kind, name, sha string) []int64 {
		t.Helper()
		w, ok := worktrees[kind+name]
		if !ok {
			var err error
			if w, err = q.InsertWorktree(ctx, store.InsertWorktreeParams{RequestID: "r", Kind: kind, Name: name,
				Path: "/workspace/" + kind + "/" + name, Branch: name, UpdatedAt: at}); err != nil {
				t.Fatal(err)
			}
		}
		w, err := q.MoveWorktree(ctx, store.MoveWorktreeParams{ID: w.ID, WantedSha: &sha, UpdatedAt: at})
		if err != nil {
			t.Fatal(err)
		}
		worktrees[kind+name] = w
		minute++
		ids, err := checkout.PlanJobs(ctx, q, w, r, steps, at.Add(time.Duration(minute)*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		for i, id := range ids {
			run, err := q.InsertStepRun(ctx, store.InsertStepRunParams{RequestID: "r", WorktreeID: w.ID, Generation: w.Generation,
				Position: int32(i), Phase: string(steps[i].Phase), Step: steps[i].Name, Owner: string(steps[i].Owner), Sha: sha,
				Digest: "d", State: apigen.ReleaseStepStateQueued.String(), CreatedAt: at})
			if err != nil {
				t.Fatal(err)
			}
			if err := q.SetStepJob(ctx, store.SetStepJobParams{ID: run.ID, JobID: &id}); err != nil {
				t.Fatal(err)
			}
		}
		return ids
	}

	r := setFold(fold1)
	move(r, apigen.ReleaseWorktreeKindFold.String(), "fold", fold1)
	move(r, apigen.ReleaseWorktreeKindSource.String(), "a", strings.Repeat("a", 40))
	move(r, apigen.ReleaseWorktreeKindSource.String(), "b", strings.Repeat("b", 40))
	for _, kind := range []string{"cli-tapes", "openapi", "baselines"} {
		move(r, apigen.ReleaseWorktreeKindAutomation.String(), kind, fold1)
	}
	move(r, apigen.ReleaseWorktreeKindFold.String(), "fold", fold1) // a replan
	if _, err := q.InsertRelease(ctx, store.InsertReleaseParams{RequestID: "r", FoldSha: fold1, Mode: "REAL", Stage: "COMMITTING",
		Version: "2026.1221.100000", Tag: "2026.1221.100000", Plan: []byte(`{}`), CreatedAt: at}); err != nil {
		t.Fatal(err)
	}
	move(r, apigen.ReleaseWorktreeKindReleaseCommit.String(), "2026.1221.100000", fold1)
	move(r, apigen.ReleaseWorktreeKindRelease.String(), "2026.1221.100000", strings.Repeat("c", 40)) // the release commit

	pipes, err := (&checkout.Service{DB: pool}).Pipelines(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	if len(pipes) != 1 || pipes[0].FoldSha != fold1 {
		t.Fatalf("pipelines: %+v", pipes)
	}
	var got []string
	for i, j := range pipes[0].Jobs {
		if j.Position != int32(i+1) || len(j.Steps) != 1 || *j.Steps[0].JobID != j.ID || j.WorktreeKind != j.Kind ||
			j.Steps[0].WorktreeID != j.WorktreeID || j.Steps[0].Generation != j.Generation || j.Steps[0].Sha != j.Sha {
			t.Fatalf("job %d: %+v", i, j)
		}
		got = append(got, fmt.Sprintf("%s/%s/%d %s", j.Kind, j.WorktreeName, j.Generation, j.Place))
	}
	var want []string
	for _, m := range []string{"FOLD/fold/1", "SOURCE/a/1", "SOURCE/b/1", "AUTOMATION/cli-tapes/1", "AUTOMATION/openapi/1",
		"AUTOMATION/baselines/1", "FOLD/fold/2", "RELEASE_COMMIT/2026.1221.100000/1", "RELEASE/2026.1221.100000/1"} {
		want = append(want, m+" PREPARER", m+" CONTAINER")
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("jobs\n got %v\nwant %v", got, want)
	}
	attempts := pipes[0].Attempts()
	if len(attempts) != 9 || attempts[0].WorktreeKind.String() != apigen.ReleaseWorktreeKindRelease.String() || attempts[8].WorktreeKind.String() != apigen.ReleaseWorktreeKindFold.String() ||
		attempts[8].ID != pipes[0].Jobs[0].ID || len(attempts[8].Jobs) != 2 || attempts[0].Sha != strings.Repeat("c", 40) {
		t.Fatalf("attempts: %+v", attempts)
	}

	// A new fold: a pipeline of its own; a source moved under it is its.
	r = setFold(fold2)
	move(r, apigen.ReleaseWorktreeKindFold.String(), "fold", fold2)
	move(r, apigen.ReleaseWorktreeKindSource.String(), "a", strings.Repeat("d", 40))
	pipes, err = (&checkout.Service{DB: pool}).Pipelines(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	if len(pipes) != 2 || pipes[0].FoldSha != fold2 || len(pipes[0].Jobs) != 4 ||
		pipes[1].FoldSha != fold1 || len(pipes[1].Jobs) != 18 {
		t.Fatalf("pipelines: %+v", pipes)
	}
	if j := pipes[0].Jobs[2]; j.Kind.String() != apigen.ReleaseWorktreeKindSource.String() || j.Position != 3 || j.Generation != 2 {
		t.Fatalf("the source's job under the new fold: %+v", j)
	}
}

// A move whose planning failed has no job, and is still one of its fold's
// attempts, with none (GET builds, qits-4251): a source whose branch no
// step takes, and a fold whose release.yml does not compose.
func TestAMoveWhosePlanFailsIsAnAttemptWithoutJobs(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	unsafe := "ticket/$(touch x)"
	head := f.repo.Commit("ticket/qits-1", "a.go", "1\n")
	r := f.open(requests.Pending, unsafe)
	good := f.fold(r, requests.Folded, nil)
	if err := f.q.SetSourceHead(f.ctx, store.SetSourceHeadParams{RequestID: r.ID, Branch: unsafe, HeadSha: &head}); err != nil {
		t.Fatal(err)
	}
	f.until("the fold is built", f.foldIs(r.ID, checkout.Ready))
	bad := f.fold(r, requests.Folded, map[string]string{".config/qits/release.yml": "archetype: no-such-kind\n"})
	f.until("the plan fails", f.foldIs(r.ID, checkout.Failed))

	pipes := f.pipelines(r.ID)
	if len(pipes) != 2 || pipes[0].FoldSha != bad || len(pipes[0].Jobs) != 0 || pipes[1].FoldSha != good {
		t.Fatalf("pipelines: %+v", pipes)
	}
	failed := pipes[0].Attempts()
	w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String())
	if len(failed) != 1 {
		t.Fatalf("attempts: %+v", failed)
	}
	if a := failed[0]; a.ID == 0 || a.WorktreeID != w.ID || a.WorktreeKind.String() != apigen.ReleaseWorktreeKindFold.String() || a.WorktreeName != w.Name || a.WorktreeLabel != w.Name ||
		a.Generation != 2 || a.Sha != bad || a.CreatedAt.IsZero() {
		t.Fatalf("attempt: %+v", a)
	}
	if raw, _ := json.Marshal(failed); !strings.Contains(string(raw), `"jobs":[]`) {
		t.Fatalf("%s", raw)
	}

	// Among moves with jobs it stands where it was planned: the fold's
	// worktree is planned first, then the source's.
	attempts := pipes[1].Attempts()
	if len(attempts) != 2 || attempts[0].WorktreeKind.String() != apigen.ReleaseWorktreeKindSource.String() || attempts[0].WorktreeName != unsafe || len(attempts[0].Jobs) != 0 ||
		attempts[1].WorktreeKind.String() != apigen.ReleaseWorktreeKindFold.String() || len(attempts[1].Jobs) == 0 || attempts[1].ID != pipes[1].Jobs[0].ID || attempts[0].ID <= attempts[1].ID {
		t.Fatalf("attempts: %+v", attempts)
	}
	// The pipeline's own answer names jobs alone.
	if raw, _ := json.Marshal(pipes[1]); strings.Contains(string(raw), "jobless") || strings.Contains(string(raw), "touch") {
		t.Fatalf("%s", raw)
	}
}

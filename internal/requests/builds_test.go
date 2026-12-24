package requests_test

import (
	"context"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// A request that folds again after its release FAILED shows the new fold
// alone (qits-3929): PUBLISH is PENDING, not the earlier fold's FAILED,
// with no release, version or retry of it; QA is timed by the current
// attempt of the fold's build. GET …/builds keeps the earlier fold, newest
// first, each fold with its release and build attempts.
func TestARefoldedRequestShowsItsCurrentFold(t *testing.T) {
	env, s, gh := releasing(t)
	s.Releaser = &releaser{}
	v := toReady(t, s, gh)
	gh.Push(repo, "main") // main moved since the fold: the release fails
	pass(t, s)
	failed := get(t, s, v.ID)
	if failed.State != requests.Failed || failed.Release == nil || failed.Release.Stage != requests.StageFailed || !failed.Retryable {
		t.Fatalf("%s %+v", failed.State, failed.Release)
	}
	if p := phaseOf(t, failed, requests.PhasePublish); p == nil || p.State != requests.PipelineFailed {
		t.Fatalf("the failed fold's PUBLISH: %+v", p)
	}
	oldSha := *failed.MergedSha

	if err := s.OweFold(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Fold(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	got := get(t, s, v.ID)
	if got.MergedSha == nil || *got.MergedSha == oldSha || got.State != requests.Folded {
		t.Fatalf("not folded again: %s %v", got.State, got.MergedSha)
	}
	newSha := *got.MergedSha
	if got.Release != nil || got.Version != nil || got.Retryable || got.ReleasedSha != nil {
		t.Fatalf("the earlier fold's release leaks into the view: %+v %v %v", got.Release, got.Version, got.Retryable)
	}
	if p := phaseOf(t, got, requests.PhasePublish); p == nil || p.State != requests.PipelinePending || p.StartedAt != nil || p.FinishedAt != nil {
		t.Fatalf("the new fold's PUBLISH: %+v", p)
	}
	if p := phaseOf(t, got, requests.PhaseQA); p == nil || p.State != requests.PipelinePending {
		t.Fatalf("the new fold's QA: %+v", p)
	}
	// The listing is the same view.
	list, err := s.List(ctx, repo, "")
	if err != nil || len(list) != 1 {
		t.Fatalf("list: %v %d", err, len(list))
	}
	if p := phaseOf(t, list[0], requests.PhasePublish); p == nil || p.State != requests.PipelinePending {
		t.Fatalf("the listing's PUBLISH: %+v", p)
	}

	// The fold's build ran twice (a rerun moved its worktree): QA is timed
	// by the second attempt, not the first nor the request's creation.
	q := store.Open(env.Deps.DB)
	w, err := q.InsertWorktree(ctx, store.InsertWorktreeParams{
		RequestID: v.ID, Kind: "FOLD", Name: got.BackingBranch, Path: "fold", Branch: got.BackingBranch, UpdatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	step := func(gen int64, sha, state string, started time.Time, finished *time.Time) {
		t.Helper()
		run, err := q.InsertStepRun(ctx, store.InsertStepRunParams{
			RequestID: v.ID, WorktreeID: w.ID, Generation: gen, Position: 0, Phase: "build", Step: "go test",
			Owner: "archetype", Sha: sha, Digest: "d", State: state, CreatedAt: started,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.Deps.DB.Exec(ctx, `update release_step_run set started_at = $2, finished_at = $3 where id = $1`, run.ID, started, finished); err != nil {
			t.Fatal(err)
		}
	}
	firstEnd := t0.Add(5 * time.Minute)
	step(1, oldSha, "SUCCEEDED", t0.Add(-time.Hour), &firstEnd)
	step(2, newSha, "SUPERSEDED", t0, &firstEnd)
	step(3, newSha, "RUNNING", t0.Add(10*time.Minute), nil)
	verdict(t, s, got, requests.VerdictRunning, "")
	got = get(t, s, v.ID)
	qa := phaseOf(t, got, requests.PhaseQA)
	if qa == nil || qa.State != requests.PipelineRunning || qa.StartedAt == nil || written(qa.StartedAt) != "2026-12-14T10:10:00Z" || qa.FinishedAt != nil {
		t.Fatalf("QA of the current attempt: %+v", qa)
	}

	// The history: the current fold first, then the failed one, each with
	// its pipeline (qits-4251) and the pipeline's build attempts. A
	// pipeline of a fold the request keeps no record of is a fold of its
	// own, the last.
	type attempt = apigen.ReleaseCheckoutPipelineDto
	pipeline := func(fold string, attempts ...attempt) requests.FoldPipeline {
		return requests.FoldPipeline{Pipeline: apigen.ReleaseFoldPipelineDto{FoldSha: fold}, Attempts: attempts}
	}
	stray := "feedfacefeedfacefeedfacefeedfacefeedface"
	pipes := []requests.FoldPipeline{
		pipeline(stray, attempt{Sha: stray}),
		pipeline(newSha, attempt{Sha: newSha}, attempt{Sha: "cafecafe"}),
		pipeline(oldSha, attempt{Sha: oldSha}),
	}
	b, err := s.Builds(ctx, repo, v.QualifiedID, func(context.Context, string) ([]requests.FoldPipeline, error) { return pipes, nil })
	if err != nil {
		t.Fatal(err)
	}
	if b.CurrentFoldSha == nil || *b.CurrentFoldSha != newSha || len(b.Folds) != 3 {
		t.Fatalf("%v %+v", b.CurrentFoldSha, b.Folds)
	}
	cur, old := b.Folds[0], b.Folds[1]
	if cur.FoldSha != newSha || !cur.Current || cur.Release != nil || cur.FoldedAt == nil || cur.Pipeline == nil || cur.Pipeline.FoldSha != newSha ||
		len(cur.Pipelines) != 2 || cur.Pipelines[0].Sha != newSha || cur.Pipelines[1].Sha != "cafecafe" {
		t.Fatalf("the current fold: %+v", cur)
	}
	if f := b.Folds[2]; f.FoldSha != stray || f.Current || f.Pipeline == nil || len(f.Pipelines) != 1 || f.FoldedAt != nil {
		t.Fatalf("the stray fold: %+v", f)
	}
	if len(cur.Phases) != 2 || cur.Phases[0].State != requests.PipelineRunning || cur.Phases[1].State != requests.PipelinePending {
		t.Fatalf("the current fold's phases: %+v", cur.Phases)
	}
	if old.FoldSha != oldSha || old.Current || old.Release == nil || old.Release.Stage != requests.StageFailed || old.FoldedAt == nil ||
		old.BuildVerdict == nil || old.BuildVerdict.State != requests.VerdictGreen || old.Pipeline == nil || len(old.Pipelines) != 1 || old.Pipelines[0].Sha != oldSha {
		t.Fatalf("the earlier fold: %+v", old)
	}
	if len(old.Phases) != 2 || old.Phases[0].State != requests.PipelineSuccess || old.Phases[1].State != requests.PipelineFailed {
		t.Fatalf("the earlier fold's phases: %+v", old.Phases)
	}
}

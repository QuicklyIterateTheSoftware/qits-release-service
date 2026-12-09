package checkout

import (
	"context"
	"fmt"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The places a step runs in (qits-3601).
const (
	// PlacePreparer is the target's standing preparer: system logic, which
	// may hold a platform credential and runs no repository code.
	PlacePreparer = "PREPARER"
	// PlaceContainer is the request's own container: every step that runs
	// repository code. No platform credential enters it.
	PlaceContainer = "CONTAINER"
)

// placeOf says where a step runs. The platform's steps run in the
// preparer, but for an automation's run step, which runs the repository's
// tools. An archetype's dependency step that runs no repository code
// (preparer: true) runs there too. Everything else, a repository's own
// checkout steps included, runs in the request's container.
func placeOf(step dsl.PlanStep) string {
	if step.Owner == dsl.OwnerArchetype && step.Phase == dsl.Dependencies && step.Preparer {
		return PlacePreparer
	}
	if step.Owner != dsl.OwnerPlatform {
		return PlaceContainer
	}
	if kind, publish := automations.KindOfStep(step.Name); step.Phase == dsl.Automation && kind != "" && !publish {
		return PlaceContainer
	}
	return PlacePreparer
}

// planJobs makes the pipeline of w's move and its jobs: each run of
// consecutive steps in one place is a job, named after its first step's
// phase and its place. It answers each step's job id.
func planJobs(ctx context.Context, q *store.Queries, w store.ReleaseWorktree, steps []dsl.PlanStep, at time.Time) ([]int64, error) {
	p, err := q.EnsurePipeline(ctx, store.EnsurePipelineParams{RequestID: w.RequestID, WorktreeID: w.ID,
		Generation: w.Generation, Sha: *w.WantedSha, CreatedAt: at})
	if err != nil {
		return nil, err
	}
	ids := make([]int64, len(steps))
	var job store.ReleaseJob
	for i, step := range steps {
		place := placeOf(step)
		if i == 0 || place != job.Place {
			name := fmt.Sprintf("%s in the %s", step.Phase, map[string]string{PlacePreparer: "preparer", PlaceContainer: "container"}[place])
			if job, err = q.InsertJob(ctx, store.InsertJobParams{PipelineID: p.ID, Position: job.Position + 1, Name: name, Place: place}); err != nil {
				return nil, err
			}
		}
		ids[i] = job.ID
	}
	return ids, nil
}

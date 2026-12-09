package checkout

import (
	"context"
	"fmt"
	"slices"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The places a step runs in (qits-3601).
const (
	// PlacePreparer is the target's standing preparer: the preparation of
	// every request on the target. Checkout, submodules, the platform's
	// checks and fetches, and every dependency step run there, so a
	// request's container starts with its code and dependencies on the
	// volume.
	PlacePreparer = "PREPARER"
	// PlaceContainer is the request's own container: every step after the
	// preparation (build, test, the reports, publish, automations).
	PlaceContainer = "CONTAINER"
)

// placeOf says where a step runs (owner ruling 2026-12-09: preparation
// belongs to the preparer, all of it; repository code is trusted). A
// checkout or dependency step runs in the preparer, whoever owns it; every
// other step in the request's container, so a fold is two jobs: its
// preparation, then the rest.
func placeOf(step dsl.PlanStep) string {
	if step.Phase == dsl.Checkout || step.Phase == dsl.Dependencies {
		return PlacePreparer
	}
	return PlaceContainer
}

// cliVersion is the qits CLI a plan's steps use when the settings pin no
// version: the newest release the registry names, read once per plan. Nil
// when no step needs the CLI, no package is set, or a version is pinned.
// A registry that does not answer, or names no release, leaves the plan
// waiting.
func (s *Service) cliVersion(ctx context.Context, steps []dsl.PlanStep) (*string, error) {
	if s.CLIReleases == nil || s.Platform.CLIPackage == "" || s.Platform.CLIVersion != "" ||
		!slices.ContainsFunc(steps, func(st dsl.PlanStep) bool { return st.Name == dsl.CliStepName || st.QitsCli }) {
		return nil, nil
	}
	v, err := s.CLIReleases.Latest(ctx, s.Platform.CLIPackage)
	if err != nil {
		return nil, err
	}
	if !versionRule.MatchString(v) {
		return nil, fmt.Errorf("the newest %s, %q, holds more than letters, digits, '.', '_' and '-'", s.Platform.CLIPackage, v)
	}
	return &v, nil
}

// cliOf is the qits CLI version run's pipeline recorded; "" when none.
func (s *Service) cliOf(ctx context.Context, run store.ReleaseStepRun) (string, error) {
	if run.JobID == nil {
		return "", nil
	}
	q := s.queries()
	job, err := q.GetJob(ctx, *run.JobID)
	if err != nil {
		return "", err
	}
	p, err := q.GetPipeline(ctx, job.PipelineID)
	if err != nil || p.CliVersion == nil {
		return "", err
	}
	return *p.CliVersion, nil
}

// planJobs makes the pipeline of w's move and its jobs: each run of
// consecutive steps in one place is a job, named after its first step's
// phase and its place. It answers each step's job id.
func planJobs(ctx context.Context, q *store.Queries, w store.ReleaseWorktree, steps []dsl.PlanStep, cli *string, at time.Time) ([]int64, error) {
	p, err := q.EnsurePipeline(ctx, store.EnsurePipelineParams{RequestID: w.RequestID, WorktreeID: w.ID,
		Generation: w.Generation, Sha: *w.WantedSha, CreatedAt: at, CliVersion: cli})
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

package checkout

import (
	"context"
	"fmt"
	"slices"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The places a step runs in (qits-3601).
const (
	// PlacePreparer is the target's standing preparer: the preparation of
	// every request on the target. Checkout, submodules, the platform's
	// checks, fetches and dependency steps, and each automation's publish
	// run there: every step that writes the request's git store, and only
	// platform code (qits-3510).
	PlacePreparer = "PREPARER"
	// PlaceContainer is the request's own container: the repository's
	// dependency steps and every step after the preparation (build, test,
	// the reports, publish, automations). It mounts the git store
	// read-only.
	PlaceContainer = "CONTAINER"
)

// placeOf says where a step runs (owner ruling 2026-12-09: preparation
// belongs to the preparer; qits-3510: the preparer runs platform code
// alone, and the request's container never writes the git store).
func placeOf(step dsl.PlanStep) string {
	return placeOfStep(string(step.Phase), step.Name, string(step.Owner))
}

// placeOfStep is placeOf of a step by its phase, name and owner, as the
// store keeps them:
//   - a checkout step runs in the preparer, whoever owns it: it writes the
//     store;
//   - a dependency step runs in the preparer when it is the platform's
//     (the deployed pacts, the qits CLI), and in the request's container
//     when it is the repository's own (pnpm install, go mod download):
//     repository code never runs in the preparer;
//   - an automation's publish step runs in the preparer: it fetches the
//     fold into the store, builds its commit there and keeps the ref it
//     pushed, so it is the one step after the preparation that writes the
//     store;
//   - the publish phase's platform steps that hold a credential run in the
//     preparer (qits-4249, owner decision (a) on qits-3601: a request's
//     container holds no platform credential): publish artifacts and fetch
//     baselines (a token), and sign apk (the platform's Android key). They
//     read the repository's output on the volume as data, through no link
//     out of the request's own directory;
//   - every other step runs in the request's container.
func placeOfStep(phase, name, owner string) string {
	switch phase {
	case string(dsl.Checkout):
		return PlacePreparer
	case string(dsl.Dependencies):
		if owner == string(dsl.OwnerPlatform) {
			return PlacePreparer
		}
	case string(dsl.Automation):
		if _, publish := automations.KindOfStep(name); publish && owner == string(dsl.OwnerPlatform) {
			return PlacePreparer
		}
	case string(dsl.Publish):
		if owner == string(dsl.OwnerPlatform) && credentialStep(name) {
			return PlacePreparer
		}
	}
	return PlaceContainer
}

// credentialStep says whether the publish phase's platform step name holds
// a platform credential: a token or the signing key (qits-4249).
func credentialStep(name string) bool {
	return name == dsl.PublishArtifactsStep || name == dsl.FetchBaselinesStep || name == dsl.SignApkStep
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

package checkout

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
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
	// platform code (qits-3510). So do the build's two checks of what the
	// fold declares (preparerChecks).
	PlacePreparer = "PREPARER"
	// PlaceContainer is the request's own container: the repository's
	// dependency steps and every step after the preparation (build, test,
	// the reports, publish, automations), but for the steps placeOfStep
	// names. It mounts the git store read-only.
	PlaceContainer = "CONTAINER"
)

// placeOf says where a step is planned to run (owner ruling 2026-12-09:
// preparation belongs to the preparer; qits-3510: the preparer runs
// platform code alone, and the request's container never writes the git
// store). planJobs stores the answer with the step's job, and from then on
// only the stored place counts (places, qits-4252): a step planned by one
// binary starts and is looked for in the same place by the next one,
// whatever its own rule says.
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
//   - the build phase's preparerChecks run in the preparer (qits-4252):
//     what a dependency step left running in the request's container is
//     the same user there, and could write a check's log and exit code;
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
	case string(dsl.Build):
		if owner == string(dsl.OwnerPlatform) && slices.Contains(preparerChecks, name) {
			return PlacePreparer
		}
	case string(dsl.Publish):
		if owner == string(dsl.OwnerPlatform) && credentialStep(name) {
			return PlacePreparer
		}
	}
	return PlaceContainer
}

// preparerChecks are the build phase's platform checks that run in the
// preparer (qits-4252). Each reads a few small files the repository
// commits, writes nothing and gets no token. `submit reports` is not one
// (owner's answer, qits-4365): it parses the large files the build wrote,
// and a wait for the preparer would delay every green verdict. The other
// build checks run beside what they check.
var preparerChecks = []string{dsl.ConsistencyStep, dsl.PactParityStep}

// credentialStep says whether the publish phase's platform step name holds
// a platform credential: a token or the signing key (qits-4249).
func credentialStep(name string) bool {
	return name == dsl.PublishArtifactsStep || name == dsl.FetchBaselinesStep || name == dsl.SignApkStep
}

// credentialed says whether a step is handed a platform credential: a token
// of its own (getsToken) or the signing key (declaresSecrets).
func credentialed(step dsl.PlanStep) bool { return getsToken(step) || declaresSecrets(step) }

// storedStep is a stored step run as the plan's step of its phase, name and
// owner, all that says which credential it is handed.
func storedStep(run store.ReleaseStepRun) dsl.PlanStep {
	s := dsl.PlanStep{Phase: dsl.Phase(run.Phase), Name: run.Step, Owner: dsl.Owner(run.Owner)}
	if dsl.IsSubmoduleStep(s) {
		s.Repository = run.Step // it names one, which the store does not keep
	}
	return s
}

// places are the stored places of jobs, by job id (placesOf).
type places map[int64]string

// placesOf reads where the jobs of runs run.
func placesOf(ctx context.Context, q *store.Queries, runs ...store.ReleaseStepRun) (places, error) {
	var ids []int64
	for _, run := range runs {
		if run.JobID != nil && !slices.Contains(ids, *run.JobID) {
			ids = append(ids, *run.JobID)
		}
	}
	out := places{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.ListJobPlaces(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.ID] = r.Place
	}
	if len(out) != len(ids) {
		return nil, fmt.Errorf("%d of the %d jobs %v are not stored, so where their steps run is unknown", len(ids)-len(out), len(ids), ids)
	}
	return out, nil
}

// of is where run's command starts, and where it is looked for: the place
// its job was planned in, whatever placeOf says today (qits-4252). So the
// rule may change while requests are in flight: a step keeps its place
// through a deploy, and both replicas of a rolling one agree on it.
//
// Two exceptions. A step that is handed a platform credential runs in the
// preparer whatever its job says: a request's container holds none
// (qits-4249). A step of no job, older than the pipelines, runs in the
// request's container.
func (p places) of(run store.ReleaseStepRun) string {
	switch {
	case credentialed(storedStep(run)):
		return PlacePreparer
	case run.JobID == nil:
		return PlaceContainer
	}
	return p[*run.JobID]
}

// cliVersion is the qits CLI a plan's steps use when the settings pin no
// version: the newest release the registry names, read once per plan. Nil
// when no step needs the CLI, no package is set, or a version is pinned.
// A registry that does not answer, or names no release, leaves the plan
// waiting. The deployed pacts' step counts as one: it falls back on the CLI
// (qits-4715).
func (s *Service) cliVersion(ctx context.Context, steps []dsl.PlanStep) (*string, error) {
	if s.CLIReleases == nil || s.Platform.CLIPackage == "" || s.Platform.CLIVersion != "" ||
		!slices.ContainsFunc(steps, func(st dsl.PlanStep) bool { return st.Name == dsl.CliStepName || st.Name == dsl.DeployedPactsStep || st.QitsCli }) {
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

// foldCliVersion is cliVersion for a move of fold: the version the fold's
// pipeline already recorded, else the registry's newest. Every job of a
// fold's pipeline uses the one CLI recorded with it (qits-4251), so a
// later move of the fold asks the registry nothing.
func (s *Service) foldCliVersion(ctx context.Context, requestID, fold string, steps []dsl.PlanStep) (*string, error) {
	p, err := s.queries().GetPipelineOfFold(ctx, store.GetPipelineOfFoldParams{RequestID: requestID, FoldSha: fold})
	if err == nil && p.CliVersion != nil {
		return p.CliVersion, nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	return s.cliVersion(ctx, steps)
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

// foldOf is the fold commit w's newest move belongs to (qits-4251): the
// key of the one pipeline every move of that fold adds its jobs to.
//   - a fold's or an automation's move: its commit, always the fold commit;
//   - a release commit's or a release's move: the fold of the release the
//     worktree names (its version), else of the release whose commit it
//     runs at;
//   - a source's move: the request's fold when the move is planned.
//
// What names no fold falls back to the request's fold, else the move's own
// commit.
func foldOf(ctx context.Context, q *store.Queries, w store.ReleaseWorktree, r store.ReleaseRequest) (string, error) {
	switch w.Kind {
	case KindFold, KindAutomation:
		return *w.WantedSha, nil
	case KindReleaseCommit, KindRelease:
		rels, err := q.ListReleasesOfRequest(ctx, w.RequestID)
		if err != nil {
			return "", err
		}
		for _, rel := range rels {
			if rel.Version == w.Name {
				return rel.FoldSha, nil
			}
		}
		for _, rel := range rels {
			if rel.FoldSha == *w.WantedSha || text(rel.ReleaseSha) == *w.WantedSha || text(rel.TaggingSha) == *w.WantedSha {
				return rel.FoldSha, nil
			}
		}
	}
	if r.MergedSha != nil {
		return *r.MergedSha, nil
	}
	return *w.WantedSha, nil
}

// planJobs adds the jobs of w's move to the pipeline of its fold, made on
// the fold's first move: each run of consecutive steps in one place is a
// job, named after its first step's phase and its place, and records the
// move (its worktree, generation, commit and kind). The jobs are appended
// after the pipeline's last one; a move never makes a pipeline of its own.
// A move without steps, as one whose plan does not compose, has no job and
// is recorded by itself, so its attempt is still read (Attempts). It
// answers each step's job id.
func planJobs(ctx context.Context, q *store.Queries, w store.ReleaseWorktree, fold string, steps []dsl.PlanStep, cli *string, at time.Time) ([]int64, error) {
	p, err := q.EnsurePipeline(ctx, store.EnsurePipelineParams{RequestID: w.RequestID, FoldSha: fold, CreatedAt: at, CliVersion: cli})
	if err != nil {
		return nil, err
	}
	if len(steps) == 0 {
		return nil, q.InsertJoblessMove(ctx, store.InsertJoblessMoveParams{PipelineID: p.ID, WorktreeID: w.ID,
			Generation: w.Generation, Sha: *w.WantedSha, CreatedAt: at})
	}
	last, err := q.LastJobPosition(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, len(steps))
	var job store.ReleaseJob
	for i, step := range steps {
		place := placeOf(step)
		if i == 0 || place != job.Place {
			name := fmt.Sprintf("%s in the %s", step.Phase, map[string]string{PlacePreparer: "preparer", PlaceContainer: "container"}[place])
			last++
			if job, err = q.InsertJob(ctx, store.InsertJobParams{PipelineID: p.ID, Position: last, Name: name, Place: place,
				WorktreeID: w.ID, Generation: w.Generation, Sha: *w.WantedSha, Kind: w.Kind, CreatedAt: at}); err != nil {
				return nil, err
			}
		}
		ids[i] = job.ID
	}
	return ids, nil
}

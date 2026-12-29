package requests

import (
	"cmp"
	"context"
	"slices"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// FoldPipeline is the pipeline of one fold as the standing checkout answers
// it, and its build attempts, newest first.
type FoldPipeline struct {
	Pipeline apigen.ReleaseFoldPipelineDto
	Attempts []apigen.ReleaseCheckoutPipelineDto
}

// Builds answers request ref's history by fold (qits-3929): every commit the
// request folded onto, newest first, each with its build verdict, its release
// (one per fold; its attempts count the tries), its phases as they ended for
// that fold, its pipeline and its build attempts. The request's own view shows
// the current fold alone; this is where the earlier ones stay readable.
// pipelines answers the request's pipelines, one per fold.
func (s *Service) Builds(ctx context.Context, repoID, ref string, pipelines func(ctx context.Context, requestID string) ([]FoldPipeline, error)) (apigen.ReleaseRequestBuildsDto, error) {
	q := s.queries()
	r, err := resolve(ctx, q, repoID, ref)
	if err != nil {
		return apigen.ReleaseRequestBuildsDto{}, err
	}
	views, err := s.render(ctx, q, []store.ReleaseRequest{r}, false, nil)
	if err != nil {
		return apigen.ReleaseRequestBuildsDto{}, err
	}
	current := views[0]
	landed, err := q.ListLandedFolds(ctx, r.ID)
	if err != nil {
		return apigen.ReleaseRequestBuildsDto{}, err
	}
	releases, err := q.ListReleasesOfRequest(ctx, r.ID)
	if err != nil {
		return apigen.ReleaseRequestBuildsDto{}, err
	}
	verdicts, err := q.ListVerdictsOfRequest(ctx, r.ID)
	if err != nil {
		return apigen.ReleaseRequestBuildsDto{}, err
	}
	pipes, err := pipelines(ctx, r.ID)
	if err != nil {
		return apigen.ReleaseRequestBuildsDto{}, err
	}
	stored, err := q.ListStepRuns(ctx, r.ID)
	if err != nil {
		return apigen.ReleaseRequestBuildsDto{}, err
	}
	runs := make([]phaseRun, 0, len(stored))
	for _, run := range stored {
		runs = append(runs, phaseRunOf(run))
	}

	type fold struct {
		sha      string
		landed   *time.Time // the newest landing
		release  *store.ReleaseRelease
		verdict  *store.ReleaseBuildVerdict
		pipeline *FoldPipeline
	}
	bySha := map[string]*fold{}
	var folds []*fold
	of := func(sha string) *fold {
		if f, ok := bySha[sha]; ok {
			return f
		}
		f := &fold{sha: sha}
		bySha[sha] = f
		folds = append(folds, f)
		return f
	}
	if r.MergedSha != nil {
		of(*r.MergedSha)
	}
	for _, l := range landed { // newest first
		f := of(*l.Sha)
		at := l.FinishedAt
		if f.landed == nil {
			f.landed = &at
		}
	}
	for i := range releases {
		rel := &releases[i]
		of(rel.FoldSha).release = rel
	}
	for i := range verdicts {
		if f, ok := bySha[verdicts[i].Sha]; ok {
			f.verdict = &verdicts[i]
		}
	}
	// The order: the current fold first, then the others by their newest
	// landing (a fold whose record is gone by its release or verdict).
	when := func(f *fold) time.Time {
		switch {
		case f.landed != nil:
			return *f.landed
		case f.release != nil:
			return f.release.CreatedAt
		case f.verdict != nil:
			return f.verdict.CreatedAt
		}
		return time.Time{}
	}
	slices.SortStableFunc(folds, func(a, b *fold) int {
		if r.MergedSha != nil && (a.sha == *r.MergedSha) != (b.sha == *r.MergedSha) {
			if a.sha == *r.MergedSha {
				return -1
			}
			return 1
		}
		return cmp.Or(when(b).Compare(when(a)), cmp.Compare(a.sha, b.sha))
	})
	for i := range pipes {
		// A pipeline names its fold (qits-4251); one of a fold the request
		// keeps no other record of is a fold of its own, the oldest.
		of(pipes[i].Pipeline.FoldSha).pipeline = &pipes[i]
	}

	out := apigen.ReleaseRequestBuildsDto{CurrentFoldSha: r.MergedSha, Folds: make([]apigen.ReleaseFoldBuildDto, 0, len(folds))}
	for _, f := range folds {
		fb := apigen.ReleaseFoldBuildDto{FoldSha: f.sha, FoldedAt: instantOf(f.landed), Phases: []PhaseView{}, Pipelines: []apigen.ReleaseCheckoutPipelineDto{}, Current: false, BuildVerdict: nil, Release: nil, Pipeline: nil}
		if f.pipeline != nil {
			fb.Pipeline = &f.pipeline.Pipeline
			if f.pipeline.Attempts != nil {
				fb.Pipelines = f.pipeline.Attempts
			}
		}
		if f.verdict != nil {
			fb.BuildVerdict = verdictViewOf(*f.verdict)
		}
		if f.release != nil {
			fb.Release = releaseViewOf(*f.release)
		}
		if r.MergedSha != nil && f.sha == *r.MergedSha {
			fb.Current = true
			if current.Pipeline != nil {
				fb.Phases = current.Pipeline.Phases
			}
		} else {
			fb.Phases = earlierPhases(r, f.sha, fb.BuildVerdict, f.release, runs)
		}
		out.Folds = append(out.Folds, fb)
	}
	return out, nil
}

func verdictViewOf(v store.ReleaseBuildVerdict) *VerdictView {
	return &VerdictView{Sha: v.Sha, State: v.State, Reason: v.Reason, StepRunID: v.StepRunID, Detail: v.Detail,
		Failures: []apigen.ReleaseStepFailureDto{}, UpdatedAt: events.Raw(v.UpdatedAt)}
}

// earlierPhases are the phases of an earlier fold as they ended: the
// request's phases computed at that fold, with what never ran SKIPPED and
// what was cut short CANCELLED.
func earlierPhases(r store.ReleaseRequest, sha string, verdict *VerdictView, rel *store.ReleaseRelease, runs []phaseRun) []PhaseView {
	at := r
	at.MergedSha = &sha
	qa := qaPhase(at, &View{BuildVerdict: verdict, QualityGates: []QualityGateView{}}, runs)
	if verdict != nil && verdict.State == VerdictSuperseded {
		qa.State, qa.Detail = PipelineCancelled, verdict.Detail
	}
	pub, _ := publishPhaseAndGate(rel, runs)
	phases := []PhaseView{qa, pub}
	if rel != nil && hasDeployment(*rel) {
		phases = append(phases, deployPhaseFromRelease(*rel))
	}
	superseded := "A later fold superseded this one before the phase ran."
	for i := range phases {
		switch phases[i].State {
		case PipelinePending, PipelineBlocked:
			phases[i].State = PipelineSkipped
			if phases[i].Detail == nil {
				phases[i].Detail = &superseded
			}
		case PipelineRunning:
			phases[i].State = PipelineCancelled
		}
	}
	return phases
}

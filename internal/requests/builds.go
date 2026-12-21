package requests

import (
	"cmp"
	"context"
	"slices"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// Builds is a request's history by fold (qits-3929): every commit the
// request folded onto, newest first, each with its build verdict, its
// release (one per fold; its attempts count the tries), its phases as they
// ended for that fold, its pipeline and its build attempts. The request's
// own view shows the current fold alone; this is where the earlier ones
// stay readable. P is a fold's pipeline and A a build attempt as the
// standing checkout answers them.
type Builds[P, A any] struct {
	// CurrentFoldSha is the request's fold now (its mergedSha): the first
	// fold, marked current. Null before the request first folded.
	CurrentFoldSha *string           `json:"currentFoldSha"`
	Folds          []FoldBuild[P, A] `json:"folds"`
}

// FoldBuild is one fold of a request and what ran for it.
type FoldBuild[P, A any] struct {
	FoldSha string `json:"foldSha"`
	// Current is the request's fold now; the others are history.
	Current bool `json:"current"`
	// FoldedAt is when the request last landed on this commit; null when
	// the fold's record is gone.
	FoldedAt     *string      `json:"foldedAt"`
	BuildVerdict *VerdictView `json:"buildVerdict"`
	// Release is the fold's release, null when it never had one.
	Release *ReleaseView `json:"release"`
	// Phases are QA, PUBLISH and (when the release deploys) DEPLOY for
	// this fold: the current fold's are the request's pipeline phases; an
	// earlier fold's phase that never ran is SKIPPED, one cut short
	// CANCELLED.
	Phases []PhaseView `json:"phases"`
	// Pipeline is the fold's one pipeline (qits-4251): every move of a
	// worktree of the fold added its jobs to it. Null when nothing ran.
	Pipeline *P `json:"pipeline"`
	// Pipelines are the fold's build attempts, newest first: the jobs of
	// one move of a worktree each, the release's own included. They stay
	// as they were until landing and the CLI read Pipeline (qits-4253).
	Pipelines []A `json:"pipelines"`
}

// ReadBuilds answers request ref's history by fold. pipelines are its
// pipelines, one per fold, placed by foldOf; attemptsOf answers a
// pipeline's build attempts, newest first.
func ReadBuilds[P, A any](ctx context.Context, s *Service, repoID, ref string, pipelines func(ctx context.Context, requestID string) ([]P, error),
	foldOf func(P) string, attemptsOf func(P) []A) (Builds[P, A], error) {
	q := s.queries()
	r, err := resolve(ctx, q, repoID, ref)
	if err != nil {
		return Builds[P, A]{}, err
	}
	views, err := s.render(ctx, q, []store.ReleaseRequest{r}, false)
	if err != nil {
		return Builds[P, A]{}, err
	}
	current := views[0]
	landed, err := q.ListLandedFolds(ctx, r.ID)
	if err != nil {
		return Builds[P, A]{}, err
	}
	releases, err := q.ListReleasesOfRequest(ctx, r.ID)
	if err != nil {
		return Builds[P, A]{}, err
	}
	verdicts, err := q.ListVerdictsOfRequest(ctx, r.ID)
	if err != nil {
		return Builds[P, A]{}, err
	}
	pipes, err := pipelines(ctx, r.ID)
	if err != nil {
		return Builds[P, A]{}, err
	}
	runs, err := q.ListStepRuns(ctx, r.ID)
	if err != nil {
		return Builds[P, A]{}, err
	}

	type fold struct {
		sha      string
		landed   *time.Time // the newest landing
		release  *store.ReleaseRelease
		verdict  *store.ReleaseBuildVerdict
		pipeline *P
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
		of(foldOf(pipes[i])).pipeline = &pipes[i]
	}

	out := Builds[P, A]{CurrentFoldSha: r.MergedSha, Folds: make([]FoldBuild[P, A], 0, len(folds))}
	for _, f := range folds {
		fb := FoldBuild[P, A]{FoldSha: f.sha, FoldedAt: instantOf(f.landed), Phases: []PhaseView{}, Pipeline: f.pipeline, Pipelines: []A{}}
		if f.pipeline != nil {
			if a := attemptsOf(*f.pipeline); a != nil {
				fb.Pipelines = a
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
		UpdatedAt: events.Instant(v.UpdatedAt)}
}

// earlierPhases are the phases of an earlier fold as they ended: the
// request's phases computed at that fold, with what never ran SKIPPED and
// what was cut short CANCELLED.
func earlierPhases(r store.ReleaseRequest, sha string, verdict *VerdictView, rel *store.ReleaseRelease, runs []store.ReleaseStepRun) []PhaseView {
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

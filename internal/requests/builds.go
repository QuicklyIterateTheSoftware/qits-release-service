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
// ended for that fold, and its build attempts (the checkout's pipelines).
// The request's own view shows the current fold alone; this is where the
// earlier ones stay readable. P is the build attempt as the standing
// checkout answers it.
type Builds[P any] struct {
	// CurrentFoldSha is the request's fold now (its mergedSha): the first
	// fold, marked current. Null before the request first folded.
	CurrentFoldSha *string        `json:"currentFoldSha"`
	Folds          []FoldBuild[P] `json:"folds"`
}

// FoldBuild is one fold of a request and what ran for it.
type FoldBuild[P any] struct {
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
	// Pipelines are the fold's build attempts, newest first: one per move
	// of a worktree, the release's own (its tag commit) included.
	Pipelines []P `json:"pipelines"`
}

// BuildAttempt is what Builds needs of a build attempt to place it: the
// commit it ran at and when it was made.
type BuildAttempt struct {
	Sha string
	At  time.Time
}

// ReadBuilds answers request ref's history by fold. attempts are its
// build attempts newest first, placed by attemptOf: at the fold of their
// commit (the fold itself, or its release's tag commit); one at another
// commit (a source branch's) at the fold that stood when it was made.
func ReadBuilds[P any](ctx context.Context, s *Service, repoID, ref string, attempts func(ctx context.Context, requestID string) ([]P, error),
	attemptOf func(P) BuildAttempt) (Builds[P], error) {
	q := s.queries()
	r, err := resolve(ctx, q, repoID, ref)
	if err != nil {
		return Builds[P]{}, err
	}
	views, err := s.render(ctx, q, []store.ReleaseRequest{r}, false)
	if err != nil {
		return Builds[P]{}, err
	}
	current := views[0]
	landed, err := q.ListLandedFolds(ctx, r.ID)
	if err != nil {
		return Builds[P]{}, err
	}
	releases, err := q.ListReleasesOfRequest(ctx, r.ID)
	if err != nil {
		return Builds[P]{}, err
	}
	verdicts, err := q.ListVerdictsOfRequest(ctx, r.ID)
	if err != nil {
		return Builds[P]{}, err
	}
	pipes, err := attempts(ctx, r.ID)
	if err != nil {
		return Builds[P]{}, err
	}
	runs, err := q.ListStepRuns(ctx, r.ID)
	if err != nil {
		return Builds[P]{}, err
	}

	type fold struct {
		sha      string
		landed   *time.Time // the newest landing
		since    *time.Time // the first landing: what ran after it is the fold's
		release  *store.ReleaseRelease
		verdict  *store.ReleaseBuildVerdict
		attempts []P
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
		f.since = &at
	}
	tagged := map[string]*fold{}
	for i := range releases {
		rel := &releases[i]
		f := of(rel.FoldSha)
		f.release = rel
		for _, sha := range []*string{rel.ReleaseSha, rel.TaggingSha} {
			if sha != nil {
				tagged[*sha] = f
			}
		}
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
	for _, p := range pipes {
		a := attemptOf(p)
		f := bySha[a.Sha]
		if f == nil {
			f = tagged[a.Sha]
		}
		if f == nil {
			// Another commit's (a source branch's): the fold standing
			// when it was made, else the oldest.
			for _, g := range folds {
				if g.since != nil && !g.since.After(a.At) && (f == nil || g.since.After(*f.since)) {
					f = g
				}
			}
			if f == nil && len(folds) > 0 {
				f = folds[len(folds)-1]
			}
		}
		if f == nil {
			f = of(a.Sha)
		}
		f.attempts = append(f.attempts, p)
	}

	out := Builds[P]{CurrentFoldSha: r.MergedSha, Folds: make([]FoldBuild[P], 0, len(folds))}
	for _, f := range folds {
		fb := FoldBuild[P]{FoldSha: f.sha, FoldedAt: instantOf(f.landed), Phases: []PhaseView{}, Pipelines: f.attempts}
		if fb.Pipelines == nil {
			fb.Pipelines = []P{}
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

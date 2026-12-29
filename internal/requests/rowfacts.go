package requests

import (
	"context"

	"qits.wohlben.eu/qits-release-service/internal/store"
)

// What the views of several requests show, read for all of them at once
// (qits-5573): a list takes the same queries for one request and for two
// hundred. Each part is kept under its request and, where it is a fold's, under
// the fold too, so a row of another request or fold never reaches a view.

// foldKey is one fold of one request.
type foldKey struct{ request, sha string }

// foldOf is the key of r's current fold; false when nothing is folded yet.
func foldOf(r store.ReleaseRequest) (foldKey, bool) {
	if r.MergedSha == nil {
		return foldKey{}, false
	}
	return foldKey{r.ID, *r.MergedSha}, true
}

// foldsOf are the requests of rows that have a fold, and their folds.
func foldsOf(rows []store.ReleaseRequest) (ids, shas []string) {
	for _, r := range rows {
		if key, ok := foldOf(r); ok {
			ids, shas = append(ids, key.request), append(shas, key.sha)
		}
	}
	return ids, shas
}

// gateFacts are what gatesView shows of some requests' current folds.
type gateFacts struct {
	gates    map[foldKey][]store.ReleaseGate // by kind
	verdicts map[foldKey]store.ReleaseBuildVerdict
	// steps are the steps that turned a verdict red.
	steps    map[int64]store.ListStepFailuresOfRow
	readings map[foldKey]*reading
	// approvals and sources are the requests', of any fold.
	approvals map[string][]store.ReleaseApproval      // oldest first
	sources   map[string][]store.ReleaseRequestSource // in the order they were added
}

// readGateFacts reads the gate facts of rows, whose sources are known.
func readGateFacts(ctx context.Context, q *store.Queries, rows []store.ReleaseRequest, sources map[string][]store.ReleaseRequestSource) (gateFacts, error) {
	f := gateFacts{gates: map[foldKey][]store.ReleaseGate{}, verdicts: map[foldKey]store.ReleaseBuildVerdict{}, steps: map[int64]store.ListStepFailuresOfRow{},
		readings: map[foldKey]*reading{}, approvals: map[string][]store.ReleaseApproval{}, sources: sources}
	ids, shas := foldsOf(rows)
	if len(ids) == 0 {
		return f, nil
	}
	gates, err := q.ListGatesOf(ctx, store.ListGatesOfParams{Ids: ids, Shas: shas})
	if err != nil {
		return f, err
	}
	for _, g := range gates {
		key := foldKey{g.RequestID, g.Sha}
		f.gates[key] = append(f.gates[key], g)
	}
	verdicts, err := q.ListVerdictsOf(ctx, store.ListVerdictsOfParams{Ids: ids, Shas: shas})
	if err != nil {
		return f, err
	}
	var red []int64
	for _, v := range verdicts {
		f.verdicts[foldKey{v.RequestID, v.Sha}] = v
		if v.State == VerdictRed && v.StepRunID != nil {
			red = append(red, *v.StepRunID)
		}
	}
	if len(red) > 0 {
		steps, err := q.ListStepFailuresOf(ctx, red)
		if err != nil {
			return f, err
		}
		for _, s := range steps {
			f.steps[s.ID] = s
		}
	}
	readings, err := q.ListRequirementsReadingsOf(ctx, store.ListRequirementsReadingsOfParams{Ids: ids, Shas: shas})
	if err != nil {
		return f, err
	}
	for _, r := range readings {
		f.readings[foldKey{r.RequestID, r.Sha}] = &reading{sha: r.Sha, base: text(r.Base), reqs: []Requirement{}}
	}
	reqs, err := q.ListRequirementsOf(ctx, store.ListRequirementsOfParams{Ids: ids, Shas: shas})
	if err != nil {
		return f, err
	}
	for _, r := range reqs {
		if at := f.readings[foldKey{r.RequestID, r.Sha}]; at != nil {
			at.reqs = append(at.reqs, requirementOf(r))
		}
	}
	approvals, err := q.ListApprovalsStandingOf(ctx, store.ListApprovalsStandingOfParams{Ids: ids, Shas: shas})
	if err != nil {
		return f, err
	}
	for _, a := range approvals {
		f.approvals[a.RequestID] = append(f.approvals[a.RequestID], a)
	}
	return f, nil
}

// gateFactsOf is readGateFacts for rows whose sources are not read yet.
func gateFactsOf(ctx context.Context, q *store.Queries, rows []store.ReleaseRequest) (gateFacts, error) {
	sources := map[string][]store.ReleaseRequestSource{}
	if ids, _ := foldsOf(rows); len(ids) > 0 {
		read, err := q.ListSourcesOf(ctx, ids)
		if err != nil {
			return gateFacts{}, err
		}
		for _, src := range read {
			sources[src.RequestID] = append(sources[src.RequestID], src)
		}
	}
	return readGateFacts(ctx, q, rows, sources)
}

// readReleases reads the releases of rows' current folds, by request: a
// request without a fold, or whose fold has no release yet, has none.
func readReleases(ctx context.Context, q *store.Queries, rows []store.ReleaseRequest) (map[string]*store.ReleaseRelease, error) {
	out := map[string]*store.ReleaseRelease{}
	ids, shas := foldsOf(rows)
	if len(ids) == 0 {
		return out, nil
	}
	releases, err := q.ListReleasesOfFolds(ctx, store.ListReleasesOfFoldsParams{Ids: ids, Shas: shas})
	if err != nil {
		return nil, err
	}
	at := make(map[foldKey]*store.ReleaseRelease, len(releases))
	for i := range releases {
		at[foldKey{releases[i].RequestID, releases[i].FoldSha}] = &releases[i]
	}
	for _, r := range rows {
		if key, ok := foldOf(r); ok && at[key] != nil {
			out[r.ID] = at[key]
		}
	}
	return out, nil
}

// phaseRun is what times a phase of a step run (qaPhase, publishPhaseAndGate):
// never its log, its failures or its usage, which are most of a stored one.
type phaseRun = store.ListPhaseRunsOfRow

// phaseRunOf is a stored step run as a phaseRun.
func phaseRunOf(run store.ReleaseStepRun) phaseRun {
	return phaseRun{ID: run.ID, RequestID: run.RequestID, WorktreeID: run.WorktreeID, Generation: run.Generation, Phase: run.Phase, Step: run.Step,
		Owner: run.Owner, Sha: run.Sha, State: run.State, StartedAt: run.StartedAt, FinishedAt: run.FinishedAt}
}

// readPhaseRuns reads the step runs at rows' folds and release commits, by
// request, newest first.
func readPhaseRuns(ctx context.Context, q *store.Queries, rows []store.ReleaseRequest, releases map[string]*store.ReleaseRelease) (map[string][]phaseRun, error) {
	out := map[string][]phaseRun{}
	ids, shas := foldsOf(rows)
	if len(ids) == 0 {
		return out, nil
	}
	for _, rel := range releases {
		if rel.ReleaseSha != nil {
			shas = append(shas, *rel.ReleaseSha)
		}
	}
	runs, err := q.ListPhaseRunsOf(ctx, store.ListPhaseRunsOfParams{Ids: ids, Shas: shas})
	if err != nil {
		return nil, err
	}
	for _, run := range runs {
		out[run.RequestID] = append(out[run.RequestID], run)
	}
	return out, nil
}

// threadFacts are some requests' review threads: how many each has, and a
// sentence for each unresolved one (unresolvedLines).
type threadFacts struct {
	count map[string]int
	open  map[string][]string
}

func readThreadFacts(ctx context.Context, q *store.Queries, ids []string) (threadFacts, error) {
	f := threadFacts{count: map[string]int{}, open: map[string][]string{}}
	threads, err := q.ListThreadsOf(ctx, ids)
	if err != nil {
		return f, err
	}
	var unresolved []store.ReleaseThread
	for _, t := range threads {
		f.count[t.RequestID]++
		if !t.Resolved {
			unresolved = append(unresolved, t)
		}
	}
	if len(unresolved) == 0 {
		return f, nil
	}
	byThread, _, err := commentsOf(ctx, q, unresolved, "")
	if err != nil {
		return f, err
	}
	for _, t := range unresolved {
		f.open[t.RequestID] = append(f.open[t.RequestID], unresolvedLine(t, byThread[t.ID]))
	}
	return f, nil
}

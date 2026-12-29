package requests

import (
	"cmp"
	"context"
	"slices"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The request lists answer in execution order (qits-3953): a request a
// step of which runs, then the requests whose next step waits for its
// lease, in the scheduler's order, then the open requests that wait on
// something else, oldest first, each with its reason, then the ended ones,
// newest first. internal/queue gives the places from the live steps.

// queueOf is the reader of the project-wide step reads.
func (s *Service) queueOf() *queue.Reader {
	if s.Queue != nil {
		return s.Queue
	}
	s.queueOnce.Do(func() { s.fallbackQueue = &queue.Reader{DB: s.DB, Log: s.Log} })
	return s.fallbackQueue
}

// QueueReader is the reader of the project-wide step reads.
func (s *Service) QueueReader() *queue.Reader { return s.queueOf() }

// oneQueue are the projects (ids or slugs; none is all) whose requests stand in
// one queue in a list: two of different projects never have the same position.
type oneQueue struct{ projects []string }

// summaries are the places of rows' requests that have live steps: in over's
// queue, or, when it is nil, each in the queue of its own project, so a position
// is the same in every list of it. The steps are read
// now; the usual run times, which alone make the predictions, are up to a
// minute old, the same ones that Places uses (qits-5573).
func (s *Service) summaries(ctx context.Context, q *store.Queries, rows []store.ReleaseRequest, over *oneQueue) (map[string]queue.Summary, error) {
	if over != nil {
		if !slices.ContainsFunc(rows, func(r store.ReleaseRequest) bool { return slices.Contains(ListedOpenStates, r.State) }) {
			return nil, nil
		}
		plan, err := s.queueOf().Plan(ctx, q, over.projects)
		if err != nil {
			return nil, err
		}
		return plan.Requests(), nil
	}
	out := map[string]queue.Summary{}
	seen := map[string]bool{}
	for _, r := range rows {
		if seen[r.ProjectID] || !slices.Contains(ListedOpenStates, r.State) {
			continue
		}
		seen[r.ProjectID] = true
		plan, err := s.queueOf().Plan(ctx, q, []string{r.ProjectID})
		if err != nil {
			return nil, err
		}
		for id, sum := range plan.Requests() {
			out[id] = sum
		}
	}
	return out, nil
}

// facts are the placement facts of rows' open requests.
func (s *Service) facts(ctx context.Context, q *store.Queries, rows []store.ReleaseRequest) (map[string]queue.Facts, error) {
	var ids []string
	for _, r := range rows {
		if slices.Contains(ListedOpenStates, r.State) {
			ids = append(ids, r.ID)
		}
	}
	out, err := s.queueOf().Facts(ctx, q, ids)
	if err != nil {
		return nil, err
	}
	ids = nil
	for _, r := range rows {
		if r.State == Released {
			ids = append(ids, r.ID)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	builds, err := q.ListBuildingImageBuildsOf(ctx, ids)
	if err != nil {
		return nil, err
	}
	for i, b := range builds {
		if f := out[b.RequestID]; f.ImageBuild == nil { // the request's first
			f.ImageBuild = &builds[i]
			out[b.RequestID] = f
		}
	}
	return out, nil
}

// factsForView keeps f.ImageBuild only while the request is actively publishing.
func factsForView(v View, f queue.Facts) queue.Facts {
	if f.ImageBuild != nil && (v.State != Released || v.Release == nil || v.Release.Stage != StagePublishing || text(v.Release.PublishState) != PhasePending) {
		f.ImageBuild = nil
	}
	return f
}

// placeOf is a request's place: from its live steps when it has any, else
// from its state and gates.
func placeOf(v View, f queue.Facts, sum queue.Summary, live bool) queue.Place {
	if !slices.Contains(ListedOpenStates, v.State) {
		return queue.Place{Group: queue.Finished, Position: nil, Reason: nil, PredictedStartAt: nil, PredictedFinishAt: nil}
	}
	if live && sum.Group == queue.Running {
		return sum.Place
	}
	if stopped(v, sum, live) {
		return queue.Place{Group: queue.Stopped, Reason: ptr(waitReason(v)), Position: nil, PredictedStartAt: nil, PredictedFinishAt: nil}
	}
	if p, ok := queue.ImageBuildPlace(factsForView(v, f)); ok {
		return p
	}
	if live {
		return sum.Place
	}
	return queue.Place{Group: queue.Waiting, Reason: ptr(waitReason(v)), Position: nil, PredictedStartAt: nil, PredictedFinishAt: nil}
}

// stopped says that the request does not move by itself (qits-4976): its
// state is one that waits for a push, a rerun or an approval, and none of its
// steps runs or asks for its lease. A failed release that is tried again
// waits for that.
func stopped(v View, sum queue.Summary, live bool) bool {
	return slices.Contains(queue.StoppedRequestStates, v.State) && !(v.State == Failed && v.Retryable) &&
		!(live && (sum.Group == queue.Running || sum.Group == queue.Next))
}

// waitReason says what an open request with no live step waits for.
func waitReason(v View) string { return waitOf(v).Detail }

// waitOf is what an open request with no live step waits for, and its
// kind (qits-3961).
func waitOf(v View) queue.Wait {
	w := func(kind, detail string) queue.Wait { return queue.Wait{Kind: kind, Detail: detail} }
	detail := func(prefix, fallback string) string {
		if v.Detail != nil && *v.Detail != "" {
			return prefix + *v.Detail
		}
		return prefix + fallback
	}
	switch v.State {
	case Queued:
		if v.QueuedBehindQualifiedID != nil {
			return w(apigen.ReleasePlacementDtoWaitRequest.String(), "Queued behind "+*v.QueuedBehindQualifiedID+": it folds when that request ends or takes no more branches.")
		}
		return w(apigen.ReleasePlacementDtoWaitRequest.String(), "Queued behind another request of its repository.")
	case Pending:
		return w(apigen.ReleasePlacementDtoWaitFold.String(), "Waits for its fold.")
	case Conflicted:
		return w(apigen.ReleasePlacementDtoWaitSources.String(), detail("Its sources do not fold: ", "a source conflicts."))
	case SourceMissing:
		return w(apigen.ReleasePlacementDtoWaitSources.String(), detail("A source is missing: ", "a branch is not in the githost."))
	case Rejected:
		if b := v.BuildVerdict; b != nil && b.State == VerdictRed {
			why := "its build failed."
			if b.Detail != nil {
				why = *b.Detail
			} else if b.Reason != nil {
				why = "its build failed: " + *b.Reason + "."
			}
			return w(apigen.ReleasePlacementDtoWaitPush.String(), "Rejected: "+why+" A push or a rerun builds it again.")
		}
		return w(apigen.ReleasePlacementDtoWaitPush.String(), detail("Rejected: ", "a gate failed."))
	case Failed:
		if v.Release != nil {
			if text(v.Release.PublishState) == PhaseFailed {
				return w(apigen.ReleasePlacementDtoWaitPush.String(), "Failed: publish failed. Rerun PUBLISH or open a successor to supersede it.")
			}
			if text(v.Release.DeployState) == PhaseFailed {
				return w(apigen.ReleasePlacementDtoWaitDeploy.String(), "Failed: "+deployFailed(*v.Release))
			}
		}
		if v.Retryable {
			return w(apigen.ReleasePlacementDtoWaitRetry.String(), detail("The release failed and is tried again: ", "a later pass tries again."))
		}
		return w(apigen.ReleasePlacementDtoWaitPush.String(), detail("The release failed: ", "a new fold tries again."))
	case Ready:
		return w(apigen.ReleasePlacementDtoWaitRelease.String(), detail("Ready: ", "waits for its release, behind an earlier ready request of its repository if there is one."))
	case Released:
		if v.Release != nil {
			if text(v.Release.PublishState) == PhaseFailed {
				return w(apigen.ReleasePlacementDtoWaitPush.String(), "Released: publish failed. Rerun PUBLISH or open a successor to supersede it.")
			}
			if text(v.Release.DeployState) == PhaseFailed {
				return w(apigen.ReleasePlacementDtoWaitDeploy.String(), "Released: "+deployFailed(*v.Release))
			}
		}
		return w(apigen.ReleasePlacementDtoWaitDeploy.String(), "Released: waits for its deploy and for main to take its tag.")
	}
	// FOLDED: the first gate that has not passed.
	if v.ApprovalRequired && (v.ApprovalState == nil || *v.ApprovalState != ApprovalApproved) {
		return w(apigen.ReleasePlacementDtoWaitApproval.String(), "Waits for approval.")
	}
	for _, g := range v.QualityGates {
		kind := apigen.ReleasePlacementDtoWaitGate.String()
		switch g.Kind {
		case KindUpstream:
			kind = apigen.ReleasePlacementDtoWaitUpstream.String()
		case KindBuild:
			kind = apigen.ReleasePlacementDtoWaitBuild.String()
		case KindApproval:
			kind = apigen.ReleasePlacementDtoWaitApproval.String()
		}
		if g.State == GatePending || g.State == GateUnknown {
			if g.Detail != nil && *g.Detail != "" {
				return w(kind, "Waits for "+g.Label+": "+*g.Detail)
			}
			return w(kind, "Waits for "+g.Label+".")
		}
		if g.State == GateFailed {
			return w(apigen.ReleasePlacementDtoWaitGate.String(), "Gate "+g.Label+" failed.")
		}
	}
	return w(apigen.ReleasePlacementDtoWaitTurn.String(), detail("", "Waits for its next step."))
}

// placementOf is where an open request runs and what it does there
// (qits-3961); all null once it ended.
func placementOf(v View, f queue.Facts, sum queue.Summary, live bool) queue.Placement {
	if !slices.Contains(ListedOpenStates, v.State) {
		return queue.Ended()
	}
	if stopped(v, sum, live) { // its queued steps wait for nothing
		live = false
	}
	return queue.PlacementOf(factsForView(v, f), sum, live, waitOf(v))
}

// queueOrder sorts views in execution order.
func queueOrder(views []View) {
	group := func(g queue.Group) int { return slices.Index(queue.Groups, g) }
	slices.SortStableFunc(views, func(a, b View) int {
		if c := cmp.Compare(group(a.Queue.Group), group(b.Queue.Group)); c != 0 {
			return c
		}
		switch aLive, bLive := a.live, b.live; {
		case aLive && bLive:
			return cmp.Compare(a.rank, b.rank)
		case aLive != bLive:
			if aLive {
				return -1
			}
			return 1
		case a.Queue.Group == queue.Finished:
			return cmp.Or(b.updated.Compare(a.updated), cmp.Compare(a.ID, b.ID))
		}
		return cmp.Or(a.created.Compare(b.created), cmp.Compare(a.ID, b.ID))
	})
}

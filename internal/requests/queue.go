package requests

import (
	"cmp"
	"context"
	"slices"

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

// summaries are the places of rows' requests that have live steps, read
// per project, so a position is the same in every list.
func (s *Service) summaries(ctx context.Context, q *store.Queries, rows []store.ReleaseRequest) (map[string]queue.Summary, error) {
	out := map[string]queue.Summary{}
	seen := map[string]bool{}
	for _, r := range rows {
		if seen[r.ProjectID] || !slices.Contains(ListedOpenStates, r.State) {
			continue
		}
		seen[r.ProjectID] = true
		plan, _, err := queue.OfProject(ctx, q, r.ProjectID, s.queueOf().Clock())
		if err != nil {
			return nil, err
		}
		for id, sum := range plan.Requests() {
			out[id] = sum
		}
	}
	return out, nil
}

// placeOf is a request's place: from its live steps when it has any, else
// from its state and gates.
func placeOf(v View, sum queue.Summary, live bool) queue.Place {
	if !slices.Contains(ListedOpenStates, v.State) {
		return queue.Place{Group: queue.Finished}
	}
	if live {
		return sum.Place
	}
	return queue.Place{Group: queue.Waiting, Reason: ptr(waitReason(v))}
}

// waitReason says what an open request with no live step waits for.
func waitReason(v View) string {
	detail := func(prefix, fallback string) string {
		if v.Detail != nil && *v.Detail != "" {
			return prefix + *v.Detail
		}
		return prefix + fallback
	}
	switch v.State {
	case Queued:
		if v.QueuedBehindQualifiedID != nil {
			return "Queued behind " + *v.QueuedBehindQualifiedID + ": it folds when that request ends or takes no more branches."
		}
		return "Queued behind another request of its repository."
	case Pending:
		return "Waits for its fold."
	case Conflicted:
		return detail("Its sources do not fold: ", "a source conflicts.")
	case SourceMissing:
		return detail("A source is missing: ", "a branch is not in the githost.")
	case Rejected:
		if b := v.BuildVerdict; b != nil && b.State == VerdictRed {
			why := "its build failed."
			if b.Detail != nil {
				why = *b.Detail
			} else if b.Reason != nil {
				why = "its build failed: " + *b.Reason + "."
			}
			return "Rejected: " + why + " A push or a rerun builds it again."
		}
		return detail("Rejected: ", "a gate failed.")
	case Failed:
		if v.Retryable {
			return detail("The release failed and is tried again: ", "a later pass tries again.")
		}
		return detail("The release failed: ", "a new fold tries again.")
	case Ready:
		return detail("Ready: ", "waits for its release, behind an earlier ready request of its repository if there is one.")
	case Released:
		return "Released: waits for its deploy and for main to take its tag."
	}
	// FOLDED: the first gate that has not passed.
	if v.ApprovalRequired && (v.ApprovalState == nil || *v.ApprovalState != ApprovalApproved) {
		return "Waits for approval by a person."
	}
	for _, g := range v.QualityGates {
		if g.State == GatePending || g.State == GateUnknown {
			if g.Detail != nil && *g.Detail != "" {
				return "Waits for " + g.Label + ": " + *g.Detail
			}
			return "Waits for " + g.Label + "."
		}
		if g.State == GateFailed {
			return "Gate " + g.Label + " failed."
		}
	}
	return detail("", "Waits for its next step.")
}

// queueOrder sorts views in execution order.
func queueOrder(views []View) {
	group := func(g string) int { return slices.Index(queue.Groups, g) }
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

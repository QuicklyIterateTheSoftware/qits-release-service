package requests

import (
	"context"
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The two kinds of approval (qits-4032). A SHA approval holds for the fold
// it names and lapses when the request folds again, as every approval did
// before. A REQUEST approval holds across every later fold of the same
// release request, for as long as the ApprovalCarryPolicy keeps it. Only the
// decision carries: the build verdict, the automations and every other gate
// stay keyed to the fold sha and run again on each fold.
const (
	ApprovalKindSHA     = "SHA"
	ApprovalKindRequest = "REQUEST"
)

// approvalKind is the kind an approver asked for: SHA when it names none.
// A decline is always SHA: a decline judges a fold's content and a new fold
// answers it (docs/openapi.yml, declineReleaseRequest), so it never carries.
func approvalKind(kind, decision string) (string, error) {
	switch k := strings.ToUpper(strings.TrimSpace(kind)); {
	case k == "" || k == ApprovalKindSHA:
		return ApprovalKindSHA, nil
	case k == ApprovalKindRequest && decision == DecisionApproved:
		return ApprovalKindRequest, nil
	case k == ApprovalKindRequest:
		return "", refuse(http.StatusBadRequest, "A decline holds for the fold it names only; it takes kind SHA or none, not REQUEST.")
	}
	return "", refuse(http.StatusBadRequest, "kind is SHA (this fold only) or REQUEST (every later fold of the request too), not %q.", kind)
}

// ApprovalCarryPolicy is the one place that decides whether a REQUEST
// approval recorded at an earlier fold still holds at the request's current
// fold sha. Nothing else decides it: every reader of the decisions goes
// through Service.decisionsAt, which asks this policy for each carried one.
// A SHA approval never reaches it; it holds at its own fold only.
type ApprovalCarryPolicy interface {
	Holds(ctx context.Context, r store.ReleaseRequest, a store.ReleaseApproval, sha string) (bool, error)
}

// alwaysCarries is the default policy: a REQUEST approval holds at every
// later fold of its request.
type alwaysCarries struct{}

// Holds is always true.
func (alwaysCarries) Holds(context.Context, store.ReleaseRequest, store.ReleaseApproval, string) (bool, error) {
	return true, nil
}

func (s *Service) carryPolicy() ApprovalCarryPolicy {
	if s.ApprovalCarry != nil {
		return s.ApprovalCarry
	}
	return alwaysCarries{}
}

// decisionsAt are the decisions that count on r's fold sha, oldest first:
// every decision recorded at sha, of either kind, and every REQUEST decision
// recorded at another fold of r that the carry policy keeps. It is the only
// reader of a request's decisions for a gate, a view or a new decision.
func (s *Service) decisionsAt(ctx context.Context, q *store.Queries, r store.ReleaseRequest, sha string) ([]store.ReleaseApproval, error) {
	rows, err := q.ListApprovalsStanding(ctx, store.ListApprovalsStandingParams{RequestID: r.ID, MergedSha: sha})
	if err != nil {
		return nil, err
	}
	policy := s.carryPolicy()
	out := rows[:0]
	for _, a := range rows {
		if a.MergedSha != sha {
			if a.Kind != ApprovalKindRequest {
				continue
			}
			holds, err := policy.Holds(ctx, r, a, sha)
			if err != nil {
				return nil, err
			}
			if !holds {
				continue
			}
		}
		out = append(out, a)
	}
	return out, nil
}

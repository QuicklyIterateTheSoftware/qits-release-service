package requests

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// approvalKind is the kind an approver asked for: SHA when it names none.
// A SHA approval holds for the fold it names and lapses when the request
// folds again. A REQUEST approval holds across every later fold of the same
// release request, for as long as the ApprovalCarryPolicy keeps it; the
// config-directory requirement asks for more (decided.covers). Only the
// decision carries: the build verdict, the automations and every other gate
// stay keyed to the fold sha and run again on each fold (qits-4032).
// A decline is always SHA: a decline judges a fold's content and a new fold
// answers it (docs/openapi.yml, declineReleaseRequest), so it never carries.
func approvalKind(kind, decision string) (string, error) {
	switch k := strings.ToUpper(strings.TrimSpace(kind)); {
	case k == "" || k == apigen.ApprovalKindSha.String():
		return apigen.ApprovalKindSha.String(), nil
	case k == apigen.ApprovalKindRequest.String() && decision == DecisionApproved:
		return apigen.ApprovalKindRequest.String(), nil
	case k == apigen.ApprovalKindRequest.String():
		return "", refuse(http.StatusBadRequest, "A decline holds for the fold it names only; it takes kind SHA or none, not REQUEST.")
	}
	return "", refuse(http.StatusBadRequest, "kind is SHA (this fold only) or REQUEST (every later fold of the request too), not %q.", kind)
}

// decided is a decision that counts on a fold, and the content of the changes
// under .config/qits/ of the fold it was made at.
type decided struct {
	store.ReleaseApproval
	configContent *string
}

// covers says whether the decision may answer req on the fold at sha. One
// made at that fold always does. A carried one answers config-directory only
// while the changes under .config/qits/ are the ones it approved (qits-5125);
// where either fold's are not known, it does not, and an approval is asked
// for again.
func (d decided) covers(req Requirement, sha string) bool {
	if d.MergedSha == sha || req.ID != reqConfigDirectory {
		return true
	}
	return d.configContent != nil && req.Content != nil && *d.configContent == *req.Content
}

// configContent is the hash of a fold's changes under .config/qits/: each
// path with its modes and its blobs before and after. A file changed again,
// or changed the same way on top of another content, hashes differently; a
// main that moved elsewhere does not matter. nil when the changes cannot be
// told whole: a cut-off list, or a side whose blob is not named.
func configContent(changes githost.Changes) *string {
	if changes.Truncated {
		return nil
	}
	var files []githost.FileChange
	for _, f := range changes.Files {
		if !strings.HasPrefix(f.Path, configDir) && (f.OldPath == nil || !strings.HasPrefix(*f.OldPath, configDir)) {
			continue
		}
		if f.OldSha == nil && f.ChangeType != "ADDED" || f.NewSha == nil && f.ChangeType != "DELETED" {
			return nil
		}
		files = append(files, f)
	}
	slices.SortFunc(files, func(a, b githost.FileChange) int { return strings.Compare(a.Path, b.Path) })
	raw, err := json.Marshal(files)
	if err != nil {
		return nil
	}
	sum := sha256.Sum256(raw)
	return ptr(hex.EncodeToString(sum[:]))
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
func (s *Service) decisionsAt(ctx context.Context, q *store.Queries, r store.ReleaseRequest, sha string) ([]decided, error) {
	rows, err := q.ListApprovalsStanding(ctx, store.ListApprovalsStandingParams{RequestID: r.ID, MergedSha: sha})
	if err != nil {
		return nil, err
	}
	policy := s.carryPolicy()
	out := make([]decided, 0, len(rows))
	for _, row := range rows {
		a := row.ReleaseApproval
		if a.MergedSha != sha {
			if a.Kind != apigen.ApprovalKindRequest.String() {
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
		out = append(out, decided{a, row.ConfigContent})
	}
	return out, nil
}

package requests

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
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
// release request, for as long as the ApprovalCarryPolicy keeps it. Either
// answers only what it was given on (decided.covers). Only the decision
// carries: the build verdict, the automations and every other gate stay keyed
// to the fold sha and run again on each fold (qits-4032).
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

// reading is what a fold needs an approval for, as read against base; base is
// "" where the previous binary read it.
type reading struct {
	sha, base string
	reqs      []Requirement
}

// given is what an approval was given on: a copy of the base and of the
// requirements its actor could approve, as a fold's reading may be replaced
// later (qits-5220).
type given struct {
	Base         string             `json:"base"`
	Requirements []givenRequirement `json:"requirements"`
}

// givenRequirement is one requirement of a given; null items are not known.
type givenRequirement struct {
	ID    string   `json:"id"`
	Items []string `json:"items"`
}

// givenOn copies those of at's requirements that may keeps.
func givenOn(at reading, may func(Requirement) bool) *given {
	g := &given{Base: at.base, Requirements: []givenRequirement{}}
	for _, req := range at.reqs {
		if may(req) {
			g.Requirements = append(g.Requirements, givenRequirement{ID: req.ID, Items: req.Items})
		}
	}
	return g
}

// decided is a decision that counts on a fold.
type decided struct {
	store.ReleaseApproval
	// given is what an approval was given on; nil for a decline, and for an
	// approval recorded before V0060 or by the previous binary.
	given *given
	// past marks a request that was released or ended: its approvals were
	// judged when it was, and one without a copy still counts.
	past bool
}

// covers says what the decision answers of req on the reading now: all of it,
// or the items it names. A decline, and an approval whose copy is missing,
// answer all of their own fold. An approval given on this very reading answers
// all it was given on; one given on another answers the items that were there
// (qits-5220). Where either side's items are not known, a cut-off list, it
// answers none.
func (d decided) covers(req Requirement, now reading) (all bool, items []string) {
	if d.given == nil {
		return d.MergedSha == now.sha || d.past, nil
	}
	i := slices.IndexFunc(d.given.Requirements, func(g givenRequirement) bool { return g.ID == req.ID })
	switch {
	case i < 0:
		return false, nil
	case d.MergedSha == now.sha && d.given.Base == now.base:
		return true, nil
	case req.Items == nil:
		return false, nil
	case len(req.Items) == 0:
		return true, nil
	}
	return false, d.given.Requirements[i].Items
}

// satisfies says which of one actor's approvals, oldest first, satisfies req
// on the reading now: together they cover all of it, and the newest that covers
// any of it is the one named.
func satisfies(approvals []decided, req Requirement, now reading) (store.ReleaseApproval, bool) {
	open := make(map[string]bool, len(req.Items))
	for _, item := range req.Items {
		open[item] = true
	}
	var newest *decided
	for i := len(approvals) - 1; i >= 0; i-- {
		all, items := approvals[i].covers(req, now)
		before := len(open)
		for _, item := range items {
			delete(open, item)
		}
		if newest == nil && (all || len(open) < before) {
			newest = &approvals[i]
		}
		if all || newest != nil && len(open) == 0 {
			return newest.ReleaseApproval, true
		}
	}
	return store.ReleaseApproval{}, false
}

// asksMoreThan says whether the reading needs an approval for something that
// shown, an earlier reading of the same fold, did not hold.
func (now reading) asksMoreThan(shown reading) bool {
	seen := decided{ReleaseApproval: store.ReleaseApproval{MergedSha: shown.sha}, given: givenOn(shown, func(Requirement) bool { return true })}
	return slices.ContainsFunc(now.reqs, func(req Requirement) bool {
		_, ok := satisfies([]decided{seen}, req, now)
		return !ok
	})
}

// changeItems are a fold's changes matching match: each path with the hash of
// its change, its modes and its blobs before and after (qits-5125, qits-6232).
// A file changed again, or changed the same way on top of another content, is
// another item; a main that moved elsewhere does not matter. nil when the
// changes cannot be told whole: a cut-off list, or a side whose blob is not
// named.
func changeItems(changes githost.Changes, match func(githost.FileChange) bool) []string {
	if changes.Truncated {
		return nil
	}
	items := []string{}
	for _, f := range changes.Files {
		if !match(f) {
			continue
		}
		if f.OldSha == nil && f.ChangeType != "ADDED" || f.NewSha == nil && f.ChangeType != "DELETED" {
			return nil
		}
		raw, err := json.Marshal(f)
		if err != nil {
			return nil
		}
		sum := sha256.Sum256(raw)
		items = append(items, f.Path+" "+hex.EncodeToString(sum[:]))
	}
	return items
}

// configItems are a fold's changes under .config/qits/.
func configItems(changes githost.Changes) []string {
	return changeItems(changes, func(f githost.FileChange) bool {
		return strings.HasPrefix(f.Path, configDir) || f.OldPath != nil && strings.HasPrefix(*f.OldPath, configDir)
	})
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
// recorded at another fold of r that the carry policy keeps. It and countingAt,
// which it asks, are the only readers of a request's decisions for a gate, a
// view or a new decision.
func (s *Service) decisionsAt(ctx context.Context, q *store.Queries, r store.ReleaseRequest, sha string) ([]decided, error) {
	rows, err := q.ListApprovalsStanding(ctx, store.ListApprovalsStandingParams{RequestID: r.ID, MergedSha: sha})
	if err != nil {
		return nil, err
	}
	return s.countingAt(ctx, r, sha, rows)
}

// countingAt are those of r's stored decisions, oldest first, that count on
// its fold sha.
func (s *Service) countingAt(ctx context.Context, r store.ReleaseRequest, sha string, rows []store.ReleaseApproval) ([]decided, error) {
	policy := s.carryPolicy()
	past := r.State == Released || slices.Contains(EndedStates, r.State)
	out := make([]decided, 0, len(rows))
	for _, a := range rows {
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
		d := decided{ReleaseApproval: a, past: past}
		if a.Given != nil {
			if err := json.Unmarshal(a.Given, &d.given); err != nil {
				return nil, fmt.Errorf("what approval %s was given on: %w", a.ID, err)
			}
		}
		out = append(out, d)
	}
	return out, nil
}

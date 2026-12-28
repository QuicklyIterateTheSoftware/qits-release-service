package requests

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/enum"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// Approval and decline, with the rules of the Java ReleaseRequests.decide
// (qits-projects-service domain/.../control/ReleaseRequests.java:2917-3113).
// A decision names one fold (mergedSha). A SHA decision counts only for it:
// a new fold reads WAITING again, and nothing is deleted. A REQUEST approval
// (qits-4032, carry.go) counts at every later fold too, while the
// ApprovalCarryPolicy keeps it. Either answers what it was given on alone: a
// new requirement, or a new path in one, asks again (qits-5220).
//
// Where this differs from Java, it is stricter:
//   - {repoId} is checked: Java ignores it for a uuid (C:589, 633, 675, 701).
//   - The platform's delivery desk is admitted, in every project, where the .config/qits/project.yml
//     of the platform's own project
//     enables front_desk.delivery and lists the requirement in approves (matching Java
//     ProjectConfig.DeliverySettings). A desk's decline is always 403.

// decidable are the states a fold may be decided in (Java UNRELEASED less
// READY, RRR:54-60); READY and WITHDRAWN answer 409.
var decidable = []string{Queued, Pending, Folded, Conflicted, SourceMissing, Rejected}

// Decide records a SHA approval or decline of the fold mergedSha names.
func (s *Service) Decide(ctx context.Context, repoID, ref, decision, mergedSha string, note *string, c Caller) (View, error) {
	return s.DecideKind(ctx, repoID, ref, decision, apigen.ApprovalKindSha.String(), mergedSha, note, c)
}

// DecideKind records an approval or a decline of the fold mergedSha names,
// of the kind asked: SHA (or empty) holds for that fold, REQUEST for every
// later fold of the request too. A decline is SHA only. CurrentFold names the
// fold the request is on now; leaving mergedSha out is refused. The fold's own
// sha is stored and answered.
func (s *Service) DecideKind(ctx context.Context, repoID, ref, decision, kind, mergedSha string, note *string, c Caller) (View, error) {
	verb := "approve"
	if decision == DecisionDeclined {
		verb = "decline"
	}
	kind, err := approvalKind(kind, decision)
	if err != nil {
		return View{}, err
	}
	a, ok := c.approverOf()
	if !ok {
		return View{}, refuse(http.StatusForbidden, "Only a verified approver may make this decision: a person's own sign-in, "+
			"an admin agent's token, the delivery desk's token or a workspace agent's token. This bearer proves none of them.")
	}
	mergedSha = strings.TrimSpace(mergedSha)
	if mergedSha == "" {
		return View{}, refuse(http.StatusBadRequest, "State the mergedSha you are about to %s; a decision names a fold.", verb)
	}
	q := s.queries()
	r, err := resolve(ctx, q, repoID, ref)
	if err != nil {
		return View{}, err
	}
	if err := c.admitRequest(ctx, q, ruleDecide, r, ""); err != nil {
		return View{}, err
	}
	if err := decidableNow(r, verb); err != nil {
		return View{}, err
	}
	if r.MergedSha == nil {
		return View{}, refuse(http.StatusConflict, "Release request %s has not been folded yet, so there is no content to %s.", r.QualifiedID, verb)
	}
	if strings.EqualFold(mergedSha, CurrentFold) {
		mergedSha = *r.MergedSha
	}
	// shown is the list the caller could read before it decided.
	shown, err := readingAt(ctx, q, r.ID, *r.MergedSha)
	if err != nil {
		return View{}, err
	}
	if err := s.refreshRequirements(ctx, r, *r.MergedSha); err != nil {
		return View{}, err
	}
	var box outbox
	err = s.act(ctx, r, c, func(q *store.Queries) error {
		cur, err := q.GetRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		if err := decidableNow(cur, verb); err != nil {
			return err
		}
		if cur.MergedSha == nil || *cur.MergedSha != *r.MergedSha {
			return refuse(http.StatusConflict, "Release request %s moved while its requirements were read; re-read it and %s the fold it is on.", r.QualifiedID, verb)
		}
		// The list judged, and copied onto the approval, is the one that stands
		// under the lock: a pass or another replica may have replaced it.
		needs, err := readingAt(ctx, q, r.ID, *cur.MergedSha)
		if err != nil {
			return err
		}
		if needs == nil {
			return refuse(http.StatusConflict, "The approval requirements of release request %s are not read yet; %s it again shortly.", r.QualifiedID, verb)
		}
		reqs := needs.reqs
		// An unresolved review thread blocks approval (qits-3639), read
		// under the lock that resolving takes too.
		if decision == DecisionApproved {
			open, err := unresolvedOf(ctx, q, r.ID)
			if err != nil {
				return err
			}
			if len(open) > 0 {
				return &Problem{Status: http.StatusConflict, ErrorCode: CodeThreadsUnresolved, Message: fmt.Sprintf(
					"Release request %s has %s; resolve them before approving: %s.", r.QualifiedID, unresolvedReason(len(open)), strings.Join(open, "; "))}
			}
		}
		if len(reqs) == 0 {
			return refuse(http.StatusConflict, "Release request %s needs no approval, so there is nothing here to %s.", r.QualifiedID, verb)
		}
		if mergedSha != *cur.MergedSha {
			return refuse(http.StatusConflict, "Release request %s is on %s now, not %s; re-read it and %s the fold you are looking at.",
				r.QualifiedID, *cur.MergedSha, mergedSha, verb)
		}
		if decision == DecisionApproved && shown != nil && needs.asksMoreThan(*shown) {
			return refuse(http.StatusConflict, "The approval requirements of release request %s were read again, as main moved, and hold more than before; re-read it and %s what it lists now.",
				r.QualifiedID, verb)
		}
		decisions, err := s.decisionsAt(ctx, q, cur, mergedSha)
		if err != nil {
			return err
		}
		authors, err := authorsOf(ctx, q, cur)
		if err != nil {
			return err
		}
		st := standingOf(*needs, decisions, authors)
		held, err := a.heldOn(ctx, q, cur)
		if err != nil {
			return err
		}
		consider := reqs
		if decision == DecisionApproved {
			if st.state == ApprovalApproved && !liftsOwnDecline(decisions, a.name) {
				return refuse(http.StatusConflict, "Every approval requirement of release request %s at %s is satisfied already, so there is nothing to approve.",
					r.QualifiedID, short(mergedSha))
			}
			consider = st.openReqs()
			if liftsOwnDecline(decisions, a.name) {
				consider = reqs
			}
		}
		var admitted []Requirement
		for _, req := range consider {
			if qualifies(req, held, a.names(), authors) {
				admitted = append(admitted, req)
			}
		}
		if decision == DecisionDeclined && c.approvingDesk() {
			return refuse(http.StatusForbidden, "The delivery desk does not decline; it files an issue for the owner.")
		}
		if len(admitted) == 0 {
			return refuse(http.StatusForbidden, "%s", mayNot(verb, cur, mergedSha, consider, held, a.names(), authors))
		}
		made := decided{ReleaseApproval: store.ReleaseApproval{ID: newID(), RequestID: r.ID, MergedSha: mergedSha, Decision: decision,
			Actor: a.name, Roles: held, Note: note, DecidedAt: now(), Kind: kind, ActorAgentID: c.agentID()}}
		if decision == DecisionApproved {
			made.given = givenOn(*needs, func(req Requirement) bool { return qualifies(req, held, a.names(), authors) })
			if made.Given, err = json.Marshal(made.given); err != nil {
				return err
			}
		}
		if err := q.InsertApproval(ctx, store.InsertApprovalParams(made.ReleaseApproval)); err != nil {
			return err
		}
		// The requirements already announced on this fold move at once
		// (Java ApprovalNotices.reconcile, gateReached=false).
		st = standingOf(*needs, append(decisions, made), authors)
		return s.reconcile(ctx, q, cur, reqs, st, authors, &box)
	})
	if err != nil {
		return View{}, err
	}
	box.send(ctx)
	if err := s.Evaluate(ctx, r.ID); err != nil && !errors.Is(err, ErrGithost) {
		return View{}, err
	}
	return s.view(ctx, r.ID)
}

// decidableNow refuses a request whose fold may not be decided.
func decidableNow(r store.ReleaseRequest, verb string) error {
	switch {
	case r.State == Ready:
		return refuse(http.StatusConflict, "Release request %s has passed its gates and is being released; there is nothing left to %s.", r.QualifiedID, verb)
	case !slices.Contains(decidable, r.State):
		return refuse(http.StatusConflict, "Release request %s is already %s; a request that has concluded cannot be %s.", r.QualifiedID, r.State, past(verb))
	}
	return nil
}

func past(verb string) string { return verb + "d" }

// liftsOwnDecline says whether actor's newest decision on the fold is a
// decline: approving then lifts it, though every requirement is satisfied.
// As in Java (ReleaseRequests.java:2993-2998), the actor's name alone is
// compared, not its aliases.
func liftsOwnDecline(decisions []decided, actor string) bool {
	for i := len(decisions) - 1; i >= 0; i-- {
		if decisions[i].Actor == actor {
			return decisions[i].Decision == DecisionDeclined
		}
	}
	return false
}

// mayNot is the 403 sentence: what the open requirements admit and what
// the caller holds (Java ReleaseRequests.java:3078-3113).
func mayNot(verb string, r store.ReleaseRequest, sha string, reqs []Requirement, held, names, authors []string) string {
	var parts []string
	for _, req := range reqs {
		p := req.ID + " (" + req.Reason + ") admits " + strings.Join(req.Admits, ", ")
		if req.ExcludesAuthors {
			p += ", not the request's authors"
		}
		parts = append(parts, p)
	}
	holds := "no approval role"
	if len(held) > 0 {
		holds = strings.Join(held, ", ")
	}
	msg := fmt.Sprintf("You may not %s release request %s at %s: its open approval requirements are %s. You hold %s",
		verb, r.QualifiedID, short(sha), strings.Join(parts, "; "), holds)
	if !adminHeld(held) && slices.ContainsFunc(names, func(n string) bool { return slices.Contains(authors, n) }) {
		msg += ", and you are one of the request's authors"
	}
	return msg + "."
}

// reconcile moves the requirements already announced on the fold to
// SATISFIED or DECLINED; one never announced waits for the gate.
func (s *Service) reconcile(ctx context.Context, q *store.Queries, r store.ReleaseRequest, reqs []Requirement, st standing, authors []string, box *outbox) error {
	announced, err := q.ListNoticesAt(ctx, store.ListNoticesAtParams{RequestID: r.ID, Sha: *r.MergedSha})
	if err != nil {
		return err
	}
	for _, req := range reqs {
		if !slices.Contains(announced, req.ID) {
			continue
		}
		state := ""
		switch {
		case st.declinedR[req.ID]:
			state = noticeDeclined
		case st.satisfied[req.ID].Actor != "":
			state = noticeSatisfied
		default:
			continue
		}
		if err := s.announceRequirement(ctx, q, r, *r.MergedSha, req, state, authors, box); err != nil {
			return err
		}
	}
	return nil
}

// Eligibility is who reads and what they may decide (Java
// ApprovalEligibilityDto).
type Eligibility = apigen.ApprovalEligibilityDto

// EligibilityOf answers the caller's approval roles on the request and
// the requirements of its fold it qualifies for, open or satisfied (Java
// ReleaseRequests.java:3513-3557). A fold whose requirements are not read
// yet lists none.
func (s *Service) EligibilityOf(ctx context.Context, repoID, ref string, c Caller) (Eligibility, error) {
	q := s.queries()
	r, err := resolve(ctx, q, repoID, ref)
	if err != nil {
		return Eligibility{}, err
	}
	e := Eligibility{HeldRoles: []string{}, EligibleRequirementIds: []string{}, UnresolvedThreads: []string{}, Viewer: nil}
	if c.Principal != "" {
		e.Viewer = ptr(c.Principal)
	}
	if err := threadsEligibility(ctx, q, r, c, &e); err != nil {
		return e, err
	}
	a, ok := c.approverOf()
	if !ok {
		return e, nil
	}
	e.Viewer = ptr(a.name)
	if e.HeldRoles, err = a.heldOn(ctx, q, r); err != nil {
		return e, err
	}
	if r.MergedSha == nil {
		return e, nil
	}
	rows, err := q.ListRequirements(ctx, store.ListRequirementsParams{RequestID: r.ID, Sha: *r.MergedSha})
	if err != nil {
		return e, err
	}
	authors, err := authorsOf(ctx, q, r)
	if err != nil {
		return e, err
	}
	for _, row := range rows {
		req := Requirement{ID: row.RequirementID, Admits: row.Admits, ExcludesAuthors: row.ExcludesAuthors}
		if qualifies(req, e.HeldRoles, a.names(), authors) {
			e.EligibleRequirementIds = append(e.EligibleRequirementIds, req.ID)
		}
	}
	return e, nil
}

// ApprovalView is one decision (Java ReleaseRequestApprovalDto).
type ApprovalView = apigen.ReleaseRequestApprovalDto

// Approvals answers the request's decisions, newest first.
func (s *Service) Approvals(ctx context.Context, repoID, ref string) ([]ApprovalView, error) {
	q := s.queries()
	r, err := resolve(ctx, q, repoID, ref)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListApprovals(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	out := make([]ApprovalView, 0, len(rows))
	for _, a := range rows {
		roles := a.Roles
		if len(roles) == 0 {
			roles = []string{rolePerson}
		}
		out = append(out, ApprovalView{ID: a.ID, MergedSha: a.MergedSha, Decision: a.Decision, Actor: a.Actor, ActorAgentID: a.ActorAgentID, Note: a.Note,
			DecidedAt: events.Raw(a.DecidedAt), Roles: roles, Kind: enum.Of(apigen.ParseApprovalKind, a.Kind)})
	}
	return out, nil
}

// newID is a random UUID (version 4).
func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

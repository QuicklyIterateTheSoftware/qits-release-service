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

	"github.com/jackc/pgx/v5"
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
	if decision == DecisionDeclined {
		if err := decidableNow(r, verb); err != nil {
			return View{}, err
		}
	} else {
		if err := untaggedOpenNow(ctx, q, r, verb); err != nil {
			return View{}, err
		}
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
		if decision == DecisionDeclined {
			if err := decidableNow(cur, verb); err != nil {
				return err
			}
		} else {
			if err := untaggedOpenNow(ctx, q, cur, verb); err != nil {
				return err
			}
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
		if decision == DecisionDeclined && len(reqs) == 0 {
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
		if decision == DecisionApproved && len(reqs) == 0 {
			if len(held) == 0 {
				return refuse(http.StatusForbidden, "You may not approve release request %s at %s: you hold no approval role on this request.",
					r.QualifiedID, short(mergedSha))
			}
			if curKind, _ := preApprovalOf(decisions); curKind != nil {
				if *curKind == apigen.ApprovalKindRequest {
					return refuse(http.StatusConflict, "Release request %s is already approved for the whole request, so there is nothing to approve.",
						r.QualifiedID)
				}
				if kind != apigen.ApprovalKindRequest.String() {
					return refuse(http.StatusConflict, "Release request %s at %s is already approved, so there is nothing to approve.",
						r.QualifiedID, short(mergedSha))
				}
			}
		} else {
			consider := reqs
			if decision == DecisionApproved {
				if st.state == ApprovalApproved && !liftsOwnDecline(decisions, a.name) {
					if kind != apigen.ApprovalKindRequest.String() {
						return refuse(http.StatusConflict, "Every approval requirement of release request %s at %s is satisfied already, so there is nothing to approve.",
							r.QualifiedID, short(mergedSha))
					}
					var upgradable []Requirement
					for _, req := range reqs {
						if st.satisfied[req.ID].Kind != apigen.ApprovalKindRequest.String() {
							upgradable = append(upgradable, req)
						}
					}
					if len(upgradable) == 0 {
						return refuse(http.StatusConflict, "Every approval requirement of release request %s at %s is satisfied already, so there is nothing to approve.",
							r.QualifiedID, short(mergedSha))
					}
					consider = upgradable
				} else {
					consider = st.openReqs()
					if liftsOwnDecline(decisions, a.name) {
						consider = reqs
					}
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
		}
		made := decided{ReleaseApproval: store.ReleaseApproval{ID: newID(), RequestID: r.ID, MergedSha: mergedSha, Decision: decision,
			Actor: a.name, Roles: held, Note: note, DecidedAt: now(), Kind: kind, ActorAgentID: c.agentID()}}
		if decision == DecisionApproved {
			made.given = givenOn(*needs, func(req Requirement) bool { return qualifies(req, held, a.names(), authors) })
			if made.Given, err = json.Marshal(made.given); err != nil {
				return err
			}
		}
		if err := q.InsertApproval(ctx, store.InsertApprovalParams{
			ID: made.ID, RequestID: made.RequestID, MergedSha: made.MergedSha, Decision: made.Decision,
			Actor: made.Actor, Roles: made.Roles, Note: made.Note, DecidedAt: made.DecidedAt,
			Kind: made.Kind, Given: made.Given, ActorAgentID: made.ActorAgentID,
		}); err != nil {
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

// RevokeApproval revokes active approvals counting on the request's current
// fold (qits-6100) without deleting history rows. Admins revoke all active
// approvals on the fold; non-admin approvers revoke only their own.
func (s *Service) RevokeApproval(ctx context.Context, repoID, ref string, c Caller) (View, error) {
	a, ok := c.approverOf()
	if !ok {
		return View{}, refuse(http.StatusForbidden, "Only a verified approver may revoke an approval: a person's own sign-in, "+
			"an admin agent's token, the delivery desk's token or a workspace agent's token. This bearer proves none of them.")
	}
	q := s.queries()
	r, err := resolve(ctx, q, repoID, ref)
	if err != nil {
		return View{}, err
	}
	if err := c.admitRequest(ctx, q, ruleDecide, r, ""); err != nil {
		return View{}, err
	}
	if err := untaggedOpenNow(ctx, q, r, "revoke"); err != nil {
		return View{}, err
	}
	err = s.act(ctx, r, c, func(q *store.Queries) error {
		cur, err := q.GetRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		if err := untaggedOpenNow(ctx, q, cur, "revoke"); err != nil {
			return err
		}
		sha := text(cur.MergedSha)
		rows, err := q.ListApprovalsStanding(ctx, store.ListApprovalsStandingParams{RequestID: cur.ID, MergedSha: sha})
		if err != nil {
			return err
		}
		decisions, err := s.countingAt(ctx, cur, sha, rows)
		if err != nil {
			return err
		}
		active := activeApprovals(decisions)
		if len(active) == 0 {
			return refuse(http.StatusConflict, "Release request %s has no active approval to revoke.", cur.QualifiedID)
		}
		var toRevoke []decided
		if c.Admin() {
			toRevoke = active
		} else {
			callerAgentID := c.agentID()
			for _, d := range active {
				if ownsApproval(d.ReleaseApproval, a, callerAgentID) {
					toRevoke = append(toRevoke, d)
				}
			}
			if len(toRevoke) == 0 {
				return refuse(http.StatusForbidden, "You may not revoke approvals given by others on release request %s; only an admin may revoke another approver's approval.", cur.QualifiedID)
			}
		}
		var needs *reading
		var authors []string
		var before standing
		if cur.MergedSha != nil {
			if needs, err = readingAt(ctx, q, cur.ID, *cur.MergedSha); err != nil {
				return err
			}
			if needs != nil && len(needs.reqs) > 0 {
				if authors, err = authorsOf(ctx, q, cur); err != nil {
					return err
				}
				before = standingOf(*needs, decisions, authors)
			}
		}
		ids := make([]string, len(toRevoke))
		for i, d := range toRevoke {
			ids[i] = d.ID
		}
		if _, err := q.RevokeApprovals(ctx, store.RevokeApprovalsParams{
			RevokedAt:        now(),
			RevokedBy:        a.name,
			RevokedByAgentID: c.agentID(),
			RequestID:        cur.ID,
			Ids:              ids,
		}); err != nil {
			return err
		}
		if cur.MergedSha != nil && needs != nil && len(needs.reqs) > 0 {
			afterDecisions, err := s.decisionsAt(ctx, q, cur, *cur.MergedSha)
			if err != nil {
				return err
			}
			after := standingOf(*needs, afterDecisions, authors)
			var reopened []string
			for _, req := range needs.reqs {
				if before.satisfied[req.ID].Actor != "" && after.satisfied[req.ID].Actor == "" {
					reopened = append(reopened, req.ID)
				}
			}
			if len(reopened) > 0 {
				if err := q.ForgetNotices(ctx, store.ForgetNoticesParams{
					RequestID:      cur.ID,
					Sha:            *cur.MergedSha,
					RequirementIds: reopened,
					States:         []string{noticeSatisfied},
				}); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return View{}, err
	}
	if err := s.Evaluate(ctx, r.ID); err != nil && !errors.Is(err, ErrGithost) {
		return View{}, err
	}
	return s.view(ctx, r.ID)
}

// untaggedOpenNow refuses a request that is no longer open or has already been
// tagged (qits-6100).
func untaggedOpenNow(ctx context.Context, q *store.Queries, r store.ReleaseRequest, verb string) error {
	if !slices.Contains(OpenStates, r.State) {
		if verb == "revoke" {
			return refuse(http.StatusConflict, "Release request %s is already %s; a request that has concluded cannot have its approval revoked.", r.QualifiedID, r.State)
		}
		return refuse(http.StatusConflict, "Release request %s is already %s; a request that has concluded cannot be %s.", r.QualifiedID, r.State, past(verb))
	}
	if r.Version != nil {
		if verb == "revoke" {
			return refuse(http.StatusConflict, "Release request %s is already tagged as %s; a tagged request cannot have its approval revoked.", r.QualifiedID, *r.Version)
		}
		return refuse(http.StatusConflict, "Release request %s is already tagged as %s; a tagged request cannot be %s.", r.QualifiedID, *r.Version, past(verb))
	}
	rel, err := currentRelease(ctx, q, r)
	if err == nil && (rel.TaggedAt != nil || rel.ReleaseSha != nil) {
		if verb == "revoke" {
			return refuse(http.StatusConflict, "Release request %s is already tagged as %s; a tagged request cannot have its approval revoked.", r.QualifiedID, rel.Version)
		}
		return refuse(http.StatusConflict, "Release request %s is already tagged as %s; a tagged request cannot be %s.", r.QualifiedID, rel.Version, past(verb))
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return nil
}

// ownsApproval reports whether approver a (with optional agentID) recorded d.
func ownsApproval(d store.ReleaseApproval, a approver, agentID *string) bool {
	if agentID != nil && *agentID != "" && d.ActorAgentID != nil && *d.ActorAgentID == *agentID {
		return true
	}
	return slices.Contains(a.names(), d.Actor)
}

// activeApprovals returns the APPROVED decisions that still count (not
// superseded by a later DECLINED decision from the same actor), oldest first.
func activeApprovals(decisions []decided) []decided {
	counting := map[string][]int{}
	for i, d := range decisions {
		had, seen := counting[d.Actor]
		if d.Decision == DecisionDeclined || seen && decisions[had[len(had)-1]].Decision == DecisionDeclined {
			had = nil
		}
		counting[d.Actor] = append(had, i)
	}
	kept := make([]bool, len(decisions))
	for _, idxs := range counting {
		for _, i := range idxs {
			if decisions[i].Decision == DecisionApproved {
				kept[i] = true
			}
		}
	}
	var out []decided
	for i, d := range decisions {
		if kept[i] {
			out = append(out, d)
		}
	}
	return out
}

// preApprovalOf returns the active approval kind (REQUEST if any active
// counting REQUEST approval exists, else SHA if any active SHA approval
// exists) and the newest matching approval row for metadata display.
func preApprovalOf(decisions []decided) (*apigen.ApprovalKind, *store.ReleaseApproval) {
	active := activeApprovals(decisions)
	if len(active) == 0 {
		return nil, nil
	}
	var newestReq, newestSha *store.ReleaseApproval
	for i := range active {
		d := &active[i].ReleaseApproval
		if d.Kind == apigen.ApprovalKindRequest.String() {
			newestReq = d
		} else {
			newestSha = d
		}
	}
	if newestReq != nil {
		return ptr(apigen.ApprovalKindRequest), newestReq
	}
	return ptr(apigen.ApprovalKindSha), newestSha
}

// satisfiedKindOf returns REQUEST if st is APPROVED and every requirement is
// satisfied by a REQUEST approval, SHA if st is APPROVED otherwise, and nil
// when WAITING or DECLINED.
func satisfiedKindOf(st standing) *apigen.ApprovalKind {
	if st.state != ApprovalApproved || len(st.reqs) == 0 {
		return nil
	}
	for _, req := range st.reqs {
		if st.satisfied[req.ID].Kind != apigen.ApprovalKindRequest.String() {
			return ptr(apigen.ApprovalKindSha)
		}
	}
	return ptr(apigen.ApprovalKindRequest)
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
			DecidedAt: events.Raw(a.DecidedAt), Roles: roles, Kind: enum.Of(apigen.ParseApprovalKind, a.Kind),
			RevokedAt: instantOf(a.RevokedAt), RevokedBy: a.RevokedBy, RevokedByAgentID: a.RevokedByAgentID})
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

package requests_test

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

func kindOf(k *apigen.ApprovalKind) string {
	if k == nil {
		return ""
	}
	return k.String()
}

// Pre-approval when no approval requirement is open yet (qits-6100): eligible
// approvers can approve a fold (SHA) or whole request (REQUEST), upgrade
// SHA -> REQUEST, and revoke; approvalState stays NOT_REQUIRED and
// approvalRequired stays false, while a new requirement introduced later still
// asks for approval (qits-5220).
func TestPreApprovalAndUpgradeWithoutRequirements(t *testing.T) {
	_, s, gh, _ := gated(t)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	sha := *v.MergedSha

	// Before any approval: approvedKind is nil.
	if v.ApprovedKind != nil || v.ApprovalRequired {
		t.Fatalf("initial: kind=%v req=%v", v.ApprovedKind, v.ApprovalRequired)
	}

	// Pre-approve the current fold (SHA) while build has not finished yet.
	note1 := "looks good"
	v, err := s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, apigen.ApprovalKindSha.String(), sha, &note1, alice)
	if err != nil {
		t.Fatalf("pre-approve SHA: %v", err)
	}
	if v.ApprovalRequired || text(v.ApprovalState) != requests.ApprovalNotRequired ||
		kindOf(v.ApprovedKind) != "SHA" || text(v.ApprovedBy) != "alice" || text(v.ApprovalNote) != note1 || v.ApprovedAt == nil {
		t.Fatalf("after SHA pre-approval: req=%v state=%q kind=%q by=%q note=%q at=%v",
			v.ApprovalRequired, text(v.ApprovalState), kindOf(v.ApprovedKind), text(v.ApprovedBy), text(v.ApprovalNote), v.ApprovedAt)
	}

	// Duplicate SHA approval is refused (409).
	_, err = s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, apigen.ApprovalKindSha.String(), sha, nil, bob)
	refusal(t, err, http.StatusConflict, "already approved")

	// Upgrade SHA -> REQUEST is allowed and updates approvedKind and metadata.
	note2 := "carry forward"
	v, err = s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, apigen.ApprovalKindRequest.String(), sha, &note2, bob)
	if err != nil {
		t.Fatalf("upgrade SHA -> REQUEST: %v", err)
	}
	if v.ApprovalRequired || text(v.ApprovalState) != requests.ApprovalNotRequired ||
		kindOf(v.ApprovedKind) != "REQUEST" || text(v.ApprovedBy) != "bob" || text(v.ApprovalNote) != note2 {
		t.Fatalf("after REQUEST upgrade: req=%v state=%q kind=%q by=%q note=%q",
			v.ApprovalRequired, text(v.ApprovalState), kindOf(v.ApprovedKind), text(v.ApprovedBy), text(v.ApprovalNote))
	}

	// Duplicate REQUEST or narrower SHA after REQUEST is refused (409).
	_, err = s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, apigen.ApprovalKindRequest.String(), sha, nil, alice)
	refusal(t, err, http.StatusConflict, "whole request")
	_, err = s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, apigen.ApprovalKindSha.String(), sha, nil, alice)
	refusal(t, err, http.StatusConflict, "whole request")

	// Refold without evaluating yet (needs == nil on new fold): carried REQUEST
	// pre-approval is still exposed via approvedKind and approvedBy!
	v = refold(t, s, gh, v, "ticket/qits-1", "src/app.go")
	if kindOf(v.ApprovedKind) != "REQUEST" || text(v.ApprovedBy) != "bob" || v.ApprovalState != nil {
		t.Fatalf("refolded before reading requirements: kind=%q by=%q state=%v", kindOf(v.ApprovedKind), text(v.ApprovedBy), v.ApprovalState)
	}

	// qits-5220 safety: introducing a new requirement (.config/qits/) on refold
	// is NOT covered by a pre-approval whose given.requirements was [].
	v = refold(t, s, gh, v, "ticket/qits-1", ".config/qits/release.yml")
	verdict(t, s, v, requests.VerdictGreen, "")
	v = evaluate(t, s, v)
	if v.State != requests.Folded || !v.ApprovalRequired || text(v.ApprovalState) != requests.ApprovalWaiting || v.ApprovedKind != nil {
		t.Fatalf("new requirement after pre-approval: state=%s req=%v appState=%q kind=%q",
			v.State, v.ApprovalRequired, text(v.ApprovalState), kindOf(v.ApprovedKind))
	}

	// Withdraw v so w opens as a fresh 0-requirement request.
	if _, err := s.Withdraw(ctx, repo, v.ID, "done", system); err != nil {
		t.Fatal(err)
	}
	// Revoking a 0-requirement pre-approval on a READY request leaves it READY
	// with approvedKind cleared.
	w := open(t, s, branch(gh, "ticket/qits-2")).Request
	verdict(t, s, w, requests.VerdictGreen, "")
	w = evaluate(t, s, w)
	if w.State != requests.Ready {
		t.Fatalf("expected READY, got %s", w.State)
	}
	w, err = s.DecideKind(ctx, repo, w.ID, requests.DecisionApproved, apigen.ApprovalKindSha.String(), *w.MergedSha, nil, alice)
	if err != nil || w.State != requests.Ready || kindOf(w.ApprovedKind) != "SHA" {
		t.Fatalf("pre-approve on READY: %v state=%s kind=%q", err, w.State, kindOf(w.ApprovedKind))
	}
	w, err = s.RevokeApproval(ctx, repo, w.ID, alice)
	if err != nil || w.State != requests.Ready || w.ApprovedKind != nil || w.ApprovedBy != nil {
		t.Fatalf("revoke 0-req pre-approval on READY: %v state=%s kind=%q by=%v", err, w.State, kindOf(w.ApprovedKind), w.ApprovedBy)
	}
}

// Upgrade SHA -> REQUEST when requirements exist (including while READY and by
// a second eligible approver), followed by revocation moving READY -> FOLDED,
// re-emitting ApprovalRequirementChanged (OPEN) and ReleaseRequestStateChanged,
// and preserving revoked audit history.
func TestUpgradeAndRevokeWithRequirements(t *testing.T) {
	env, s, gh, _ := gated(t)
	gh.SetFile(repo, ".config/qits/release-requests.yml", "manual-review: true\n")
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	sha := *v.MergedSha
	verdict(t, s, v, requests.VerdictGreen, "")
	v = evaluate(t, s, v)
	if v.State != requests.Folded || text(v.ApprovalState) != requests.ApprovalWaiting || v.ApprovedKind != nil {
		t.Fatalf("initial waiting: state=%s appState=%q kind=%q", v.State, text(v.ApprovalState), kindOf(v.ApprovedKind))
	}

	// Approve at SHA -> READY, approvedKind = SHA.
	v, err := s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, apigen.ApprovalKindSha.String(), sha, nil, alice)
	if err != nil || v.State != requests.Ready || kindOf(v.ApprovedKind) != "SHA" {
		t.Fatalf("SHA approve: %v state=%s kind=%q", err, v.State, kindOf(v.ApprovedKind))
	}

	// Duplicate SHA on READY is 409.
	_, err = s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, apigen.ApprovalKindSha.String(), sha, nil, bob)
	refusal(t, err, http.StatusConflict, "satisfied already")

	// Non-eligible agent cannot upgrade SHA -> REQUEST (403).
	_, err = s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, apigen.ApprovalKindRequest.String(), sha, nil, agent)
	refusal(t, err, http.StatusForbidden, "manual-review")

	// Second eligible approver (bob) upgrades SHA -> REQUEST while READY.
	v, err = s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, apigen.ApprovalKindRequest.String(), sha, nil, bob)
	if err != nil || v.State != requests.Ready || kindOf(v.ApprovedKind) != "REQUEST" ||
		text(v.ApprovedBy) != "bob" || v.ApprovalRequirements[0].SatisfiedBy == nil ||
		v.ApprovalRequirements[0].SatisfiedBy.Kind != apigen.ApprovalKindRequest {
		t.Fatalf("REQUEST upgrade: %v state=%s kind=%q by=%q reqs=%+v",
			err, v.State, kindOf(v.ApprovedKind), text(v.ApprovedBy), v.ApprovalRequirements)
	}

	// Duplicate REQUEST is 409.
	_, err = s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, apigen.ApprovalKindRequest.String(), sha, nil, alice)
	refusal(t, err, http.StatusConflict, "satisfied already")

	// Drain earlier events before revoking so we verify the exact revoke events.
	env.Bus.Take()

	// Admin (alice) revokes all active approvals (both alice's SHA and bob's REQUEST).
	v, err = s.RevokeApproval(ctx, repo, v.ID, alice)
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if v.State != requests.Folded || text(v.ApprovalState) != requests.ApprovalWaiting ||
		v.ApprovedKind != nil || v.ApprovedBy != nil || v.ApprovalRequirements[0].Satisfied ||
		gateOf(v, requests.KindApproval).State != requests.GatePending {
		t.Fatalf("after revoke: state=%s appState=%q kind=%q by=%v reqs=%+v gate=%+v",
			v.State, text(v.ApprovalState), kindOf(v.ApprovedKind), v.ApprovedBy, v.ApprovalRequirements, gateOf(v, requests.KindApproval))
	}

	// Verify events: ApprovalRequirementChanged (OPEN) and ReleaseRequestStateChanged (READY -> FOLDED).
	published := env.Bus.Take()
	var sawOpen, sawState bool
	for _, e := range published {
		if e.Name == events.NameApprovalRequirementChanged {
			if ev, ok := e.Payload.(events.ApprovalRequirementChanged); ok && ev.RequirementID == "manual-review" && ev.State == "OPEN" {
				sawOpen = true
			}
		}
		if e.Name == events.NameStateChanged {
			if ev, ok := e.Payload.(events.StateChanged); ok && ev.PreviousState == requests.Ready && ev.State == requests.Folded {
				sawState = true
			}
		}
	}
	if !sawOpen || !sawState {
		t.Fatalf("revoke events: sawOpen=%v sawState=%v events=%+v", sawOpen, sawState, published)
	}

	// Audit history is preserved with revokedAt / revokedBy populated on both rows.
	history, err := s.Approvals(ctx, repo, v.ID)
	if err != nil || len(history) != 2 {
		t.Fatalf("history: %v %+v", err, history)
	}
	for _, h := range history {
		if h.RevokedAt == nil || text(h.RevokedBy) != "alice" || h.RevokedByAgentID != nil {
			t.Fatalf("expected revoked by alice, got %+v", h)
		}
	}

	// Revoking again when no active approval remains answers 409.
	_, err = s.RevokeApproval(ctx, repo, v.ID, alice)
	refusal(t, err, http.StatusConflict, "no active approval")
}

// Revocation authorization: non-admin approvers (workspace agent, desk) may
// revoke only their own approvals (including across token renewals via agentId),
// getting 403 for others' approvals; admins (person, admin-agent) revoke all.
func TestRevokeAuthorization(t *testing.T) {
	_, s, gh, _ := gated(t)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	sha := *v.MergedSha

	// Agent A pre-approves with token 1 carrying agentOne.
	agentA1 := agent
	agentA1.Principal, agentA1.Subject, agentA1.AgentID = "tok-workspace-agent-a1", "tok-workspace-agent-a1", agentOne
	agentA1.Roles = []string{"qits:agent", "clients/tok-workspace-agent-a1"}
	v, err := s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, apigen.ApprovalKindSha.String(), sha, nil, agentA1)
	if err != nil || kindOf(v.ApprovedKind) != "SHA" {
		t.Fatalf("agent A approve: %v", err)
	}

	// Unverified caller (qits:system) gets 403.
	_, err = s.RevokeApproval(ctx, repo, v.ID, system)
	refusal(t, err, http.StatusForbidden, "verified approver")

	// Agent B (different non-admin agent) gets 403.
	agentB := agent
	agentB.Principal, agentB.Subject, agentB.AgentID = "tok-workspace-agent-b", "tok-workspace-agent-b", "00000000-0000-4000-8000-0000000000bb"
	agentB.Roles = []string{"qits:agent", "clients/tok-workspace-agent-b"}
	_, err = s.RevokeApproval(ctx, repo, v.ID, agentB)
	refusal(t, err, http.StatusForbidden, "only an admin")

	// Delivery desk (non-admin) also gets 403 for Agent A's approval.
	_, err = s.RevokeApproval(ctx, repo, v.ID, desk)
	refusal(t, err, http.StatusForbidden, "only an admin")

	// Agent A with a renewed token (new subject, same agentId) CAN revoke its own approval!
	agentA2 := agent
	agentA2.Principal, agentA2.Subject, agentA2.AgentID = "tok-workspace-agent-a2", "tok-workspace-agent-a2", agentOne
	agentA2.Roles = []string{"qits:agent", "clients/tok-workspace-agent-a2"}
	v, err = s.RevokeApproval(ctx, repo, v.ID, agentA2)
	if err != nil || v.ApprovedKind != nil {
		t.Fatalf("agent A renewed revoke: %v kind=%q", err, kindOf(v.ApprovedKind))
	}
	history, err := s.Approvals(ctx, repo, v.ID)
	if err != nil || len(history) != 1 || text(history[0].RevokedBy) != "tok-workspace-agent-a2" || text(history[0].RevokedByAgentID) != agentOne {
		t.Fatalf("revoked agentId audit: %v %+v", err, history)
	}

	// Delivery desk approves, then admin-agent (fox) revokes it and records fox's agentId.
	if _, err := s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, apigen.ApprovalKindRequest.String(), sha, nil, desk); err != nil {
		t.Fatalf("desk approve: %v", err)
	}
	v, err = s.RevokeApproval(ctx, repo, v.ID, fox)
	if err != nil || v.ApprovedKind != nil {
		t.Fatalf("admin-agent revoke: %v kind=%q", err, kindOf(v.ApprovedKind))
	}
	history, err = s.Approvals(ctx, repo, v.ID)
	if err != nil || len(history) != 2 || text(history[0].RevokedBy) != fox.Principal || text(history[0].RevokedByAgentID) != agentOne {
		t.Fatalf("admin-agent revoke audit: %v %+v", err, history)
	}
}

// State, fold-SHA, tagged-release, and unresolved-thread guards on approve and revoke.
func TestApproveAndRevokeStateAndTagGuards(t *testing.T) {
	_, s, gh, _ := gated(t)
	q := store.New(s.DB)

	// 1. No fold SHA (QUEUED) refuses approve with 409.
	gh.SetFile(repo, ".config/qits/release-requests.yml", "feature_freeze: 1\n")
	first := open(t, s, branch(gh, "ticket/qits-1")).Request
	queued := open(t, s, branch(gh, "ticket/qits-2")).Request
	if queued.State != requests.Queued || queued.MergedSha != nil {
		t.Fatalf("expected QUEUED without sha, got %s %v", queued.State, queued.MergedSha)
	}
	_, err := s.DecideKind(ctx, repo, queued.ID, requests.DecisionApproved, apigen.ApprovalKindSha.String(), requests.CurrentFold, nil, alice)
	refusal(t, err, http.StatusConflict, "not been folded")
	_, err = s.RevokeApproval(ctx, repo, queued.ID, alice)
	refusal(t, err, http.StatusConflict, "no active approval")
	if _, err := s.Withdraw(ctx, repo, queued.ID, "done", system); err != nil {
		t.Fatal(err)
	}

	// 2. Unresolved review thread blocks approve (409 THREADS_UNRESOLVED) even with 0 reqs,
	//    but revoking an existing approval while a thread is open still succeeds.
	sha := *first.MergedSha
	if _, err := s.DecideKind(ctx, repo, first.ID, requests.DecisionApproved, apigen.ApprovalKindSha.String(), sha, nil, alice); err != nil {
		t.Fatal(err)
	}
	th, err := s.StartThread(ctx, repo, first.ID, "fix this", nil, alice)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.DecideKind(ctx, repo, first.ID, requests.DecisionApproved, apigen.ApprovalKindRequest.String(), sha, nil, alice)
	var prob *requests.Problem
	if err == nil || !slices.Contains([]int{http.StatusConflict}, func() int {
		if p, ok := err.(*requests.Problem); ok {
			prob = p
			return p.Status
		}
		return 0
	}()) || prob.ErrorCode != requests.CodeThreadsUnresolved {
		t.Fatalf("expected THREADS_UNRESOLVED 409, got %v", err)
	}
	// Revoking while the thread is open works.
	if v, err := s.RevokeApproval(ctx, repo, first.ID, alice); err != nil || v.ApprovedKind != nil {
		t.Fatalf("revoke with open thread: %v kind=%q", err, kindOf(v.ApprovedKind))
	}

	// 3. Pre-tag FAILED (version == nil, untagged release row) allows approve & revoke;
	//    post-tag FAILED (tagged_at != nil or version != nil) refuses both with 409.
	now := time.Now()
	if err := q.SetRequestState(ctx, store.SetRequestStateParams{ID: first.ID, State: requests.Failed, UpdatedAt: now, AttemptStartedAt: now}); err != nil {
		t.Fatal(err)
	}
	// Resolve the thread so approve is allowed on pre-tag FAILED.
	resolved := true
	if _, err := s.SetResolved(ctx, repo, first.ID, th.ID, &resolved, alice); err != nil {
		t.Fatal(err)
	}
	if _, err := q.InsertRelease(ctx, store.InsertReleaseParams{
		RequestID: first.ID, FoldSha: sha, Mode: requests.ModeReal, Stage: requests.StageFailed,
		Version: "2026.1231.100000", Tag: "2026.1231.100000", Plan: []byte(`{}`), CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if v, err := s.DecideKind(ctx, repo, first.ID, requests.DecisionApproved, apigen.ApprovalKindSha.String(), sha, nil, alice); err != nil || kindOf(v.ApprovedKind) != "SHA" {
		t.Fatalf("pre-tag FAILED approve: %v kind=%q", err, kindOf(v.ApprovedKind))
	}
	// Mark release row tagged -> both approve and revoke answer 409.
	if _, err := s.DB.Exec(ctx, `update release_release set tagged_at = $2, release_sha = $3 where request_id = $1`, first.ID, now, sha); err != nil {
		t.Fatal(err)
	}
	_, err = s.DecideKind(ctx, repo, first.ID, requests.DecisionApproved, apigen.ApprovalKindRequest.String(), sha, nil, alice)
	refusal(t, err, http.StatusConflict, "tagged")
	_, err = s.RevokeApproval(ctx, repo, first.ID, alice)
	refusal(t, err, http.StatusConflict, "tagged")

	// 4. Concluded states (RELEASED, FINALIZED, WITHDRAWN, OBSOLETE) refuse both approve and revoke with 409.
	for _, state := range []string{requests.Released, requests.Finalized, requests.Withdrawn, requests.Obsolete} {
		if err := q.SetRequestState(ctx, store.SetRequestStateParams{ID: first.ID, State: state, UpdatedAt: now, AttemptStartedAt: now}); err != nil {
			t.Fatal(err)
		}
		_, err = s.DecideKind(ctx, repo, first.ID, requests.DecisionApproved, apigen.ApprovalKindRequest.String(), sha, nil, alice)
		refusal(t, err, http.StatusConflict, "concluded")
		_, err = s.RevokeApproval(ctx, repo, first.ID, alice)
		refusal(t, err, http.StatusConflict, "concluded")
	}
}

package requests

import (
	"context"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/enum"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/failures"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The gates as the Java DTO lists them: kind, label and position.
var gateOrder = []struct{ kind, label, position string }{
	{KindAutomations, "Automations", "pre-run-qa"},
	{KindUpstream, "Upstream releases", "pre-run-qa"},
	{KindBuild, "Build", "qa-publish"},
	{KindApproval, "Approval", "qa-publish"},
}

// gatesView fills v with the gates, the build verdict and the approval of
// r's fold, as the last evaluation stored them (f).
func (s *Service) gatesView(ctx context.Context, r store.ReleaseRequest, f gateFacts, v *View) error {
	v.QualityGates, v.ApprovalRequirements = []QualityGateView{}, []RequirementView{}
	at, ok := foldOf(r)
	if !ok {
		return nil
	}
	sha := at.sha
	verdict, found := f.verdicts[at]
	// What failed in the step that turned the verdict red (qits-4026).
	failed := []apigen.ReleaseStepFailureDto{}
	if found && verdict.State == VerdictRed && verdict.StepRunID != nil {
		if run, ok := f.steps[*verdict.StepRunID]; ok {
			failed = failures.Of(run.State == "FAILED", run.Failures)
		}
	}
	for _, g := range gateOrder {
		for _, row := range f.gates[at] {
			if row.Kind == g.kind {
				gate := QualityGateView{Kind: g.kind, Label: g.label, Position: g.position,
					State: row.State, Detail: row.Detail, Checks: checksOf(row),
					RunID: nil, Link: nil, Failures: []apigen.ReleaseStepFailureDto{}}
				if g.kind == KindBuild && row.State == GateFailed {
					gate.Failures = failed
				}
				v.QualityGates = append(v.QualityGates, gate)
			}
		}
	}
	if found {
		v.BuildVerdict = &VerdictView{Sha: sha, State: verdict.State, Reason: verdict.Reason, StepRunID: verdict.StepRunID,
			Detail: verdict.Detail, Failures: failed, UpdatedAt: events.Raw(verdict.UpdatedAt)}
	}
	decisions, err := s.countingAt(ctx, r, sha, f.approvals[r.ID])
	if err != nil {
		return err
	}
	needs := f.readings[at]
	if needs == nil {
		if kind, newest := preApprovalOf(decisions); kind != nil {
			v.ApprovedKind = kind
			v.ApprovedBy, v.ApprovedByAgentID, v.ApprovedAt, v.ApprovalNote = &newest.Actor, newest.ActorAgentID, events.Raw(newest.DecidedAt), newest.Note
		}
		return nil
	}
	st := standingOf(*needs, decisions, authorsIn(r, f.sources[r.ID]))
	v.ApprovalRequired, v.ApprovalState = len(needs.reqs) > 0, ptr(st.state)
	if len(needs.reqs) == 0 {
		if kind, newest := preApprovalOf(decisions); kind != nil {
			v.ApprovedKind = kind
			v.ApprovedBy, v.ApprovedByAgentID, v.ApprovedAt, v.ApprovalNote = &newest.Actor, newest.ActorAgentID, events.Raw(newest.DecidedAt), newest.Note
		}
		return nil
	}
	for _, req := range needs.reqs {
		rv := RequirementView{ID: req.ID, Reason: req.Reason, Admits: req.Admits, ExcludesAuthors: req.ExcludesAuthors, Detail: req.Detail, Satisfied: false, SatisfiedBy: nil}
		if d, ok := st.satisfied[req.ID]; ok {
			rv.Satisfied = true
			rv.SatisfiedBy = &SatisfiedView{Approver: d.Actor, ApproverAgentID: d.ActorAgentID, Roles: d.Roles, At: events.Raw(d.DecidedAt), Kind: enum.Of(apigen.ParseApprovalKind, d.Kind), MergedSha: d.MergedSha}
			v.ApprovedBy, v.ApprovedByAgentID, v.ApprovedAt, v.ApprovalNote = &d.Actor, d.ActorAgentID, events.Raw(d.DecidedAt), d.Note
		}
		v.ApprovalRequirements = append(v.ApprovalRequirements, rv)
	}
	v.ApprovedKind = satisfiedKindOf(st)
	return nil
}

// checksOf is a stored gate's checks, never null on the wire.
func checksOf(row store.ReleaseGate) []string {
	if row.Checks == nil {
		return []string{}
	}
	return row.Checks
}

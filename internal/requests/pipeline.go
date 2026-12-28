package requests

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// Pipeline phase names and states (Java ReleasePipelineAssembler).
const (
	PhaseQA      = "QA"
	PhasePublish = "PUBLISH"
	PhaseDeploy  = "DEPLOY"

	PipelinePending   = "PENDING"
	PipelineRunning   = "RUNNING"
	PipelineSuccess   = "SUCCESS"
	PipelineFailed    = "FAILED"
	PipelineCancelled = "CANCELLED"
	PipelineSkipped   = "SKIPPED"
	PipelineBlocked   = "BLOCKED"
	PipelineUnknown   = "UNKNOWN"

	KindPublish    = "publish"
	KindDeployment = "deployment"

	BetweenPreRunQA        = "PRE_RUN_QA"
	BetweenQAPublish       = "QA_PUBLISH"
	BetweenPublishDeploy   = "PUBLISH_DEPLOY"
	BetweenDeployFinalized = "DEPLOY_FINALIZED"
)

// PipelineView is the request's release pipeline (Java ReleasePipelineDto):
// its phases (QA, PUBLISH, and DEPLOY when the release deploys) and the
// gates placed between them.
type PipelineView = apigen.ReleasePipelineDto

// PhaseView is one phase of a release pipeline (Java ReleasePhaseDto).
type PhaseView = apigen.ReleasePhaseDto

// PipelineGateView is one gate placed between two phases (Java
// ReleasePipelineGateDto).
type PipelineGateView = apigen.ReleasePipelineGateDto

// pipelineView populates v.Pipeline and appends post-tag quality gates
// (publish, and deployment when the release deploys) to v.QualityGates.
// askDeploy allows querying qits-deployments for the live deployment
// request id and status (single-request reads only; list reads use the
// stored deploy verdict).
func (s *Service) pipelineView(ctx context.Context, q *store.Queries, r store.ReleaseRequest, rel *store.ReleaseRelease, v *View, askDeploy bool) error {
	if r.MergedSha == nil && rel == nil {
		return nil
	}
	var runs []store.ReleaseStepRun
	if r.MergedSha != nil || (rel != nil && rel.ReleaseSha != nil) {
		var err error
		runs, err = q.ListStepRuns(ctx, r.ID)
		if err != nil {
			return err
		}
	}

	phases := make([]PhaseView, 0, 3)
	if r.MergedSha != nil {
		phases = append(phases, qaPhase(r, v, runs))
	}

	pubPhase, pubGate := publishPhaseAndGate(rel, runs)
	phases = append(phases, pubPhase)
	if pubGate != nil {
		v.QualityGates = append(v.QualityGates, *pubGate)
	}

	if rel != nil && hasDeployment(*rel) {
		depGate := deploymentGate(*rel)
		v.QualityGates = append(v.QualityGates, depGate)
		phases = append(phases, s.deployPhase(ctx, r, *rel, askDeploy))
	}

	pipeGates := make([]PipelineGateView, 0, len(v.QualityGates))
	for _, g := range v.QualityGates {
		if pg, ok := toPipelineGate(g); ok {
			pipeGates = append(pipeGates, pg)
		}
	}
	v.Pipeline = &PipelineView{Phases: phases, Gates: pipeGates}
	return nil
}

func qaPhase(r store.ReleaseRequest, v *View, runs []store.ReleaseStepRun) PhaseView {
	sha := *r.MergedSha
	hasFoldSteps, hasBuildSteps := false, false
	var started, finished *time.Time
	allBuildDone := true
	attempt := buildAttempt(runs, sha)
	for _, run := range runs {
		if run.Sha != sha {
			continue
		}
		switch run.Phase {
		case "checkout", "dependencies":
			hasFoldSteps = true
		case "build":
			hasFoldSteps = true
			hasBuildSteps = true
			if run.WorktreeID != attempt.worktree || run.Generation != attempt.generation {
				continue
			}
			if vd := v.BuildVerdict; vd != nil && vd.State == VerdictRed && (vd.StepRunID == nil || *vd.StepRunID != run.ID) &&
				run.Step == dsl.ReportsStep && run.Owner == string(dsl.OwnerPlatform) {
				// It runs after the verdict of a failed build (qits-5225).
				continue
			}
			if run.StartedAt != nil && (started == nil || run.StartedAt.Before(*started)) {
				t := *run.StartedAt
				started = &t
			}
			if run.FinishedAt != nil {
				if finished == nil || run.FinishedAt.After(*finished) {
					t := *run.FinishedAt
					finished = &t
				}
			} else if run.State != "SUCCEEDED" && run.State != "FAILED" && run.State != "SKIPPED" && run.State != "SUPERSEDED" {
				allBuildDone = false
			}
		}
	}
	if !allBuildDone {
		finished = nil
	}

	autoGate := findGate(v.QualityGates, KindAutomations)
	upGate := findGate(v.QualityGates, KindUpstream)
	ciGate := findGate(v.QualityGates, KindBuild)

	phase := PhaseView{
		Phase:      PhaseQA,
		State:      PipelinePending,
		StartedAt:  instantOf(started),
		FinishedAt: instantOf(finished),
		RunID:      nil, Detail: nil,
	}

	if v.BuildVerdict == nil || v.BuildVerdict.State == VerdictWaiting {
		switch {
		case autoGate != nil && autoGate.State != GatePassed:
			phase.Detail = autoGate.Detail
			if autoGate.State == GateFailed { // no build follows (qits-4976)
				phase.State = PipelineFailed
			}
		case upGate != nil && upGate.State == GatePending:
			phase.Detail = upGate.Detail
		case ciGate != nil:
			phase.Detail = ciGate.Detail
		}
		return phase
	}

	switch v.BuildVerdict.State {
	case VerdictRunning:
		phase.State = PipelineRunning
		phase.Detail = firstNonNil(v.BuildVerdict.Detail, gateDetail(ciGate))
	case VerdictGreen:
		if hasFoldSteps && !hasBuildSteps {
			phase.State = PipelineSkipped
			phase.Detail = ptr("No test or build step is declared for this repository.")
		} else {
			phase.State = PipelineSuccess
			phase.Detail = gateDetail(ciGate)
		}
	case VerdictRed:
		phase.State = PipelineFailed
		phase.Detail = firstNonNil(v.BuildVerdict.Detail, gateDetail(ciGate))
	case VerdictBlocked:
		phase.State = PipelinePending
		phase.Detail = firstNonNil(v.BuildVerdict.Detail, gateDetail(ciGate))
	default:
		phase.State = PipelinePending
		phase.Detail = gateDetail(ciGate)
	}
	return phase
}

// moveKey is one move of a worktree: one attempt of the steps it plans.
type moveKey struct {
	worktree   int64
	generation int64
}

// buildAttempt is the newest move that ran build steps at sha: the current
// attempt of the fold's build, whose steps alone time the QA phase. An
// earlier attempt of the same fold (a rerun) or of an earlier fold is
// history (qits-3929). runs are newest first.
func buildAttempt(runs []store.ReleaseStepRun, sha string) moveKey {
	var key moveKey
	var newest int64
	for _, run := range runs {
		if run.Sha == sha && run.Phase == "build" && run.ID > newest {
			newest, key = run.ID, moveKey{run.WorktreeID, run.Generation}
		}
	}
	return key
}

func publishPhaseAndGate(rel *store.ReleaseRelease, runs []store.ReleaseStepRun) (PhaseView, *QualityGateView) {
	if rel == nil {
		return PhaseView{Phase: PhasePublish, State: PipelinePending, RunID: nil, StartedAt: nil, FinishedAt: nil, Detail: nil}, nil
	}
	if rel.TaggedAt == nil {
		state := PipelinePending
		if rel.Stage == StageFailed {
			state = PipelineFailed
		}
		return PhaseView{Phase: PhasePublish, State: state, Detail: rel.Detail, RunID: nil, StartedAt: nil, FinishedAt: nil}, nil
	}

	var started, finished *time.Time
	allDone := true
	if rel.ReleaseSha != nil {
		for _, run := range runs {
			if run.Sha != *rel.ReleaseSha || run.Phase != "publish" {
				continue
			}
			if run.StartedAt != nil && (started == nil || run.StartedAt.Before(*started)) {
				t := *run.StartedAt
				started = &t
			}
			if run.FinishedAt != nil {
				if finished == nil || run.FinishedAt.After(*finished) {
					t := *run.FinishedAt
					finished = &t
				}
			} else if run.State != "SUCCEEDED" && run.State != "FAILED" && run.State != "SKIPPED" && run.State != "SUPERSEDED" {
				allDone = false
			}
		}
	}
	if !allDone {
		finished = nil
	}

	phaseState := PipelinePending
	gateState := GatePending
	detail := firstNonNil(rel.PublishDetail, rel.Detail)
	switch text(rel.PublishState) {
	case PhasePassed:
		phaseState = PipelineSuccess
		gateState = GatePassed
	case PhaseFailed:
		phaseState = PipelineFailed
		gateState = GateFailed
	case PhaseBlocked:
		phaseState = PipelineBlocked
		gateState = GatePending
	default:
		switch rel.Stage {
		case StagePublishing:
			phaseState = PipelineRunning
			gateState = GatePending
		case StageDeploying, StageMerging, StageFinalized:
			phaseState = PipelineSuccess
			gateState = GatePassed
		}
	}
	if started == nil && phaseState != PipelinePending {
		started = rel.TaggedAt
	}
	if finished == nil && (phaseState == PipelineSuccess || phaseState == PipelineFailed) {
		t := rel.UpdatedAt
		finished = &t
	}
	phase := PhaseView{
		Phase:      PhasePublish,
		State:      phaseState,
		StartedAt:  instantOf(started),
		FinishedAt: instantOf(finished),
		Detail:     detail,
		RunID:      nil,
	}
	gate := &QualityGateView{
		Kind:     KindPublish,
		Label:    "Publish",
		Position: "publish-deploy",
		State:    gateState,
		Detail:   detail,
		Checks:   []string{},
		RunID:    nil, Link: nil, Failures: []apigen.ReleaseStepFailureDto{},
	}
	return phase, gate
}

func hasDeployment(rel store.ReleaseRelease) bool {
	return rel.Application != nil || rel.DeployState != nil || rel.Stage == StageDeploying
}

func deploymentGate(rel store.ReleaseRelease) QualityGateView {
	state := GatePending
	switch text(rel.DeployState) {
	case PhasePassed:
		state = GatePassed
	case PhaseSkipped:
		state = GateSkipped
	case PhaseFailed:
		state = GateFailed
	}
	return QualityGateView{
		Kind:     KindDeployment,
		Label:    "Deployment",
		Position: "deploy-finalized",
		State:    state,
		Detail:   rel.DeployDetail,
		Checks:   []string{},
		RunID:    nil, Link: nil, Failures: []apigen.ReleaseStepFailureDto{},
	}
}

func (s *Service) deployPhase(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease, askDeploy bool) PhaseView {
	fallback := deployPhaseFromRelease(rel)
	// A skipped release names no deployment, so qits-deployments has nothing
	// to add: the verdict stored here is the answer. Of a release that is to
	// be deployed again it knows only the deployment that is over.
	if !askDeploy || rel.Redeploy || s.Deployments == nil || strings.TrimSpace(rel.Tag) == "" || text(rel.DeployState) == PhaseSkipped {
		return fallback
	}
	reqs, err := s.Deployments.ForRelease(ctx, r.RepoID, rel.Tag)
	if err != nil {
		if text(rel.DeployState) == PhasePassed || text(rel.DeployState) == PhaseFailed {
			return fallback
		}
		return PhaseView{Phase: PhaseDeploy, State: PipelineUnknown, Detail: rel.DeployDetail, RunID: nil, StartedAt: nil, FinishedAt: nil}
	}
	if len(reqs) == 0 {
		if text(rel.DeployState) == PhasePassed {
			return fallback
		}
		return PhaseView{Phase: PhaseDeploy, State: PipelinePending, Detail: rel.DeployDetail, RunID: nil, StartedAt: nil, FinishedAt: nil}
	}
	newest := reqs[0]
	if text(rel.DeployState) == PhasePending && overBefore(newest, s.rerunAt(ctx, r.ID)) {
		return fallback
	}
	// A refused request names no status: the verdict stored here says what
	// became of it (qits-5550).
	if refused(newest) {
		fallback.RunID, fallback.StartedAt = ptr(newest.ID), sent(newest.CreatedAt)
		return fallback
	}
	wentLive := text(rel.DeployState) == PhasePassed
	state := deploymentStatusToPhaseState(newest.DeploymentStatus)
	detail := rel.DeployDetail
	if state == PipelineCancelled && wentLive {
		state = PipelineSuccess
		detail = ptr("replaced by a later deployment")
	} else if state == PipelineSuccess && !wentLive && len(newest.Variants) > 0 {
		if text(rel.DeployState) == PhaseFailed && rel.DeployDetail != nil {
			state = PipelineFailed
			detail = rel.DeployDetail
		} else {
			state = PipelineRunning
			detail = ptr("waiting for the variants it declares: " + strings.Join(newest.Variants, ", "))
		}
	} else if newest.DeploymentStatus == nil {
		switch {
		case newest.DeclinedAt != nil:
			state = PipelineFailed
			detail = firstNonNil(newest.GateDetail, ptr("Deployment request was declined."))
		case newest.DeployHold != nil && *newest.DeployHold:
			state = PipelinePending
			detail = firstNonNil(newest.GateDetail, ptr("Held for manual deployment approval."))
		case newest.GateDetail != nil:
			detail = newest.GateDetail
		}
	}
	var runID *string
	if strings.TrimSpace(newest.ID) != "" {
		runID = ptr(newest.ID)
	}
	return PhaseView{
		Phase:      PhaseDeploy,
		State:      state,
		RunID:      runID,
		StartedAt:  sent(newest.CreatedAt),
		Detail:     detail,
		FinishedAt: nil,
	}
}

// sent is an instant as another service wrote it, for the document's Instant.
func sent(instant *string) apigen.Instant {
	if instant == nil {
		return nil
	}
	text, _ := json.Marshal(*instant)
	return text
}

func deployPhaseFromRelease(rel store.ReleaseRelease) PhaseView {
	state := PipelinePending
	switch text(rel.DeployState) {
	case PhasePassed:
		state = PipelineSuccess
	case PhaseSkipped:
		state = PipelineSkipped
	case PhaseFailed:
		state = PipelineFailed
	default:
		if rel.Stage == StageDeploying {
			state = PipelineRunning
		}
	}
	var finished apigen.Instant
	if state == PipelineSuccess || state == PipelineSkipped || state == PipelineFailed {
		finished = events.Raw(rel.UpdatedAt)
	}
	return PhaseView{
		Phase:      PhaseDeploy,
		State:      state,
		FinishedAt: finished,
		Detail:     rel.DeployDetail,
		RunID:      nil, StartedAt: nil,
	}
}

// deploymentStatusToPhaseState folds qits-deployments' deploymentStatus onto
// the pipeline phase vocabulary (Java ReleasePipelineAssembler.deploymentStateOf).
func deploymentStatusToPhaseState(status *string) string {
	if status == nil {
		return PipelineUnknown
	}
	switch *status {
	case "QUEUED", "STARTING":
		return PipelineRunning
	case "ACTIVE":
		return PipelineSuccess
	case "IMAGE_MISSING", "SPEC_UNREADABLE", "FAILED", "DECLARATION_REFUSED":
		return PipelineFailed
	case "SUPERSEDED", "ROLLED_BACK", "GONE", "SCALED_TO_ZERO", "DECOMMISSIONED":
		return PipelineCancelled
	default:
		return PipelineUnknown
	}
}

func toPipelineGate(g QualityGateView) (PipelineGateView, bool) {
	switch g.Kind {
	case KindAutomations:
		return PipelineGateView{Between: BetweenPreRunQA, Kind: "AUTOMATIONS", State: g.State, Detail: g.Detail}, true
	case KindBuild:
		return PipelineGateView{Between: BetweenQAPublish, Kind: "CI", State: g.State, Detail: g.Detail}, true
	case KindApproval:
		return PipelineGateView{Between: BetweenQAPublish, Kind: "APPROVAL", State: g.State, Detail: g.Detail}, true
	case KindPublish:
		return PipelineGateView{Between: BetweenPublishDeploy, Kind: "PUBLISH", State: g.State, Detail: g.Detail}, true
	case KindDeployment:
		return PipelineGateView{Between: BetweenDeployFinalized, Kind: "DEPLOYMENT", State: g.State, Detail: g.Detail}, true
	default:
		var none PipelineGateView
		return none, false
	}
}

func findGate(gates []QualityGateView, kind string) *QualityGateView {
	for i := range gates {
		if gates[i].Kind == kind {
			return &gates[i]
		}
	}
	return nil
}

func gateDetail(g *QualityGateView) *string {
	if g == nil {
		return nil
	}
	return g.Detail
}

func firstNonNil(a, b *string) *string {
	if a != nil && strings.TrimSpace(*a) != "" {
		return a
	}
	return b
}

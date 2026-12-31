package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/calls"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/enum"
	"qits.wohlben.eu/qits-release-service/internal/feed"
	"qits.wohlben.eu/qits-release-service/internal/imagebuilder"
	"qits.wohlben.eu/qits-release-service/internal/nodehome"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/signingkeys"
)

// API is the operations of docs/openapi.yml: those of qits-3375, whose bodies
// and answers are the Java API's, and the ones that came since.
type API struct {
	Requests *requests.Service
	Checkout *checkout.Service
	Keys     *signingkeys.Service
	Builders *imagebuilder.Service
	// Nodes is the list of nodes with containers of nodes-control (qits-5342).
	Nodes *nodehome.Service
	Live  *feed.Feed
	Log   *slog.Logger
}

// one is the Java envelope of a request.
func one(v requests.View) struct {
	Request apigen.ReleaseRequestDto `json:"request"`
} {
	return struct {
		Request apigen.ReleaseRequestDto `json:"request"`
	}{v.ReleaseRequestDto}
}

// many is the Java envelope of requests.
func many(v []requests.View) struct {
	Requests []apigen.ReleaseRequestDto `json:"requests"`
} {
	return struct {
		Requests []apigen.ReleaseRequestDto `json:"requests"`
	}{requests.Answers(v)}
}

func (a API) createReleaseRequest(ctx context.Context, call apigen.CreateReleaseRequestCall) (none apigen.CreateReleaseRequestAnswer, _ error) {
	b, err := calls.Body(call.Body)
	if err != nil {
		return none, err
	}
	var asked requests.Asked
	// changes is the dependency bump qits-maintenance asks for; it is always
	// automatic.
	switch {
	case len(b.Changes) > 0 && string(b.Changes) != "null":
		asked, err = a.Requests.AskBump(ctx, call.RepoID(), b.Branch, b.Priority, b.Changes, requests.CallerFrom(ctx))
	case b.Automatic != nil && *b.Automatic:
		asked, err = a.Requests.OpenAutomatic(ctx, call.RepoID(), b.Branch, b.Priority, requests.CallerFrom(ctx))
	default:
		asked, err = a.Requests.Open(ctx, call.RepoID(), b.Branch, b.Priority, requests.CallerFrom(ctx))
	}
	if err != nil {
		return none, err
	}
	return apigen.CreateReleaseRequest200(apigen.Response21{Request: asked.Request.ReleaseRequestDto, Placement: asked.Placement}), nil
}

func (a API) addReleaseRequestSource(ctx context.Context, call apigen.AddReleaseRequestSourceCall) (none apigen.AddReleaseRequestSourceAnswer, _ error) {
	b, err := calls.Body(call.Body)
	if err != nil {
		return none, err
	}
	v, err := a.Requests.Join(ctx, call.RepoID(), call.RequestID(), b.Branch, b.Priority, requests.CallerFrom(ctx))
	if err != nil {
		return none, err
	}
	return apigen.AddReleaseRequestSource200(apigen.Response25{Request: v.Request.ReleaseRequestDto, Placement: v.Placement}), nil
}

func (a API) setReleaseSourcePriority(ctx context.Context, call apigen.SetReleaseSourcePriorityCall) (none apigen.SetReleaseSourcePriorityAnswer, _ error) {
	b, err := calls.Body(call.Body)
	if err != nil {
		return none, err
	}
	v, err := a.Requests.SetPriority(ctx, call.RepoID(), call.RequestID(), b.Branch, b.Priority, requests.CallerFrom(ctx))
	if err != nil {
		return none, err
	}
	return apigen.SetReleaseSourcePriority200(one(v)), nil
}

func (a API) moveReleaseRequestSource(ctx context.Context, call apigen.MoveReleaseRequestSourceCall) (none apigen.MoveReleaseRequestSourceAnswer, _ error) {
	b, err := calls.Body(call.Body)
	if err != nil {
		return none, err
	}
	v, err := a.Requests.Move(ctx, call.RepoID(), call.RequestID(), b.Branch, b.Reason, requests.CallerFrom(ctx))
	if err != nil {
		return none, err
	}
	return apigen.MoveReleaseRequestSource200(apigen.MoveReleaseRequestSourceResponse{From: v.From.ReleaseRequestDto, To: v.To.ReleaseRequestDto}), nil
}

func (a API) withdrawReleaseRequest(ctx context.Context, call apigen.WithdrawReleaseRequestCall) (none apigen.WithdrawReleaseRequestAnswer, _ error) {
	b, err := calls.OptionalBody(call.Body)
	if err != nil {
		return none, err
	}
	v, err := a.Requests.Withdraw(ctx, call.RepoID(), call.RequestID(), b.Reason, requests.CallerFrom(ctx))
	if err != nil {
		return none, err
	}
	return apigen.WithdrawReleaseRequest200(one(v)), nil
}

func (a API) listRepositoryReleaseRequests(ctx context.Context, call apigen.ListRepositoryReleaseRequestsCall) (none apigen.ListRepositoryReleaseRequestsAnswer, _ error) {
	v, err := a.Requests.List(ctx, call.RepoID(), call.State())
	if err != nil {
		return none, err
	}
	return apigen.ListRepositoryReleaseRequests200(many(v)), nil
}

// getReleaseRequest answers Java's envelope, and beside it the request's standing
// checkout (new), so one read follows the whole request.
func (a API) getReleaseRequest(ctx context.Context, call apigen.GetReleaseRequestCall) (none apigen.GetReleaseRequestAnswer, _ error) {
	v, err := a.Requests.Get(ctx, call.RepoID(), call.RequestID())
	if err != nil {
		return none, err
	}
	w, err := a.Checkout.Watch(ctx, v.ID)
	if err != nil {
		return none, err
	}
	return apigen.GetReleaseRequest200(apigen.Response19{Request: v.ReleaseRequestDto, Checkout: w}), nil
}

// getProjectReleaseRequest is getReleaseRequest by the project and a reference.
func (a API) getProjectReleaseRequest(ctx context.Context, call apigen.GetProjectReleaseRequestCall) (none apigen.GetProjectReleaseRequestAnswer, _ error) {
	v, err := a.Requests.GetInProject(ctx, call.ProjectID(), call.Ref())
	if err != nil {
		return none, err
	}
	w, err := a.Checkout.Watch(ctx, v.ID)
	if err != nil {
		return none, err
	}
	return apigen.GetProjectReleaseRequest200(apigen.ProjectReleaseRequest{Request: v.ReleaseRequestDto, Checkout: w}), nil
}

// getReleaseRequestByRef is getProjectReleaseRequest for a request of any project
// (qits-5892).
func (a API) getReleaseRequestByRef(ctx context.Context, call apigen.GetReleaseRequestByRefCall) (none apigen.GetReleaseRequestByRefAnswer, _ error) {
	v, err := a.Requests.GetAny(ctx, call.Ref())
	if err != nil {
		return none, err
	}
	w, err := a.Checkout.Watch(ctx, v.ID)
	if err != nil {
		return none, err
	}
	return apigen.GetReleaseRequestByRef200(apigen.ProjectReleaseRequest{Request: v.ReleaseRequestDto, Checkout: w}), nil
}

func (a API) listReleaseRequestCommits(ctx context.Context, call apigen.ListReleaseRequestCommitsCall) (none apigen.ListReleaseRequestCommitsAnswer, _ error) {
	v, err := a.Requests.CommitsOf(ctx, call.RepoID(), call.RequestID())
	if err != nil {
		return none, err
	}
	return apigen.ListReleaseRequestCommits200(v), nil
}

func (a API) listReleaseRequestChanges(ctx context.Context, call apigen.ListReleaseRequestChangesCall) (none apigen.ListReleaseRequestChangesAnswer, _ error) {
	offset, err := call.Offset()
	if err != nil {
		return none, &requests.Problem{Status: http.StatusBadRequest, Message: "offset is a whole number, 0 or more."}
	}
	from := 0
	if offset != nil {
		from = int(*offset)
	}
	v, err := a.Requests.ChangesOf(ctx, call.RepoID(), call.RequestID(), from)
	if err != nil {
		return none, err
	}
	return apigen.ListReleaseRequestChanges200(v), nil
}

func (a API) getReleaseRequestChangeDiff(ctx context.Context, call apigen.GetReleaseRequestChangeDiffCall) (none apigen.GetReleaseRequestChangeDiffAnswer, _ error) {
	v, err := a.Requests.DiffOf(ctx, call.RepoID(), call.RequestID(), call.Path())
	if err != nil {
		return none, err
	}
	return apigen.GetReleaseRequestChangeDiff200(v), nil
}

func (a API) getReleaseRequestContractChanges(ctx context.Context, call apigen.GetReleaseRequestContractChangesCall) (none apigen.GetReleaseRequestContractChangesAnswer, _ error) {
	v, err := a.Requests.ContractChanges(ctx, call.RepoID(), call.RequestID())
	if err != nil {
		return none, err
	}
	return apigen.GetReleaseRequestContractChanges200(v), nil
}

func (a API) getReleaseRequestSubmoduleChanges(ctx context.Context, call apigen.GetReleaseRequestSubmoduleChangesCall) (none apigen.GetReleaseRequestSubmoduleChangesAnswer, _ error) {
	v, err := a.Requests.SubmoduleOf(ctx, call.RepoID(), call.RequestID(), call.Path())
	if err != nil {
		return none, err
	}
	return apigen.GetReleaseRequestSubmoduleChanges200(v), nil
}

func (a API) getReleaseRequestSubmoduleChangeDiff(ctx context.Context, call apigen.GetReleaseRequestSubmoduleChangeDiffCall) (none apigen.GetReleaseRequestSubmoduleChangeDiffAnswer, _ error) {
	v, err := a.Requests.SubmoduleDiffOf(ctx, call.RepoID(), call.RequestID(), call.Path(), call.File())
	if err != nil {
		return none, err
	}
	return apigen.GetReleaseRequestSubmoduleChangeDiff200(v), nil
}

// getReleaseRequestCheckout answers the request's volume and worktrees, read with
// the request's own caller rules.
func (a API) getReleaseRequestCheckout(ctx context.Context, call apigen.GetReleaseRequestCheckoutCall) (none apigen.GetReleaseRequestCheckoutAnswer, _ error) {
	r, err := a.Requests.Get(ctx, call.RepoID(), call.RequestID())
	if err != nil {
		return none, err
	}
	v, err := a.Checkout.Read(ctx, r.ID)
	if err != nil {
		return none, err
	}
	return apigen.GetReleaseRequestCheckout200(v), nil
}

// getReleaseRequestSteps answers the request's step runs, newest first.
func (a API) getReleaseRequestSteps(ctx context.Context, call apigen.GetReleaseRequestStepsCall) (none apigen.GetReleaseRequestStepsAnswer, _ error) {
	r, err := a.Requests.Get(ctx, call.RepoID(), call.RequestID())
	if err != nil {
		return none, err
	}
	v, err := a.Checkout.Steps(ctx, r.ID)
	if err != nil {
		return none, err
	}
	return apigen.GetReleaseRequestSteps200(apigen.ReleaseStepRunsDto{Steps: v}), nil
}

// getReleaseRequestUsage answers what the request used over time.
func (a API) getReleaseRequestUsage(ctx context.Context, call apigen.GetReleaseRequestUsageCall) (none apigen.GetReleaseRequestUsageAnswer, _ error) {
	r, err := a.Requests.Get(ctx, call.RepoID(), call.RequestID())
	if err != nil {
		return none, err
	}
	v, err := a.Checkout.Usage(ctx, r.ID)
	if err != nil {
		return none, err
	}
	return apigen.GetReleaseRequestUsage200(v), nil
}

// getReleaseRequestPipelines answers the request's pipelines, newest first, each
// with its jobs and their steps.
func (a API) getReleaseRequestPipelines(ctx context.Context, call apigen.GetReleaseRequestPipelinesCall) (none apigen.GetReleaseRequestPipelinesAnswer, _ error) {
	r, err := a.Requests.Get(ctx, call.RepoID(), call.RequestID())
	if err != nil {
		return none, err
	}
	pipelines, err := a.Checkout.Pipelines(ctx, r.ID)
	if err != nil {
		return none, err
	}
	out := apigen.ReleaseCheckoutPipelinesDto{Pipelines: make([]apigen.ReleaseFoldPipelineDto, len(pipelines))}
	for i, p := range pipelines {
		out.Pipelines[i] = p.ReleaseFoldPipelineDto
	}
	return apigen.GetReleaseRequestPipelines200(out), nil
}

// getReleaseRequestBuilds answers the request's history by fold, newest first:
// each fold's verdict, release, phases and pipelines (qits-3929).
func (a API) getReleaseRequestBuilds(ctx context.Context, call apigen.GetReleaseRequestBuildsCall) (none apigen.GetReleaseRequestBuildsAnswer, _ error) {
	v, err := a.Requests.Builds(ctx, call.RepoID(), call.RequestID(), func(ctx context.Context, requestID string) ([]requests.FoldPipeline, error) {
		pipelines, err := a.Checkout.Pipelines(ctx, requestID)
		out := make([]requests.FoldPipeline, len(pipelines))
		for i, p := range pipelines {
			out[i] = requests.FoldPipeline{Pipeline: p.ReleaseFoldPipelineDto, Attempts: p.Attempts()}
		}
		return out, err
	})
	if err != nil {
		return none, err
	}
	return apigen.GetReleaseRequestBuilds200(v), nil
}

func (a API) approveReleaseRequest(ctx context.Context, call apigen.ApproveReleaseRequestCall) (none apigen.ApproveReleaseRequestAnswer, _ error) {
	b, err := calls.MemberlessBody(call.Body)
	if err != nil {
		return none, err
	}
	v, err := a.decide(ctx, call.RepoID(), call.RequestID(), requests.DecisionApproved, b.Kind, b.MergedSha, b.Note)
	if err != nil {
		return none, err
	}
	return apigen.ApproveReleaseRequest200(one(v)), nil
}

func (a API) revokeReleaseRequestApproval(ctx context.Context, call apigen.RevokeReleaseRequestApprovalCall) (none apigen.RevokeReleaseRequestApprovalAnswer, _ error) {
	v, err := a.Requests.RevokeApproval(ctx, call.RepoID(), call.RequestID(), requests.CallerFrom(ctx))
	if err != nil {
		return none, err
	}
	return apigen.RevokeReleaseRequestApproval200(one(v)), nil
}

func (a API) declineReleaseRequest(ctx context.Context, call apigen.DeclineReleaseRequestCall) (none apigen.DeclineReleaseRequestAnswer, _ error) {
	b, err := calls.MemberlessBody(call.Body)
	if err != nil {
		return none, err
	}
	v, err := a.decide(ctx, call.RepoID(), call.RequestID(), requests.DecisionDeclined, b.Kind, b.MergedSha, b.Note)
	if err != nil {
		return none, err
	}
	return apigen.DeclineReleaseRequest200(one(v)), nil
}

// decide approves or declines the fold mergedSha names. kind (qits-4032) is SHA
// (the default) or REQUEST; a decline takes SHA only.
func (a API) decide(ctx context.Context, repoID, ref, decision string, kind json.RawMessage, mergedSha string, note *string) (requests.View, error) {
	k, err := calls.Member[string](kind, "decisionBody", "kind")
	if err != nil {
		return requests.View{}, err
	}
	return a.Requests.DecideKind(ctx, repoID, ref, decision, enum.Or(k), mergedSha, note, requests.CallerFrom(ctx))
}

func (a API) getReleaseRequestApprovalEligibility(ctx context.Context, call apigen.GetReleaseRequestApprovalEligibilityCall) (none apigen.GetReleaseRequestApprovalEligibilityAnswer, _ error) {
	v, err := a.Requests.EligibilityOf(ctx, call.RepoID(), call.RequestID(), requests.CallerFrom(ctx))
	if err != nil {
		return none, err
	}
	return apigen.GetReleaseRequestApprovalEligibility200(apigen.Response24{Eligibility: v}), nil
}

func (a API) listReleaseRequestApprovals(ctx context.Context, call apigen.ListReleaseRequestApprovalsCall) (none apigen.ListReleaseRequestApprovalsAnswer, _ error) {
	v, err := a.Requests.Approvals(ctx, call.RepoID(), call.RequestID())
	if err != nil {
		return none, err
	}
	return apigen.ListReleaseRequestApprovals200(apigen.Response23{Approvals: v}), nil
}

func (a API) overrideReleaseRequestUpstream(ctx context.Context, call apigen.OverrideReleaseRequestUpstreamCall) (none apigen.OverrideReleaseRequestUpstreamAnswer, _ error) {
	b, err := calls.MemberlessBody(call.Body)
	if err != nil {
		return none, err
	}
	v, err := a.Requests.Override(ctx, call.RepoID(), call.RequestID(), b.UpstreamRequestID, b.Note, requests.CallerFrom(ctx))
	if err != nil {
		return none, err
	}
	return apigen.OverrideReleaseRequestUpstream200(one(v)), nil
}

// listReleaseRequestAutomations lists the kinds of the request's fold (Java's
// maintenance GET .../automations).
func (a API) listReleaseRequestAutomations(ctx context.Context, call apigen.ListReleaseRequestAutomationsCall) (none apigen.ListReleaseRequestAutomationsAnswer, _ error) {
	v, err := a.Requests.AutomationList(ctx, call.RepoID(), call.RequestID())
	if err != nil {
		return none, err
	}
	return apigen.ListReleaseRequestAutomations200(v), nil
}

// rerunReleaseRequestAutomation owes one kind a run again: 202 with the kind's row id.
func (a API) rerunReleaseRequestAutomation(ctx context.Context, call apigen.RerunReleaseRequestAutomationCall) (none apigen.RerunReleaseRequestAutomationAnswer, _ error) {
	v, err := a.Requests.Regenerate(ctx, call.RepoID(), call.RequestID(), call.Kind(), requests.CallerFrom(ctx))
	if err != nil {
		return none, err
	}
	return apigen.RerunReleaseRequestAutomation202(apigen.AutomationRun{ID: v}), nil
}

func (a API) waiveReleaseRequestAutomations(ctx context.Context, call apigen.WaiveReleaseRequestAutomationsCall) (none apigen.WaiveReleaseRequestAutomationsAnswer, _ error) {
	b, err := calls.Body(call.Body)
	if err != nil {
		return none, err
	}
	v, err := a.Requests.Waive(ctx, call.RepoID(), call.RequestID(), b.FoldSha, b.Reason, requests.CallerFrom(ctx))
	if err != nil {
		return none, err
	}
	return apigen.WaiveReleaseRequestAutomations200(one(v)), nil
}

func (a API) listReleaseRequestDependencyChanges(ctx context.Context, call apigen.ListReleaseRequestDependencyChangesCall) (none apigen.ListReleaseRequestDependencyChangesAnswer, _ error) {
	v, err := a.Requests.DependencyChanges(ctx, call.RepoID(), call.RequestID())
	if err != nil {
		return none, err
	}
	return apigen.ListReleaseRequestDependencyChanges200(v), nil
}

// rerunReleasePipelinePhase runs a phase of the request's fold again (Java
// ReleaseRequests.java:3640-3725). QA asks the fold's failed automations
// again and runs the fold's build again on its standing checkout; PUBLISH runs a failed publish phase again; DEPLOY
// re-arms a failed deployment verdict.
func (a API) rerunReleasePipelinePhase(ctx context.Context, call apigen.RerunReleasePipelinePhaseCall) (none apigen.RerunReleasePipelinePhaseAnswer, _ error) {
	v, err := a.Requests.MayRerun(ctx, call.RepoID(), call.RequestID(), requests.CallerFrom(ctx))
	if err != nil {
		return none, err
	}
	if v.State == requests.Queued || v.QueuedBehind != nil {
		return none, &requests.Problem{Status: http.StatusConflict, Message: fmt.Sprintf("Release request %s is queued behind %s: nothing is folded for it yet, so nothing of it can be run again.", v.QualifiedID, text(v.QueuedBehindQualifiedID))}
	}
	switch strings.ToUpper(strings.TrimSpace(call.Phase())) {
	case "QA":
		if !slices.Contains(requests.ListedOpenStates, v.State) {
			return none, &requests.Problem{Status: http.StatusConflict, Message: fmt.Sprintf("Release request %s is %s: it has ended, so its QA phase cannot be run again.", v.QualifiedID, v.State)}
		}
		if err := requests.Foldless(v.QualifiedID, v.State, v.Detail); err != nil {
			return none, err
		}
	case "PUBLISH":
		v, err := a.Requests.RerunPublish(ctx, call.RepoID(), v.ID, requests.CallerFrom(ctx))
		if err != nil {
			return none, err
		}
		return apigen.RerunReleasePipelinePhase200(one(v)), nil
	case "DEPLOY":
		v, err := a.Requests.RerunDeploy(ctx, call.RepoID(), v.ID, requests.CallerFrom(ctx))
		if err != nil {
			return none, err
		}
		return apigen.RerunReleasePipelinePhase200(one(v)), nil
	default:
		return none, &requests.Problem{Status: http.StatusBadRequest, Message: fmt.Sprintf("Unknown pipeline phase '%s': expected QA, PUBLISH or DEPLOY — the three phases of a release.", call.Phase())}
	}
	// The fold's failed automations are asked again first (qits-4060): a
	// kind that failed before any step ran (a refused bump) rejects the
	// request with no build to run again, and is retried only here.
	again, err := a.Requests.RerunAutomations(ctx, call.RepoID(), v.ID, requests.CallerFrom(ctx))
	if err != nil {
		return none, err
	}
	// A fold worktree that cannot move again now (not checked out, its
	// build waiting on the automations gate) refuses the rerun only when no
	// automation was asked again: that build starts once the gate passes.
	if err := a.Checkout.Rerun(ctx, v.ID); errors.Is(err, checkout.ErrNotRerunnable) && again == 0 {
		return none, &requests.Problem{Status: http.StatusConflict, Message: "The build of " + v.QualifiedID + " cannot run again now: " + err.Error() + "."}
	} else if err != nil && !errors.Is(err, checkout.ErrNotRerunnable) {
		return none, err
	}
	v, err = a.Requests.Get(ctx, call.RepoID(), v.ID)
	if err != nil {
		return none, err
	}
	return apigen.RerunReleasePipelinePhase200(one(v)), nil
}

// getReleaseRequestStepLog answers one page of a step run's log, redacted.
func (a API) getReleaseRequestStepLog(ctx context.Context, call apigen.GetReleaseRequestStepLogCall) (none apigen.GetReleaseRequestStepLogAnswer, _ error) {
	v, err := a.Requests.Get(ctx, call.RepoID(), call.RequestID())
	if err != nil {
		return none, err
	}
	id, err := call.StepRunID()
	if err != nil {
		return none, requests.Missing(requests.NoSuchStepRun, "No step run %s in %s.", calls.PathText(ctx, "stepRunId"), v.QualifiedID)
	}
	// after is the next of the page before, as that page answered it: a
	// byte offset for a command's log, an RFC 3339 instant for a lease's
	// own (qits-3990).
	after := call.After()
	if after != "" && !logCursor(after) {
		return none, &requests.Problem{Status: http.StatusBadRequest, Message: badCursor}
	}
	wait, ok := logWait(calls.QueryText(ctx, "wait"))
	if !ok {
		return none, &requests.Problem{Status: http.StatusBadRequest, Message: badWait}
	}
	// With wait, an empty page of a live step is held until it writes
	// lines, its container goes or the wait ends (qits-4008): a reader
	// follows the log by asking again with each next.
	until := time.Now().Add(wait)
	p, err := a.Checkout.StepLog(ctx, v.ID, id, after)
	for emptyLive(p, err) && time.Now().Before(until) {
		select {
		case <-ctx.Done():
			return none, ctx.Err()
		case <-time.After(min(logWaitPoll, time.Until(until))):
		}
		p, err = a.Checkout.StepLog(ctx, v.ID, id, after)
	}
	switch {
	case errors.Is(err, checkout.ErrBadCursor):
		return none, &requests.Problem{Status: http.StatusBadRequest, Message: badCursor}
	case errors.Is(err, checkout.ErrNoStep):
		return none, requests.Missing(requests.NoSuchStepRun, "No step run %s in %s.", calls.PathText(ctx, "stepRunId"), v.QualifiedID)
	case errors.Is(err, checkout.ErrNoLogYet):
		// Waiting for its lease or its container: an empty page, no error.
		return apigen.GetReleaseRequestStepLog200(checkout.LogPage{StepRunID: id, Next: after, Source: apigen.ReleaseStepLogPageDtoSourceLease, Text: "", Truncated: false, Cut: false}), nil
	case errors.Is(err, checkout.ErrLogWithheld):
		return none, &requests.Problem{Status: http.StatusServiceUnavailable, Code: "LOG_UNAVAILABLE", Message: logWithheld}
	case errors.Is(err, checkout.ErrLogLost):
		return none, &requests.Problem{Status: http.StatusGone, Code: "LOG_GONE", Message: logLost}
	case err != nil:
		a.Log.Info("a step's log could not be read", "step", id, "error", err)
		return none, &requests.Problem{Status: http.StatusServiceUnavailable, Code: "LOG_UNAVAILABLE", Message: "The step's log cannot be read now; ask again shortly."}
	}
	return apigen.GetReleaseRequestStepLog200(p), nil
}

// badCursor refuses an after that is no cursor of the step's log.
const badCursor = "after is the next of the page before, as it answered it: a byte offset for a command's log, an RFC 3339 instant for a lease's own, stored:<offset> for the log kept when it ended, image:<command>:<offset> for the image build a waiting step shows."

// logWithheld answers a log withheld from a step that has not ended
// (qits-4763). It promises no log for later: the read at the step's end asks
// the same step daemon.
const logWithheld = "The step's log is withheld: the step was started with a secret and its step daemon restarted since, so the log can no longer be masked. " +
	"Asking again while the step runs does not help. Once the step has ended, this read answers what was kept of its log, or says that none could be."

// logLost answers a log withheld from a step that ended with none kept.
const logLost = "The step's log cannot be read any more: the step was started with a secret and its step daemon restarted since, so the log can no longer be masked and is withheld, " +
	"and none of it was kept when the step ended."

// badWait refuses a wait out of its range.
const badWait = "wait is seconds, 1 to 20."

// maxLogWait is the longest a log read is held (qits-4008).
const maxLogWait = 20 * time.Second

// logWaitPoll is how often a held log read asks again.
var logWaitPoll = time.Second

// logWait reads the wait of a log read: none when absent.
func logWait(v string) (time.Duration, bool) {
	if v == "" {
		return 0, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || time.Duration(n)*time.Second > maxLogWait {
		return 0, false
	}
	return time.Duration(n) * time.Second, true
}

// emptyLive says a log read answered nothing new of a step that still
// waits for its container or runs in it: what a wait holds.
func emptyLive(p checkout.LogPage, err error) bool {
	if errors.Is(err, checkout.ErrNoLogYet) {
		return true
	}
	return err == nil && p.Source == apigen.ReleaseStepLogPageDtoSourceLease && p.Text == "" && !p.Truncated
}

// logCursor says whether after has the form of a step log's cursor: a
// non-negative byte offset, an RFC 3339 instant, a stored log's or an image
// build's.
func logCursor(after string) bool {
	if _, ok := checkout.StoredCursor(after); ok || checkout.IsImageCursor(after) {
		return true
	}
	if n, err := strconv.ParseInt(after, 10, 64); err == nil {
		return n >= 0
	}
	_, err := time.Parse(time.RFC3339Nano, after)
	return err == nil
}

func text(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (a API) listProjectReleaseRequests(ctx context.Context, call apigen.ListProjectReleaseRequestsCall) (none apigen.ListProjectReleaseRequestsAnswer, _ error) {
	participant := strings.TrimSpace(call.Participant())
	if participant == "" && call.HasParticipant() {
		return none, &requests.Problem{Status: http.StatusBadRequest, Message: "participant names a participant: a user's subject or stored principal. Leave it out for every release request."}
	}
	l := requests.ProjectList{State: call.State(), Last: false, Repository: "", Agent: strings.TrimSpace(call.Agent()), Participant: participant, Limit: 0}
	var err error
	if l.Last, err = flag(ctx, "last"); err != nil {
		return none, err
	}
	if l.Limit, err = limit(ctx); err != nil {
		return none, err
	}
	if name := call.Repository(); name != "" {
		if l.Repository, err = a.Requests.ResolveRepository(ctx, call.ProjectID(), name); err != nil {
			return none, err
		}
	}
	v, err := a.Requests.ListProject(ctx, call.ProjectID(), l)
	if err != nil {
		return none, err
	}
	return apigen.ListProjectReleaseRequests200(many(v)), nil
}

func (a API) listReleaseRequestPlaces(ctx context.Context, call apigen.ListReleaseRequestPlacesCall) (none apigen.ListReleaseRequestPlacesAnswer, _ error) {
	places, err := a.Requests.Places(ctx, []string{call.ProjectID()}, listed(call.Requests()))
	if err != nil {
		return none, err
	}
	return apigen.ListReleaseRequestPlaces200(apigen.ReleaseRequestPlacesDto{Requests: places}), nil
}

func (a API) listPlacesOfReleaseRequests(ctx context.Context, call apigen.ListPlacesOfReleaseRequestsCall) (none apigen.ListPlacesOfReleaseRequestsAnswer, _ error) {
	projects, err := a.Requests.ResolveProjects(ctx, call.Project())
	if err != nil {
		return none, err
	}
	places, err := a.Requests.Places(ctx, projects, listed(call.Requests()))
	if err != nil {
		return none, err
	}
	return apigen.ListPlacesOfReleaseRequests200(apigen.ReleaseRequestPlacesDto{Requests: places}), nil
}

// listed are the words of a comma list.
func listed(s string) []string {
	var out []string
	for w := range strings.SplitSeq(s, ",") {
		if w = strings.TrimSpace(w); w != "" {
			out = append(out, w)
		}
	}
	return out
}

// limit is the query's limit, 0 without one.
func limit(ctx context.Context) (int, error) {
	raw := calls.QueryText(ctx, "limit")
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 0, &requests.Problem{Status: http.StatusBadRequest, Message: fmt.Sprintf("limit is a number from 1, not %q.", raw)}
	}
	return n, nil
}

func (a API) listReleaseRequests(ctx context.Context, call apigen.ListReleaseRequestsCall) (none apigen.ListReleaseRequestsAnswer, _ error) {
	n, err := limit(ctx)
	if err != nil {
		return none, err
	}
	agent := strings.TrimSpace(call.Agent())
	if agent == "" && call.HasAgent() { // a caller's mistake, not every request
		return none, &requests.Problem{Status: http.StatusBadRequest, Message: "agent names an agent: its id, or the name of a long-running one. Leave it out for every release request."}
	}
	participant := strings.TrimSpace(call.Participant())
	if participant == "" && call.HasParticipant() {
		return none, &requests.Problem{Status: http.StatusBadRequest, Message: "participant names a participant: a user's subject or stored principal. Leave it out for every release request."}
	}
	projects, err := a.Requests.ResolveProjects(ctx, call.Project())
	if err != nil {
		return none, err
	}
	v, err := a.Requests.ListAcross(ctx, projects, agent, participant, call.State(), n)
	if err != nil {
		return none, err
	}
	return apigen.ListReleaseRequests200(many(v)), nil
}

func (a API) listProjectLastReleases(ctx context.Context, call apigen.ListProjectLastReleasesCall) (none apigen.ListProjectLastReleasesAnswer, _ error) {
	v, err := a.Requests.LastReleases(ctx, call.ProjectID())
	if err != nil {
		return none, err
	}
	return apigen.ListProjectLastReleases200(many(v)), nil
}

// flag reads a query parameter that is true or false; left out it is false.
func flag(ctx context.Context, name string) (bool, error) {
	raw := strings.TrimSpace(calls.QueryText(ctx, name))
	if raw == "" {
		return false, nil
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		return false, &requests.Problem{Status: http.StatusBadRequest, Message: fmt.Sprintf("%s is true or false, not %q.", name, raw)}
	}
	return b, nil
}

// setReleaseRequestDeployHold sets or lifts the request's deploy hold (Java
// ReleaseRequests.setDeployHold).
func (a API) setReleaseRequestDeployHold(ctx context.Context, call apigen.SetReleaseRequestDeployHoldCall) (none apigen.SetReleaseRequestDeployHoldAnswer, _ error) {
	b, err := calls.Body(call.Body)
	if err != nil {
		return none, err
	}
	v, err := a.Requests.SetDeployHold(ctx, call.RepoID(), call.RequestID(), b.Hold, b.Reason, requests.CallerFrom(ctx))
	if err != nil {
		return none, err
	}
	return apigen.SetReleaseRequestDeployHold200(apigen.SetReleaseRequestDeployHoldResponse(one(v))), nil
}

// getReleaseRequestArtifacts answers what the request's release declares (Java
// ReleaseArtifactsDto).
func (a API) getReleaseRequestArtifacts(ctx context.Context, call apigen.GetReleaseRequestArtifactsCall) (none apigen.GetReleaseRequestArtifactsAnswer, _ error) {
	v, err := a.Requests.Artifacts(ctx, call.RepoID(), call.RequestID())
	if err != nil {
		return none, err
	}
	return apigen.GetReleaseRequestArtifacts200(v), nil
}

// getReleaseRequestReports answers the reports of the request's current fold (qits-3721).
func (a API) getReleaseRequestReports(ctx context.Context, call apigen.GetReleaseRequestReportsCall) (none apigen.GetReleaseRequestReportsAnswer, _ error) {
	v, err := a.Requests.Reports(ctx, call.RepoID(), call.RequestID())
	if err != nil {
		return none, err
	}
	return apigen.GetReleaseRequestReports200(v), nil
}

// listProjectFlakyTests answers the project's flaky tests, the newest failure
// first (qits-4741).
func (a API) listProjectFlakyTests(ctx context.Context, call apigen.ListProjectFlakyTestsCall) (none apigen.ListProjectFlakyTestsAnswer, _ error) {
	v, err := a.Requests.FlakyTestsOf(ctx, []string{call.ProjectID()})
	if err != nil {
		return none, err
	}
	return apigen.ListProjectFlakyTests200(v), nil
}

// listFlakyTests is listProjectFlakyTests over some projects or all of them
// (qits-5892).
func (a API) listFlakyTests(ctx context.Context, call apigen.ListFlakyTestsCall) (none apigen.ListFlakyTestsAnswer, _ error) {
	projects, err := a.Requests.ResolveProjects(ctx, call.Project())
	if err != nil {
		return none, err
	}
	v, err := a.Requests.FlakyTestsOf(ctx, projects)
	if err != nil {
		return none, err
	}
	return apigen.ListFlakyTests200(v), nil
}

// getProjectParity answers each repository's pact parity at its newest release
// (qits-3721).
func (a API) getProjectParity(ctx context.Context, call apigen.GetProjectParityCall) (none apigen.GetProjectParityAnswer, _ error) {
	unmatched, err := flag(ctx, "unmatched")
	if err != nil {
		return none, err
	}
	v, err := a.Requests.ProjectParity(ctx, call.ProjectID(), call.Repository(), unmatched)
	if err != nil {
		return none, err
	}
	return apigen.GetProjectParity200(v), nil
}

// fileParityTicket files an add or remove ticket for an entry of the project's
// parity (qits-3721).
func (a API) fileParityTicket(ctx context.Context, call apigen.FileParityTicketCall) (none apigen.FileParityTicketAnswer, _ error) {
	if err := a.Requests.AdmitParity(ctx, call.ProjectID(), requests.CallerFrom(ctx)); err != nil {
		return none, err
	}
	b, err := calls.Body(call.Body)
	if err != nil {
		return none, err
	}
	kind, err := calls.Member[string](b.Kind, "parityTicketBody", "kind")
	if err != nil {
		return none, err
	}
	entry := requests.ParityEntryRef{Provider: b.Provider, OperationID: b.OperationID, MadeBy: b.MadeBy}
	v, err := a.Requests.FileParityTicket(ctx, call.ProjectID(), entry, enum.Or(kind), requests.CallerFrom(ctx))
	switch {
	case err != nil:
		return none, err
	case v.Created: // by this call; 200 is one done before
		return apigen.FileParityTicket201(v.ParityActionDto), nil
	}
	return apigen.FileParityTicket200(v.ParityActionDto), nil
}

// ignoreParityEntry commits an entry's exclusion and puts it on a request.
func (a API) ignoreParityEntry(ctx context.Context, call apigen.IgnoreParityEntryCall) (none apigen.IgnoreParityEntryAnswer, _ error) {
	if err := a.Requests.AdmitParity(ctx, call.ProjectID(), requests.CallerFrom(ctx)); err != nil {
		return none, err
	}
	b, err := calls.Body(call.Body)
	if err != nil {
		return none, err
	}
	entry := requests.ParityEntryRef{Provider: b.Provider, OperationID: b.OperationID, MadeBy: b.MadeBy}
	v, err := a.Requests.IgnoreParityEntry(ctx, call.ProjectID(), entry, b.Reason, requests.CallerFrom(ctx))
	switch {
	case err != nil:
		return none, err
	case v.Created: // by this call; 200 is one done before
		return apigen.IgnoreParityEntry201(v.ParityActionDto), nil
	}
	return apigen.IgnoreParityEntry200(v.ParityActionDto), nil
}

// listReleaseRequestThreads lists the threads, unread comments only unless
// includeRead=true, and marks what it lists read for the caller. The review threads
// (qits-3639) are new: no Java controller serves them.
func (a API) listReleaseRequestThreads(ctx context.Context, call apigen.ListReleaseRequestThreadsCall) (none apigen.ListReleaseRequestThreadsAnswer, _ error) {
	include, err := flag(ctx, "includeRead")
	if err != nil {
		return none, err
	}
	v, err := a.Requests.Threads(ctx, call.RepoID(), call.RequestID(), include, requests.CallerFrom(ctx))
	if err != nil {
		return none, err
	}
	return apigen.ListReleaseRequestThreads200(apigen.ReleaseThreadsDto{Threads: v}), nil
}

func (a API) startReleaseRequestThread(ctx context.Context, call apigen.StartReleaseRequestThreadCall) (none apigen.StartReleaseRequestThreadAnswer, _ error) {
	b, err := calls.Body(call.Body)
	if err != nil {
		return none, err
	}
	var anchor *requests.AnchorAsked
	if b.Anchor != nil {
		anchor = &requests.AnchorAsked{Path: b.Anchor.Path, LineStart: int(b.Anchor.LineStart), LineEnd: int(enum.Or(b.Anchor.LineEnd))}
	}
	v, err := a.Requests.StartThread(ctx, call.RepoID(), call.RequestID(), b.Body, anchor, requests.CallerFrom(ctx))
	if err != nil {
		return none, err
	}
	return apigen.StartReleaseRequestThread201(v), nil
}

func (a API) addReleaseRequestThreadComment(ctx context.Context, call apigen.AddReleaseRequestThreadCommentCall) (none apigen.AddReleaseRequestThreadCommentAnswer, _ error) {
	b, err := calls.Body(call.Body)
	if err != nil {
		return none, err
	}
	v, err := a.Requests.Reply(ctx, call.RepoID(), call.RequestID(), call.ThreadID(), b.Body, requests.CallerFrom(ctx))
	if err != nil {
		return none, err
	}
	return apigen.AddReleaseRequestThreadComment201(v), nil
}

func (a API) editReleaseRequestThreadComment(ctx context.Context, call apigen.EditReleaseRequestThreadCommentCall) (none apigen.EditReleaseRequestThreadCommentAnswer, _ error) {
	b, err := calls.Body(call.Body)
	if err != nil {
		return none, err
	}
	v, err := a.Requests.EditComment(ctx, call.RepoID(), call.RequestID(), call.ThreadID(), call.CommentID(), b.Body, requests.CallerFrom(ctx))
	if err != nil {
		return none, err
	}
	return apigen.EditReleaseRequestThreadComment200(v), nil
}

func (a API) setReleaseRequestThreadResolved(ctx context.Context, call apigen.SetReleaseRequestThreadResolvedCall) (none apigen.SetReleaseRequestThreadResolvedAnswer, _ error) {
	b, err := calls.Body(call.Body)
	if err != nil {
		return none, err
	}
	resolved, err := calls.Member[bool](b.Resolved, "resolvedBody", "resolved")
	if err != nil {
		return none, err
	}
	v, err := a.Requests.SetResolved(ctx, call.RepoID(), call.RequestID(), call.ThreadID(), resolved, requests.CallerFrom(ctx))
	if err != nil {
		return none, err
	}
	return apigen.SetReleaseRequestThreadResolved200(v), nil
}

func (a API) getBranchDeliveries(ctx context.Context, call apigen.GetBranchDeliveriesCall) (none apigen.GetBranchDeliveriesAnswer, _ error) {
	project := call.Project()
	if project != "" {
		var err error
		if project, err = a.Requests.ResolveProject(ctx, project); err != nil {
			return none, err
		}
	}
	v, err := a.Requests.BranchDeliveries(ctx, call.Branch(), call.Repository(), project)
	if err != nil {
		return none, err
	}
	return apigen.GetBranchDeliveries200(v), nil
}

func (a API) getBranchFamily(ctx context.Context, call apigen.GetBranchFamilyCall) (none apigen.GetBranchFamilyAnswer, _ error) {
	v, err := a.Requests.BranchFamily(ctx, call.Branch())
	if err != nil {
		return none, err
	}
	return apigen.GetBranchFamily200(v), nil
}

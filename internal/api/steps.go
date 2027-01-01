package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/calls"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// The project-wide step reads, and a step's cancel and rerun (qits-3953):
// what runs, what runs next and what waits, across a project's requests;
// the parity of the removed `qits ci runs`, `run`, `cancel` and `retry`.

func (a API) listProjectReleaseSteps(ctx context.Context, call apigen.ListProjectReleaseStepsCall) (none apigen.ListProjectReleaseStepsAnswer, _ error) {
	f, err := queue.ParseFilter(call.State(), call.Repository(), call.Request(), calls.QueryText(ctx, "limit"))
	if err != nil {
		return none, &requests.Problem{Status: http.StatusBadRequest, Message: err.Error() + "."}
	}
	v, err := a.Requests.QueueReader().Steps(ctx, []string{call.ProjectID()}, f)
	if err != nil {
		return none, err
	}
	return apigen.ListProjectReleaseSteps200(v), nil
}

func (a API) getProjectReleaseStep(ctx context.Context, call apigen.GetProjectReleaseStepCall) (none apigen.GetProjectReleaseStepAnswer, _ error) {
	id, err := call.StepRunID()
	if err != nil {
		return none, noStep(ctx)
	}
	v, err := a.Requests.QueueReader().Step(ctx, call.ProjectID(), id)
	if errors.Is(err, queue.ErrNoStep) {
		return none, noStep(ctx)
	}
	if err != nil {
		return none, err
	}
	return apigen.GetProjectReleaseStep200(apigen.ReleaseProjectStepRunAnswerDto{Step: v}), nil
}

// listReleaseSteps is listProjectReleaseSteps over some projects or all of them,
// in one queue (qits-5892).
func (a API) listReleaseSteps(ctx context.Context, call apigen.ListReleaseStepsCall) (none apigen.ListReleaseStepsAnswer, _ error) {
	f, err := queue.ParseFilter(call.State(), call.Repository(), call.Request(), calls.QueryText(ctx, "limit"))
	if err != nil {
		return none, &requests.Problem{Status: http.StatusBadRequest, Message: err.Error() + "."}
	}
	projects, err := a.Requests.ResolveProjects(ctx, call.Project())
	if err != nil {
		return none, err
	}
	v, err := a.Requests.QueueReader().Steps(ctx, projects, f)
	if err != nil {
		return none, err
	}
	return apigen.ListReleaseSteps200(v), nil
}

func (a API) getReleaseStep(ctx context.Context, call apigen.GetReleaseStepCall) (none apigen.GetReleaseStepAnswer, _ error) {
	id, err := call.StepRunID()
	if err != nil {
		return none, noStep(ctx)
	}
	v, err := a.Requests.QueueReader().Step(ctx, "", id)
	if errors.Is(err, queue.ErrNoStep) {
		return none, noStep(ctx)
	}
	if err != nil {
		return none, err
	}
	return apigen.GetReleaseStep200(apigen.ReleaseProjectStepRunAnswerDto{Step: v}), nil
}

func noStep(ctx context.Context) error {
	return requests.Missing(requests.NoSuchStepRun, "No step run %s here.", calls.PathText(ctx, "stepRunId"))
}

// getReleasePreparers answers the targets' release preparers and what each runs. When
// they cannot be read it is 503, never an empty list, which would say
// that there are none.
func (a API) getReleasePreparers(ctx context.Context, _ apigen.GetReleasePreparersCall) (none apigen.GetReleasePreparersAnswer, _ error) {
	v, err := a.Requests.QueueReader().ReadPreparers(ctx)
	if errors.Is(err, queue.ErrNoPreparers) {
		a.Log.Info("the release preparers could not be read", "error", err)
		return none, &requests.Problem{Status: http.StatusServiceUnavailable, Code: "PREPARERS_UNAVAILABLE", Message: "The release preparers could not be read; ask again shortly."}
	}
	if err != nil {
		return none, err
	}
	return apigen.GetReleasePreparers200(v), nil
}

// listReleaseNodes answers which nodes take release requests now. When the nodes
// cannot be read it is 503, never an empty list or an older answer: whoever asks
// opens requests by it (qits-5764).
func (a API) listReleaseNodes(ctx context.Context, _ apigen.ListReleaseNodesCall) (none apigen.ListReleaseNodesAnswer, _ error) {
	v, err := a.Requests.QueueReader().ReadNodes(ctx)
	if errors.Is(err, queue.ErrNoNodes) {
		a.Log.Info("the nodes for releases could not be read", "error", err)
		return none, &requests.Problem{Status: http.StatusServiceUnavailable, Code: "NODES_UNAVAILABLE", Message: "The nodes for releases could not be read; ask again shortly."}
	}
	if err != nil {
		return none, err
	}
	return apigen.ListReleaseNodes200(v), nil
}

// listRepositoryBuildMemory answers each repository's learned historical
// build-stage memory in MiB, with the typical fallback (qits-6127).
func (a API) listRepositoryBuildMemory(ctx context.Context, _ apigen.ListRepositoryBuildMemoryCall) (none apigen.ListRepositoryBuildMemoryAnswer, _ error) {
	v, err := a.Requests.QueueReader().ReadBuildMemory(ctx)
	if errors.Is(err, queue.ErrNoBuildMemory) {
		a.Log.Info("the repository build memory could not be read", "error", err)
		return none, &requests.Problem{Status: http.StatusServiceUnavailable, Code: "BUILD_MEMORY_UNAVAILABLE", Message: "The repository build memory could not be read; ask again shortly."}
	}
	if err != nil {
		return none, err
	}
	return apigen.ListRepositoryBuildMemory200(v), nil
}

// cancelReleaseRequestStep stops a live step; the caller's name and reason are kept in
// its detail.
func (a API) cancelReleaseRequestStep(ctx context.Context, call apigen.CancelReleaseRequestStepCall) (none apigen.CancelReleaseRequestStepAnswer, _ error) {
	b, err := calls.OptionalBody(call.Body)
	if err != nil {
		return none, err
	}
	v, id, err := a.stepOf(ctx, call, a.Requests.MaySteer)
	if err != nil {
		return none, err
	}
	c := requests.CallerFrom(ctx)
	_, err = a.Checkout.Cancel(ctx, v.ID, id, c.Principal, b.Reason)
	switch {
	case errors.Is(err, checkout.ErrNoStep):
		return none, noStep(ctx)
	case errors.Is(err, checkout.ErrNotCancellable):
		return none, &requests.Problem{Status: http.StatusConflict, Code: "STEP_NOT_CANCELLABLE", Message: "Step " + calls.PathText(ctx, "stepRunId") + " of " + v.QualifiedID + " is not cancelled: " + why(err, checkout.ErrNotCancellable) + "."}
	case errors.Is(err, checkout.ErrBusy), errors.Is(err, checkout.ErrNotStopped):
		a.Log.Warn("a step could not be cancelled now", "step", id, "error", err)
		return none, &requests.Problem{Status: http.StatusServiceUnavailable, Code: "STEP_CANCEL_BUSY", Message: "Step " + calls.PathText(ctx, "stepRunId") + " is not cancelled yet: " + err.Error() + "; ask again."}
	case err != nil:
		return none, err
	}
	s, err := a.Requests.QueueReader().Step(ctx, v.ProjectID, id)
	if err != nil {
		return none, err
	}
	return apigen.CancelReleaseRequestStep200(apigen.ReleaseProjectStepRunAnswerDto{Step: s}), nil
}

// rerunReleaseRequestStep runs the pipeline that holds the step again: a step never
// runs alone, since the steps before it make what it reads.
func (a API) rerunReleaseRequestStep(ctx context.Context, call apigen.RerunReleaseRequestStepCall) (none apigen.RerunReleaseRequestStepAnswer, _ error) {
	v, id, err := a.stepOf(ctx, call, a.Requests.MayRerun)
	if err != nil {
		return none, err
	}
	conflict := func(why string) error {
		return &requests.Problem{Status: http.StatusConflict, Code: "STEP_NOT_RERUNNABLE", Message: "Step " + calls.PathText(ctx, "stepRunId") + " of " + v.QualifiedID + " cannot run again now: " + why + "."}
	}
	if v.State == requests.Queued || v.QueuedBehind != nil {
		return none, conflict("its request is queued behind another one and folds nothing yet")
	}
	if !slices.Contains(requests.ListedOpenStates, v.State) {
		return none, conflict("its request ended (" + v.State + ")")
	}
	run, w, err := a.Checkout.StepRun(ctx, v.ID, id)
	if errors.Is(err, checkout.ErrNoStep) {
		return none, noStep(ctx)
	}
	if err != nil {
		return none, err
	}
	if run.Generation < w.Generation {
		return none, conflict("it belongs to an older move of its worktree; the newer one runs instead")
	}
	if w.Kind == apigen.ReleaseWorktreeKindFold.String() {
		// An automation's step is refused by Regenerate; a release's needs no fold.
		if err := requests.Foldless(v.QualifiedID, v.State, v.Detail); err != nil {
			return none, conflict(strings.TrimSuffix(err.Error(), "."))
		}
	}
	c := requests.CallerFrom(ctx)
	var scope apigen.ReleaseStepRerunDtoScope
	var detail string
	switch w.Kind {
	case apigen.ReleaseWorktreeKindFold.String():
		scope, detail = apigen.ReleaseStepRerunDtoScopeQa, "The fold's pipeline runs again; unchanged dependency steps are skipped."
		if err := a.Checkout.Rerun(ctx, v.ID); errors.Is(err, checkout.ErrNotRerunnable) {
			return none, conflict(why(err, checkout.ErrNotRerunnable))
		} else if err != nil {
			return none, err
		}
	case apigen.ReleaseWorktreeKindAutomation.String():
		scope, detail = apigen.ReleaseStepRerunDtoScopeAutomation, "The automation "+w.Name+" runs again."
		if _, err := a.Requests.Regenerate(ctx, call.RepoID(), v.ID, w.Name, c); err != nil {
			return none, err
		}
	case apigen.ReleaseWorktreeKindRelease.String(), apigen.ReleaseWorktreeKindReleaseCommit.String():
		scope, detail = apigen.ReleaseStepRerunDtoScopePublish, "The release's publish phase runs again if it failed or if qits-artifacts lacks what it published; one that runs is left as it is."
		if (v.State == requests.Failed || v.State == requests.Ready) && v.Version == nil {
			// The release failed before its tag (qits-3966, qits-5794): the release
			// commit and the tag are tried again.
			detail = "The release is tried again: the request is READY again, and its release commit and tag run anew."
		}
		if _, err := a.Requests.RerunPublish(ctx, call.RepoID(), v.ID, c); err != nil {
			return none, err
		}
	case apigen.ReleaseWorktreeKindSource.String():
		// A step of a request from before qits-5504.
		return none, conflict("it ran in a worktree of the branch " + w.Name + ", and a request has none any more; run a step of the fold again instead")
	default:
		return none, conflict("its worktree kind " + w.Kind + " has no rerun")
	}
	s, err := a.Requests.QueueReader().Step(ctx, v.ProjectID, id)
	if err != nil {
		return none, err
	}
	return apigen.RerunReleaseRequestStep200(apigen.ReleaseStepRerunDto{Step: s, Scope: scope, Detail: detail}), nil
}

// stepCall is the call of a step write.
type stepCall interface {
	RepoID() string
	RequestID() string
	StepRunID() (int64, error)
}

// stepOf resolves the request of a step write and admits the caller by
// may, the write's rule; it answers the step run's id.
func (a API) stepOf(ctx context.Context, call stepCall, may func(ctx context.Context, repoID, ref string, c requests.Caller) (requests.View, error)) (requests.View, int64, error) {
	v, err := may(ctx, call.RepoID(), call.RequestID(), requests.CallerFrom(ctx))
	if err != nil {
		return v, 0, err
	}
	id, err := call.StepRunID()
	if err != nil {
		return v, 0, noStep(ctx)
	}
	return v, id, nil
}

// why is err's own reason, without the sentinel it wraps.
func why(err, sentinel error) string {
	return strings.TrimPrefix(err.Error(), sentinel.Error()+": ")
}

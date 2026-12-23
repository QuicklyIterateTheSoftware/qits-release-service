package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// The project-wide step reads, and a step's cancel and rerun (qits-3953):
// what runs, what runs next and what waits, across a project's requests;
// the parity of the removed `qits ci runs`, `run`, `cancel` and `retry`.

func (h handlers) stepRoutes(m map[string]http.Handler) {
	m["GET "+Prefix+"/projects/{projectId}/steps"] = h.serve(h.projectSteps)
	m["GET "+Prefix+"/projects/{projectId}/steps/{stepRunId}"] = h.serve(h.projectStep)
	m["GET "+Prefix+"/preparers"] = h.serve(h.preparers)
	m["POST "+request+"/{requestId}/steps/{stepRunId}/cancel"] = h.serve(h.cancelStep)
	m["POST "+request+"/{requestId}/steps/{stepRunId}/rerun"] = h.serve(h.rerunStep)
}

func (h handlers) projectSteps(r *http.Request) (int, any, error) {
	q := r.URL.Query()
	f, err := queue.ParseFilter(q.Get("state"), q.Get("repository"), q.Get("request"), q.Get("limit"))
	if err != nil {
		return 0, nil, &requests.Problem{Status: http.StatusBadRequest, Message: err.Error() + "."}
	}
	a, err := h.s.QueueReader().Steps(r.Context(), r.PathValue("projectId"), f)
	return http.StatusOK, a, err
}

type stepAnswer struct {
	Step queue.StepView `json:"step"`
}

func (h handlers) projectStep(r *http.Request) (int, any, error) {
	id, err := strconv.ParseInt(r.PathValue("stepRunId"), 10, 64)
	if err != nil {
		return 0, nil, noStep(r)
	}
	v, err := h.s.QueueReader().Step(r.Context(), r.PathValue("projectId"), id)
	if errors.Is(err, queue.ErrNoStep) {
		return 0, nil, noStep(r)
	}
	return http.StatusOK, stepAnswer{v}, err
}

func noStep(r *http.Request) error {
	return requests.Missing(requests.NoSuchStepRun, "No step run %s here.", r.PathValue("stepRunId"))
}

// preparers answers the targets' release preparers and what each runs. When
// qits-system cannot be read it is 503, never an empty list, which would say
// that there are none.
func (h handlers) preparers(r *http.Request) (int, any, error) {
	a, err := h.s.QueueReader().ReadPreparers(r.Context())
	if errors.Is(err, queue.ErrNoPreparers) {
		h.log.Warn("the release preparers could not be read", "error", err)
		return 0, nil, &requests.Problem{Status: http.StatusServiceUnavailable, Code: "PREPARERS_UNAVAILABLE", Message: "The release preparers could not be read from qits-system; ask again shortly."}
	}
	return http.StatusOK, a, err
}

type cancelBody struct {
	Reason string `json:"reason"`
}

// cancelStep stops a live step; the caller's name and reason are kept in
// its detail.
func (h handlers) cancelStep(r *http.Request) (int, any, error) {
	var b cancelBody
	if err := decode(r, &b, false); err != nil {
		return 0, nil, err
	}
	v, id, err := h.stepOf(r, h.s.MaySteer)
	if err != nil {
		return 0, nil, err
	}
	c := requests.CallerFrom(r.Context())
	_, err = h.c.Cancel(r.Context(), v.ID, id, c.Principal, b.Reason)
	switch {
	case errors.Is(err, checkout.ErrNoStep):
		return 0, nil, noStep(r)
	case errors.Is(err, checkout.ErrNotCancellable):
		return 0, nil, &requests.Problem{Status: http.StatusConflict, Code: "STEP_NOT_CANCELLABLE", Message: "Step " + r.PathValue("stepRunId") + " of " + v.QualifiedID + " is not cancelled: " + why(err, checkout.ErrNotCancellable) + "."}
	case errors.Is(err, checkout.ErrBusy), errors.Is(err, checkout.ErrNotStopped):
		h.log.Warn("a step could not be cancelled now", "step", id, "error", err)
		return 0, nil, &requests.Problem{Status: http.StatusServiceUnavailable, Code: "STEP_CANCEL_BUSY", Message: "Step " + r.PathValue("stepRunId") + " is not cancelled yet: " + err.Error() + "; ask again."}
	case err != nil:
		return 0, nil, err
	}
	s, err := h.s.QueueReader().Step(r.Context(), v.ProjectID, id)
	return http.StatusOK, stepAnswer{s}, err
}

// The scopes of a step's rerun.
const (
	scopeQA         = "QA"
	scopeAutomation = "AUTOMATION"
	scopePublish    = "PUBLISH"
	scopeSource     = "SOURCE"
)

type rerunAnswer struct {
	Step   queue.StepView `json:"step"`
	Scope  string         `json:"scope"`
	Detail string         `json:"detail"`
}

// rerunStep runs the pipeline that holds the step again: a step never
// runs alone, since the steps before it make what it reads.
func (h handlers) rerunStep(r *http.Request) (int, any, error) {
	v, id, err := h.stepOf(r, h.s.MayRerun)
	if err != nil {
		return 0, nil, err
	}
	conflict := func(why string) error {
		return &requests.Problem{Status: http.StatusConflict, Code: "STEP_NOT_RERUNNABLE", Message: "Step " + r.PathValue("stepRunId") + " of " + v.QualifiedID + " cannot run again now: " + why + "."}
	}
	if v.State == requests.Queued || v.QueuedBehind != nil {
		return 0, nil, conflict("its request is queued behind another one and folds nothing yet")
	}
	if !slices.Contains(requests.ListedOpenStates, v.State) {
		return 0, nil, conflict("its request ended (" + v.State + ")")
	}
	run, w, err := h.c.StepRun(r.Context(), v.ID, id)
	if errors.Is(err, checkout.ErrNoStep) {
		return 0, nil, noStep(r)
	}
	if err != nil {
		return 0, nil, err
	}
	if run.Generation < w.Generation {
		return 0, nil, conflict("it belongs to an older move of its worktree; the newer one runs instead")
	}
	c := requests.CallerFrom(r.Context())
	var scope, detail string
	switch w.Kind {
	case checkout.KindFold:
		scope, detail = scopeQA, "The fold's pipeline runs again; unchanged dependency steps are skipped."
		if err := h.c.Rerun(r.Context(), v.ID); errors.Is(err, checkout.ErrNotRerunnable) {
			return 0, nil, conflict(why(err, checkout.ErrNotRerunnable))
		} else if err != nil {
			return 0, nil, err
		}
	case checkout.KindAutomation:
		scope, detail = scopeAutomation, "The automation "+w.Name+" runs again."
		if _, err := h.s.Regenerate(r.Context(), r.PathValue("repoId"), v.ID, w.Name, c); err != nil {
			return 0, nil, err
		}
	case checkout.KindRelease, checkout.KindReleaseCommit:
		scope, detail = scopePublish, "The release's publish phase runs again if it failed; one that runs or passed is left as it is."
		if v.State == requests.Failed && v.Version == nil {
			// The release failed before its tag (qits-3966): the release
			// commit and the tag are tried again.
			detail = "The release is tried again: the request is READY again, and its release commit and tag run anew."
		}
		if _, err := h.s.RerunPublish(r.Context(), r.PathValue("repoId"), v.ID, c); err != nil {
			return 0, nil, err
		}
	case checkout.KindSource:
		scope, detail = scopeSource, "The pipeline of "+w.Name+" runs again; unchanged dependency steps are skipped."
		if err := h.c.RerunSource(r.Context(), w); errors.Is(err, checkout.ErrNotRerunnableStep) {
			return 0, nil, conflict(why(err, checkout.ErrNotRerunnableStep))
		} else if err != nil {
			return 0, nil, err
		}
	default:
		return 0, nil, conflict("its worktree kind " + w.Kind + " has no rerun")
	}
	s, err := h.s.QueueReader().Step(r.Context(), v.ProjectID, id)
	return http.StatusOK, rerunAnswer{s, scope, detail}, err
}

// stepOf resolves the request of a step write and admits the caller by
// may, the write's rule; it answers the step run's id.
func (h handlers) stepOf(r *http.Request, may func(ctx context.Context, repoID, ref string, c requests.Caller) (requests.View, error)) (requests.View, int64, error) {
	v, err := may(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"), requests.CallerFrom(r.Context()))
	if err != nil {
		return v, 0, err
	}
	id, err := strconv.ParseInt(r.PathValue("stepRunId"), 10, 64)
	if err != nil {
		return v, 0, noStep(r)
	}
	return v, id, nil
}

// why is err's own reason, without the sentinel it wraps.
func why(err, sentinel error) string {
	return strings.TrimPrefix(err.Error(), sentinel.Error()+": ")
}

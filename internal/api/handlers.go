package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-release-service/internal/app"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// Handlers are the implemented routes, by pattern: those of qits-3375,
// whose bodies and answers are the Java API's, and the standing checkout's
// reads of qits-3376, which are new.
func Handlers(s *requests.Service, c *checkout.Service, log *slog.Logger) map[string]http.Handler {
	h := handlers{s, c, log}
	m := map[string]http.Handler{
		"POST " + request:                                                           h.serve(h.open),
		"GET " + request:                                                            h.serve(h.list),
		"GET " + request + "/{requestId}":                                           h.serve(h.get),
		"POST " + request + "/{requestId}/sources":                                  h.serve(h.join),
		"POST " + request + "/{requestId}/sources/priority":                         h.serve(h.priority),
		"POST " + request + "/{requestId}/sources/move":                             h.serve(h.move),
		"POST " + request + "/{requestId}/withdraw":                                 h.serve(h.withdraw),
		"GET " + request + "/{requestId}/commits":                                   h.serve(h.commits),
		"GET " + request + "/{requestId}/changes":                                   h.serve(h.changes),
		"GET " + request + "/{requestId}/changes/diff":                              h.serve(h.diff),
		"GET " + request + "/{requestId}/changes/submodule":                         h.serve(h.submodule),
		"GET " + request + "/{requestId}/changes/submodule/diff":                    h.serve(h.submoduleDiff),
		"GET " + request + "/{requestId}/checkout":                                  h.serve(h.checkout),
		"GET " + request + "/{requestId}/steps":                                     h.serve(h.steps),
		"GET " + request + "/{requestId}/pipelines":                                 h.serve(h.pipelines),
		"GET " + request + "/{requestId}/builds":                                    h.serve(h.builds),
		"GET " + request + "/{requestId}/steps/{stepRunId}/log":                     h.serve(h.stepLog),
		"POST " + request + "/{requestId}/approve":                                  h.serve(h.decide(requests.DecisionApproved)),
		"POST " + request + "/{requestId}/decline":                                  h.serve(h.decide(requests.DecisionDeclined)),
		"GET " + request + "/{requestId}/approval-eligibility":                      h.serve(h.eligibility),
		"GET " + request + "/{requestId}/approvals":                                 h.serve(h.approvals),
		"POST " + request + "/{requestId}/pipeline/{phase}/rerun":                   h.serve(h.rerun),
		"PUT " + request + "/{requestId}/deploy-hold":                               h.serve(h.deployHold),
		"GET " + request + "/{requestId}/artifacts":                                 h.serve(h.artifacts),
		"GET " + request + "/{requestId}/reports":                                   h.serve(h.reports),
		"POST " + request + "/{requestId}/upstream-overrides":                       h.serve(h.override),
		"GET " + request + "/{requestId}/automations":                               h.serve(h.automations),
		"POST " + request + "/{requestId}/automations/{kind}/runs":                  h.serve(h.regenerate),
		"POST " + request + "/{requestId}/automations/waivers":                      h.serve(h.waive),
		"GET " + request + "/{requestId}/dependency-changes":                        h.serve(h.dependencyChanges),
		"GET " + request + "/{requestId}/threads":                                   h.serve(h.threads),
		"POST " + request + "/{requestId}/threads":                                  h.serve(h.startThread),
		"POST " + request + "/{requestId}/threads/{threadId}/comments":              h.serve(h.reply),
		"PATCH " + request + "/{requestId}/threads/{threadId}/comments/{commentId}": h.serve(h.editComment),
		"PUT " + request + "/{requestId}/threads/{threadId}/resolved":               h.serve(h.resolved),
		"GET " + Prefix + "/projects/{projectId}/release-requests":                  h.serve(h.projectList),
		"GET " + Prefix + "/projects/{projectId}/release-requests/{ref}":            h.serve(h.projectGet),
		"GET " + Prefix + "/projects/{projectId}/last-releases":                     h.serve(h.projectLastReleases),
		"GET " + Prefix + "/projects/{projectId}/parity":                            h.serve(h.projectParity),
		"GET " + Prefix + "/projects/{projectId}/flaky-tests":                       h.serve(h.projectFlakyTests),
		"POST " + Prefix + "/projects/{projectId}/parity/tickets":                   h.serve(h.parityTicket),
		"POST " + Prefix + "/projects/{projectId}/parity/ignores":                   h.serve(h.parityIgnore),
		"GET " + Prefix + "/branch-deliveries":                                      h.serve(h.branchDeliveries),
	}
	h.stepRoutes(m)
	h.moveRoutes(m)
	return m
}

type handlers struct {
	s   *requests.Service
	c   *checkout.Service
	log *slog.Logger
}

// One answer each, in the Java envelopes.
type (
	one struct {
		Request requests.View `json:"request"`
	}
	many struct {
		Requests []requests.View `json:"requests"`
	}
	asked struct {
		Request   requests.View      `json:"request"`
		Placement requests.Placement `json:"placement"`
	}
)

// branchBody is the body of open and join: the branch and an optional
// priority. Priority's body names it too.
type branchBody struct {
	Branch   string `json:"branch"`
	Priority string `json:"priority"`
	// Changes, on open only: the dependency bump qits-maintenance asks for.
	Changes json.RawMessage `json:"changes"`
}

type moveBody struct {
	Branch string `json:"branch"`
	Reason string `json:"reason"`
}

type withdrawBody struct {
	Reason string `json:"reason"`
}

func (h handlers) open(r *http.Request) (int, any, error) {
	var b branchBody
	if err := decode(r, &b, true); err != nil {
		return 0, nil, err
	}
	if len(b.Changes) > 0 && string(b.Changes) != "null" {
		a, err := h.s.AskBump(r.Context(), r.PathValue("repoId"), b.Branch, b.Priority, b.Changes, requests.CallerFrom(r.Context()))
		return http.StatusOK, asked{a.Request, a.Placement}, err
	}
	a, err := h.s.Open(r.Context(), r.PathValue("repoId"), b.Branch, b.Priority, requests.CallerFrom(r.Context()))
	return http.StatusOK, asked{a.Request, a.Placement}, err
}

func (h handlers) join(r *http.Request) (int, any, error) {
	var b branchBody
	if err := decode(r, &b, true); err != nil {
		return 0, nil, err
	}
	a, err := h.s.Join(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"), b.Branch, b.Priority, requests.CallerFrom(r.Context()))
	return http.StatusOK, asked{a.Request, a.Placement}, err
}

func (h handlers) priority(r *http.Request) (int, any, error) {
	var b branchBody
	if err := decode(r, &b, true); err != nil {
		return 0, nil, err
	}
	v, err := h.s.SetPriority(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"), b.Branch, b.Priority, requests.CallerFrom(r.Context()))
	return http.StatusOK, one{v}, err
}

func (h handlers) move(r *http.Request) (int, any, error) {
	var b moveBody
	if err := decode(r, &b, true); err != nil {
		return 0, nil, err
	}
	m, err := h.s.Move(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"), b.Branch, b.Reason, requests.CallerFrom(r.Context()))
	return http.StatusOK, m, err
}

func (h handlers) withdraw(r *http.Request) (int, any, error) {
	var b withdrawBody
	if err := decode(r, &b, false); err != nil {
		return 0, nil, err
	}
	v, err := h.s.Withdraw(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"), b.Reason, requests.CallerFrom(r.Context()))
	return http.StatusOK, one{v}, err
}

func (h handlers) list(r *http.Request) (int, any, error) {
	v, err := h.s.List(r.Context(), r.PathValue("repoId"), r.URL.Query().Get("state"))
	return http.StatusOK, many{v}, err
}

func (h handlers) get(r *http.Request) (int, any, error) {
	v, err := h.s.Get(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"))
	return h.watched(r, v, err)
}

// watchedBody is GET on one request: Java's envelope, and beside it the
// request's standing checkout (new), so one read follows the whole request.
type watchedBody struct {
	Request  requests.View  `json:"request"`
	Checkout checkout.Watch `json:"checkout"`
}

// watched answers v with its standing checkout.
func (h handlers) watched(r *http.Request, v requests.View, err error) (int, any, error) {
	if err != nil {
		return 0, nil, err
	}
	w, err := h.c.Watch(r.Context(), v.ID)
	return http.StatusOK, watchedBody{v, w}, err
}

func (h handlers) commits(r *http.Request) (int, any, error) {
	c, err := h.s.CommitsOf(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"))
	return http.StatusOK, c, err
}

func (h handlers) changes(r *http.Request) (int, any, error) {
	c, err := h.s.ChangesOf(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"))
	return http.StatusOK, c, err
}

func (h handlers) diff(r *http.Request) (int, any, error) {
	d, err := h.s.DiffOf(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"), r.URL.Query().Get("path"))
	return http.StatusOK, d, err
}

func (h handlers) submodule(r *http.Request) (int, any, error) {
	q := r.URL.Query()
	c, err := h.s.SubmoduleOf(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"), q.Get("path"))
	return http.StatusOK, c, err
}

func (h handlers) submoduleDiff(r *http.Request) (int, any, error) {
	q := r.URL.Query()
	d, err := h.s.SubmoduleDiffOf(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"), q.Get("path"), q.Get("file"))
	return http.StatusOK, d, err
}

// checkout answers the request's volume and worktrees, read with the
// request's own caller rules.
func (h handlers) checkout(r *http.Request) (int, any, error) {
	v, err := h.s.Get(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"))
	if err != nil {
		return 0, nil, err
	}
	c, err := h.c.Read(r.Context(), v.ID)
	return http.StatusOK, c, err
}

// steps answers the request's step runs, newest first.
func (h handlers) steps(r *http.Request) (int, any, error) {
	v, err := h.s.Get(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"))
	if err != nil {
		return 0, nil, err
	}
	steps, err := h.c.Steps(r.Context(), v.ID)
	return http.StatusOK, stepsBody{steps}, err
}

// pipelines answers the request's pipelines, newest first, each with its
// jobs and their steps.
func (h handlers) pipelines(r *http.Request) (int, any, error) {
	v, err := h.s.Get(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"))
	if err != nil {
		return 0, nil, err
	}
	p, err := h.c.Pipelines(r.Context(), v.ID)
	return http.StatusOK, pipelinesBody{p}, err
}

// builds answers the request's history by fold, newest first: each fold's
// verdict, release, phases and pipelines (qits-3929).
func (h handlers) builds(r *http.Request) (int, any, error) {
	b, err := requests.ReadBuilds(r.Context(), h.s, r.PathValue("repoId"), r.PathValue("requestId"), h.c.Pipelines,
		func(p checkout.PipelineView) string { return p.FoldSha }, checkout.PipelineView.Attempts)
	return http.StatusOK, b, err
}

// decisionBody is the body of approve and decline (Java ApprovalDecisionRequest).
type decisionBody struct {
	MergedSha string  `json:"mergedSha"`
	Note      *string `json:"note"`
	// Kind (qits-4032): SHA (the default) or REQUEST; a decline takes SHA only.
	Kind string `json:"kind"`
}

// decide approves or declines the fold mergedSha names.
func (h handlers) decide(decision string) func(*http.Request) (int, any, error) {
	return func(r *http.Request) (int, any, error) {
		var b decisionBody
		if err := decode(r, &b, false); err != nil {
			return 0, nil, err
		}
		v, err := h.s.DecideKind(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"), decision, b.Kind, b.MergedSha, b.Note,
			requests.CallerFrom(r.Context()))
		return http.StatusOK, one{v}, err
	}
}

func (h handlers) eligibility(r *http.Request) (int, any, error) {
	e, err := h.s.EligibilityOf(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"), requests.CallerFrom(r.Context()))
	return http.StatusOK, struct {
		Eligibility requests.Eligibility `json:"eligibility"`
	}{e}, err
}

func (h handlers) approvals(r *http.Request) (int, any, error) {
	a, err := h.s.Approvals(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"))
	return http.StatusOK, struct {
		Approvals []requests.ApprovalView `json:"approvals"`
	}{a}, err
}

type overrideBody struct {
	UpstreamRequestID string  `json:"upstreamRequestId"`
	Note              *string `json:"note"`
}

func (h handlers) override(r *http.Request) (int, any, error) {
	var b overrideBody
	if err := decode(r, &b, false); err != nil {
		return 0, nil, err
	}
	v, err := h.s.Override(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"), b.UpstreamRequestID, b.Note, requests.CallerFrom(r.Context()))
	return http.StatusOK, one{v}, err
}

// automations lists the kinds of the request's fold (Java's maintenance
// GET .../automations).
func (h handlers) automations(r *http.Request) (int, any, error) {
	v, err := h.s.AutomationList(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"))
	return http.StatusOK, v, err
}

// regenerate owes one kind a run again: 202 with the kind's row id.
func (h handlers) regenerate(r *http.Request) (int, any, error) {
	id, err := h.s.Regenerate(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"), r.PathValue("kind"), requests.CallerFrom(r.Context()))
	return http.StatusAccepted, struct {
		ID string `json:"id"`
	}{id}, err
}

type waiverBody struct {
	FoldSha string `json:"foldSha"`
	Reason  string `json:"reason"`
}

func (h handlers) waive(r *http.Request) (int, any, error) {
	var b waiverBody
	if err := decode(r, &b, true); err != nil {
		return 0, nil, err
	}
	v, err := h.s.Waive(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"), b.FoldSha, b.Reason, requests.CallerFrom(r.Context()))
	return http.StatusOK, one{v}, err
}

func (h handlers) dependencyChanges(r *http.Request) (int, any, error) {
	v, err := h.s.DependencyChanges(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"))
	return http.StatusOK, v, err
}

// rerun runs a phase of the request's fold again (Java
// ReleaseRequests.java:3640-3725). QA asks the fold's failed automations
// again and runs the fold's build again on its standing checkout; PUBLISH runs a failed publish phase again; DEPLOY
// re-arms a failed deployment verdict.
func (h handlers) rerun(r *http.Request) (int, any, error) {
	v, err := h.s.MayRerun(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"), requests.CallerFrom(r.Context()))
	if err != nil {
		return 0, nil, err
	}
	if v.State == requests.Queued || v.QueuedBehind != nil {
		return 0, nil, &requests.Problem{Status: http.StatusConflict, Message: fmt.Sprintf("Release request %s is queued behind %s: nothing is folded for it yet, so nothing of it can be run again.", v.QualifiedID, text(v.QueuedBehindQualifiedID))}
	}
	switch strings.ToUpper(strings.TrimSpace(r.PathValue("phase"))) {
	case "QA":
	case "PUBLISH":
		v, err := h.s.RerunPublish(r.Context(), r.PathValue("repoId"), v.ID, requests.CallerFrom(r.Context()))
		return http.StatusOK, one{v}, err
	case "DEPLOY":
		v, err := h.s.RerunDeploy(r.Context(), r.PathValue("repoId"), v.ID, requests.CallerFrom(r.Context()))
		return http.StatusOK, one{v}, err
	default:
		return 0, nil, &requests.Problem{Status: http.StatusBadRequest, Message: fmt.Sprintf("Unknown pipeline phase '%s': expected QA, PUBLISH or DEPLOY — the three phases of a release.", r.PathValue("phase"))}
	}
	// The fold's failed automations are asked again first (qits-4060): a
	// kind that failed before any step ran (a refused bump) rejects the
	// request with no build to run again, and is retried only here.
	again, err := h.s.RerunAutomations(r.Context(), r.PathValue("repoId"), v.ID, requests.CallerFrom(r.Context()))
	if err != nil {
		return 0, nil, err
	}
	// A fold worktree that cannot move again now (not checked out, its
	// build waiting on the automations gate) refuses the rerun only when no
	// automation was asked again: that build starts once the gate passes.
	if err := h.c.Rerun(r.Context(), v.ID); errors.Is(err, checkout.ErrNotRerunnable) && again == 0 {
		return 0, nil, &requests.Problem{Status: http.StatusConflict, Message: "The build of " + v.QualifiedID + " cannot run again now: " + err.Error() + "."}
	} else if err != nil && !errors.Is(err, checkout.ErrNotRerunnable) {
		return 0, nil, err
	}
	v, err = h.s.Get(r.Context(), r.PathValue("repoId"), v.ID)
	return http.StatusOK, one{v}, err
}

// stepLog answers one page of a step run's log, redacted.
func (h handlers) stepLog(r *http.Request) (int, any, error) {
	v, err := h.s.Get(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"))
	if err != nil {
		return 0, nil, err
	}
	id, err := strconv.ParseInt(r.PathValue("stepRunId"), 10, 64)
	if err != nil {
		return 0, nil, requests.Missing(requests.NoSuchStepRun, "No step run %s in %s.", r.PathValue("stepRunId"), v.QualifiedID)
	}
	// after is the next of the page before, as that page answered it: a
	// byte offset for a command's log, an RFC 3339 instant for a lease's
	// own (qits-3990).
	after := r.URL.Query().Get("after")
	if after != "" && !logCursor(after) {
		return 0, nil, &requests.Problem{Status: http.StatusBadRequest, Message: badCursor}
	}
	wait, ok := logWait(r.URL.Query().Get("wait"))
	if !ok {
		return 0, nil, &requests.Problem{Status: http.StatusBadRequest, Message: badWait}
	}
	// With wait, an empty page of a live step is held until it writes
	// lines, its container goes or the wait ends (qits-4008): a reader
	// follows the log by asking again with each next.
	until := time.Now().Add(wait)
	p, err := h.c.StepLog(r.Context(), v.ID, id, after)
	for emptyLive(p, err) && time.Now().Before(until) {
		select {
		case <-r.Context().Done():
			return 0, nil, r.Context().Err()
		case <-time.After(min(logWaitPoll, time.Until(until))):
		}
		p, err = h.c.StepLog(r.Context(), v.ID, id, after)
	}
	switch {
	case errors.Is(err, checkout.ErrBadCursor):
		return 0, nil, &requests.Problem{Status: http.StatusBadRequest, Message: badCursor}
	case errors.Is(err, checkout.ErrNoStep):
		return 0, nil, requests.Missing(requests.NoSuchStepRun, "No step run %s in %s.", r.PathValue("stepRunId"), v.QualifiedID)
	case errors.Is(err, checkout.ErrNoLogYet):
		// Waiting for its lease or its container: an empty page, no error.
		return http.StatusOK, checkout.LogPage{StepRunID: id, Next: after, Source: "LEASE"}, nil
	case errors.Is(err, checkout.ErrLogWithheld):
		return 0, nil, &requests.Problem{Status: http.StatusServiceUnavailable, Code: "LOG_UNAVAILABLE", Message: logWithheld}
	case errors.Is(err, checkout.ErrLogLost):
		return 0, nil, &requests.Problem{Status: http.StatusGone, Code: "LOG_GONE", Message: logLost}
	case err != nil:
		h.log.Warn("a step's log could not be read", "step", id, "error", err)
		return 0, nil, &requests.Problem{Status: http.StatusServiceUnavailable, Code: "LOG_UNAVAILABLE", Message: "The step's log cannot be read from qits-system now; ask again shortly."}
	}
	return http.StatusOK, p, nil
}

// badCursor refuses an after that is no cursor of the step's log.
const badCursor = "after is the next of the page before, as it answered it: a byte offset for a command's log, an RFC 3339 instant for a lease's own, stored:<offset> for the log kept when it ended."

// logWithheld answers a log withheld from a step that has not ended
// (qits-4763). It promises no log for later: the read at the step's end asks
// the same runner.
const logWithheld = "The step's log is withheld: the step was started with a secret and the runner of its node restarted since, so the log can no longer be masked. " +
	"Asking again while the step runs does not help. Once the step has ended, this read answers what was kept of its log, or says that none could be."

// logLost answers a log withheld from a step that ended with none kept.
const logLost = "The step's log cannot be read any more: the step was started with a secret and the runner of its node restarted since, so the log can no longer be masked and is withheld, " +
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
	return err == nil && p.Source == "LEASE" && p.Text == "" && !p.Truncated
}

// logCursor says whether after has the form of a step log's cursor: a
// non-negative byte offset, an RFC 3339 instant or a stored log's.
func logCursor(after string) bool {
	if _, ok := checkout.StoredCursor(after); ok {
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

type pipelinesBody struct {
	Pipelines []checkout.PipelineView `json:"pipelines"`
}

type stepsBody struct {
	Steps []checkout.StepView `json:"steps"`
}

func (h handlers) projectList(r *http.Request) (int, any, error) {
	q := r.URL.Query()
	l := requests.ProjectList{State: q.Get("state")}
	var err error
	if l.Last, err = flag(r, "last"); err != nil {
		return 0, nil, err
	}
	if raw := q.Get("limit"); raw != "" {
		if l.Limit, err = strconv.Atoi(raw); err != nil || l.Limit < 1 {
			return 0, nil, &requests.Problem{Status: http.StatusBadRequest, Message: fmt.Sprintf("limit is a number from 1, not %q.", raw)}
		}
	}
	if name := q.Get("repository"); name != "" {
		if l.Repository, err = h.s.ResolveRepository(r.Context(), r.PathValue("projectId"), name); err != nil {
			return 0, nil, err
		}
	}
	v, err := h.s.ListProject(r.Context(), r.PathValue("projectId"), l)
	return http.StatusOK, many{v}, err
}

func (h handlers) projectLastReleases(r *http.Request) (int, any, error) {
	v, err := h.s.LastReleases(r.Context(), r.PathValue("projectId"))
	return http.StatusOK, many{v}, err
}

func (h handlers) projectGet(r *http.Request) (int, any, error) {
	v, err := h.s.GetInProject(r.Context(), r.PathValue("projectId"), r.PathValue("ref"))
	return h.watched(r, v, err)
}

// flag reads a query parameter that is true or false; left out it is false.
func flag(r *http.Request, name string) (bool, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return false, nil
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		return false, &requests.Problem{Status: http.StatusBadRequest, Message: fmt.Sprintf("%s is true or false, not %q.", name, raw)}
	}
	return b, nil
}

// named puts the ids in the place of the names in the path, so that every
// handler, and every check of who may do what, reads ids only.
func (h handlers) named(r *http.Request) error {
	ctx := r.Context()
	if project := r.PathValue("projectId"); project == requests.AnyProject && r.PathValue("stepRunId") != "" {
		// A step run's id is unique on the platform (qits-5074).
		r.SetPathValue("projectId", "")
	} else if project != "" {
		id, err := h.s.ResolveProject(ctx, project)
		if err != nil {
			return err
		}
		r.SetPathValue("projectId", id)
	}
	if repository := r.PathValue("repoId"); repository != "" {
		repoID, requestID, err := h.s.Resolve(ctx, requests.Named{Project: r.URL.Query().Get("project"), Repository: repository,
			Request: r.PathValue("requestId"), Step: r.PathValue("stepRunId")})
		if err != nil {
			return err
		}
		r.SetPathValue("repoId", repoID)
		r.SetPathValue("requestId", requestID)
	}
	return nil
}

// serve writes what fn answers: its body, or its refusal as a Problem.
func (h handlers) serve(fn func(*http.Request) (int, any, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var status int
		var body any
		err := h.named(r)
		if err == nil {
			status, body, err = fn(r)
		}
		if err == nil {
			app.JSON(w, status, body)
			return
		}
		var p *requests.Problem
		switch {
		case errors.As(err, &p):
			app.JSON(w, p.Status, app.Problem{Message: p.Message, Code: p.Code, Error: p.ErrorCode})
		case errors.Is(err, requests.ErrGithost):
			h.log.Warn("the githost could not be read", "path", r.URL.Path, "error", err)
			app.JSON(w, http.StatusServiceUnavailable, app.Problem{Message: "The githost could not be read; ask again shortly.", Code: "GITHOST_UNAVAILABLE"})
		default:
			level := slog.LevelError
			if httpx.CallerGone(r, err) {
				level = slog.LevelDebug // the caller left; nothing is wrong here (qits-4800)
			}
			h.log.Log(r.Context(), level, "a release request API failed", "path", r.URL.Path, "error", err)
			app.JSON(w, http.StatusInternalServerError, app.Problem{Message: "The request failed; see the service's log."})
		}
	})
}

// decode reads a JSON body into v. A required body may not be empty.
func decode(r *http.Request, v any, required bool) error {
	err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v)
	if errors.Is(err, io.EOF) && !required {
		return nil
	}
	if err != nil {
		return &requests.Problem{Status: http.StatusBadRequest, Message: "The body is not the JSON this API reads: " + err.Error()}
	}
	return nil
}

// holdBody is Java's DeployHoldRequest.
type holdBody struct {
	Hold   *bool  `json:"hold"`
	Reason string `json:"reason"`
}

// deployHold sets or lifts the request's deploy hold (Java
// ReleaseRequests.setDeployHold).
func (h handlers) deployHold(r *http.Request) (int, any, error) {
	var b holdBody
	if err := decode(r, &b, true); err != nil {
		return 0, nil, err
	}
	v, err := h.s.SetDeployHold(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"), b.Hold, b.Reason, requests.CallerFrom(r.Context()))
	return http.StatusOK, one{v}, err
}

// artifacts answers what the request's release declares (Java
// ReleaseArtifactsDto).
func (h handlers) artifacts(r *http.Request) (int, any, error) {
	v, err := h.s.Artifacts(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"))
	return http.StatusOK, v, err
}

// reports answers the reports of the request's current fold (qits-3721).
func (h handlers) reports(r *http.Request) (int, any, error) {
	v, err := h.s.Reports(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"))
	return http.StatusOK, v, err
}

// projectFlakyTests answers the project's flaky tests, the newest failure
// first (qits-4741).
func (h handlers) projectFlakyTests(r *http.Request) (int, any, error) {
	v, err := h.s.ProjectFlakyTests(r.Context(), r.PathValue("projectId"))
	return http.StatusOK, v, err
}

// projectParity answers each repository's pact parity at its newest
// release (qits-3721).
func (h handlers) projectParity(r *http.Request) (int, any, error) {
	unmatched, err := flag(r, "unmatched")
	if err != nil {
		return 0, nil, err
	}
	v, err := h.s.ProjectParity(r.Context(), r.PathValue("projectId"), r.URL.Query().Get("repository"), unmatched)
	return http.StatusOK, v, err
}

// The parity view's actions (qits-3721).
type (
	parityTicketBody struct {
		requests.ParityEntryRef
		Kind string `json:"kind"`
	}
	parityIgnoreBody struct {
		requests.ParityEntryRef
		Reason string `json:"reason"`
	}
)

// actionAnswer is 201 for an action this call did, 200 for one done before.
func actionAnswer(a requests.ParityAction, err error) (int, any, error) {
	if a.Created {
		return http.StatusCreated, a, err
	}
	return http.StatusOK, a, err
}

// parityTicket files an add or remove ticket for an entry of the project's
// parity.
func (h handlers) parityTicket(r *http.Request) (int, any, error) {
	if err := h.s.AdmitParity(r.Context(), r.PathValue("projectId"), requests.CallerFrom(r.Context())); err != nil {
		return 0, nil, err
	}
	var b parityTicketBody
	if err := decode(r, &b, true); err != nil {
		return 0, nil, err
	}
	return actionAnswer(h.s.FileParityTicket(r.Context(), r.PathValue("projectId"), b.ParityEntryRef, b.Kind, requests.CallerFrom(r.Context())))
}

// parityIgnore commits an entry's exclusion and puts it on a request.
func (h handlers) parityIgnore(r *http.Request) (int, any, error) {
	if err := h.s.AdmitParity(r.Context(), r.PathValue("projectId"), requests.CallerFrom(r.Context())); err != nil {
		return 0, nil, err
	}
	var b parityIgnoreBody
	if err := decode(r, &b, true); err != nil {
		return 0, nil, err
	}
	return actionAnswer(h.s.IgnoreParityEntry(r.Context(), r.PathValue("projectId"), b.ParityEntryRef, b.Reason, requests.CallerFrom(r.Context())))
}

// The review threads (qits-3639): new, no Java controller serves them.
type (
	threadBody struct {
		Body   string                `json:"body"`
		Anchor *requests.AnchorAsked `json:"anchor"`
	}
	commentBody struct {
		Body string `json:"body"`
	}
	resolvedBody struct {
		Resolved *bool `json:"resolved"`
	}
	threadsAnswer struct {
		Threads []requests.ThreadView `json:"threads"`
	}
)

// threads lists the threads, unread comments only unless includeRead=true,
// and marks what it lists read for the caller.
func (h handlers) threads(r *http.Request) (int, any, error) {
	include, err := flag(r, "includeRead")
	if err != nil {
		return 0, nil, err
	}
	t, err := h.s.Threads(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"), include, requests.CallerFrom(r.Context()))
	return http.StatusOK, threadsAnswer{t}, err
}

func (h handlers) startThread(r *http.Request) (int, any, error) {
	var b threadBody
	if err := decode(r, &b, true); err != nil {
		return 0, nil, err
	}
	t, err := h.s.StartThread(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"), b.Body, b.Anchor, requests.CallerFrom(r.Context()))
	return http.StatusCreated, t, err
}

func (h handlers) reply(r *http.Request) (int, any, error) {
	var b commentBody
	if err := decode(r, &b, true); err != nil {
		return 0, nil, err
	}
	c, err := h.s.Reply(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"), r.PathValue("threadId"), b.Body, requests.CallerFrom(r.Context()))
	return http.StatusCreated, c, err
}

func (h handlers) editComment(r *http.Request) (int, any, error) {
	var b commentBody
	if err := decode(r, &b, true); err != nil {
		return 0, nil, err
	}
	c, err := h.s.EditComment(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"), r.PathValue("threadId"), r.PathValue("commentId"),
		b.Body, requests.CallerFrom(r.Context()))
	return http.StatusOK, c, err
}

func (h handlers) resolved(r *http.Request) (int, any, error) {
	var b resolvedBody
	if err := decode(r, &b, true); err != nil {
		return 0, nil, err
	}
	t, err := h.s.SetResolved(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"), r.PathValue("threadId"), b.Resolved,
		requests.CallerFrom(r.Context()))
	return http.StatusOK, t, err
}

func (h handlers) branchDeliveries(r *http.Request) (int, any, error) {
	q := r.URL.Query()
	project := q.Get("project")
	if project != "" {
		var err error
		if project, err = h.s.ResolveProject(r.Context(), project); err != nil {
			return 0, nil, err
		}
	}
	v, err := h.s.BranchDeliveries(r.Context(), q.Get("branch"), q.Get("repository"), project)
	return http.StatusOK, v, err
}

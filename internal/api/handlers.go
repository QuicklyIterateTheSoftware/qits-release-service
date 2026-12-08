package api

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"qits.wohlben.eu/qits-release-service/internal/app"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// Handlers are the implemented routes, by pattern: those of qits-3375,
// whose bodies and answers are the Java API's, and the standing checkout's
// reads of qits-3376, which are new.
func Handlers(s *requests.Service, c *checkout.Service, log *slog.Logger) map[string]http.Handler {
	h := handlers{s, c, log}
	return map[string]http.Handler{
		"POST " + request:                                                h.serve(h.open),
		"GET " + request:                                                 h.serve(h.list),
		"GET " + request + "/{requestId}":                                h.serve(h.get),
		"POST " + request + "/{requestId}/sources":                       h.serve(h.join),
		"POST " + request + "/{requestId}/sources/priority":              h.serve(h.priority),
		"POST " + request + "/{requestId}/sources/move":                  h.serve(h.move),
		"POST " + request + "/{requestId}/withdraw":                      h.serve(h.withdraw),
		"GET " + request + "/{requestId}/commits":                        h.serve(h.commits),
		"GET " + request + "/{requestId}/changes":                        h.serve(h.changes),
		"GET " + request + "/{requestId}/changes/diff":                   h.serve(h.diff),
		"GET " + request + "/{requestId}/changes/submodule":              h.serve(h.submodule),
		"GET " + request + "/{requestId}/changes/submodule/diff":         h.serve(h.submoduleDiff),
		"GET " + request + "/{requestId}/checkout":                       h.serve(h.checkout),
		"GET " + request + "/{requestId}/steps":                          h.serve(h.steps),
		"GET " + Prefix + "/projects/{projectId}/release-requests":       h.serve(h.projectList),
		"GET " + Prefix + "/projects/{projectId}/release-requests/{ref}": h.serve(h.projectGet),
	}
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
	return http.StatusOK, one{v}, err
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

type stepsBody struct {
	Steps []checkout.StepView `json:"steps"`
}

func (h handlers) projectList(r *http.Request) (int, any, error) {
	v, err := h.s.ListProject(r.Context(), r.PathValue("projectId"), r.URL.Query().Get("state"))
	return http.StatusOK, many{v}, err
}

func (h handlers) projectGet(r *http.Request) (int, any, error) {
	v, err := h.s.GetInProject(r.Context(), r.PathValue("projectId"), r.PathValue("ref"))
	return http.StatusOK, one{v}, err
}

// serve writes what fn answers: its body, or its refusal as a Problem.
func (h handlers) serve(fn func(*http.Request) (int, any, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, body, err := fn(r)
		if err == nil {
			app.JSON(w, status, body)
			return
		}
		var p *requests.Problem
		switch {
		case errors.As(err, &p):
			app.JSON(w, p.Status, app.Problem{Message: p.Message, Code: p.Code})
		case errors.Is(err, requests.ErrGithost):
			h.log.Warn("the githost could not be read", "path", r.URL.Path, "error", err)
			app.JSON(w, http.StatusServiceUnavailable, app.Problem{Message: "The githost could not be read; ask again shortly.", Code: "GITHOST_UNAVAILABLE"})
		default:
			h.log.Error("a release request API failed", "path", r.URL.Path, "error", err)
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

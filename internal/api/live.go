package api

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/live"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/app"
	"qits.wohlben.eu/qits-release-service/internal/calls"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// StreamReleaseRequests answers GET /release/api/live: every change of one
// release request, or which ones of some projects or all of them changed
// (qits-5566, qits-5892). They are found as getReleaseRequest and
// listReleaseRequests find them.
func (a API) StreamReleaseRequests(w http.ResponseWriter, r *http.Request) {
	err := a.stream(w, r)
	switch {
	case err == nil:
	case errors.Is(err, live.ErrTooMany), errors.Is(err, live.ErrClosed):
		app.JSON(w, http.StatusServiceUnavailable, apigen.APIError{Message: "No live stream now: " + strings.TrimPrefix(err.Error(), "live: ") + ". Dial again."})
	default:
		calls.Fail(w, r, a.Log, err)
	}
}

func (a API) stream(w http.ResponseWriter, r *http.Request) error {
	query := r.URL.Query()
	request, projects := strings.TrimSpace(query.Get("request")), query["project"]
	named := slices.ContainsFunc(projects, func(p string) bool { return strings.TrimSpace(p) != "" })
	// A request that is given but blank is a caller's mistake, not every project.
	if request != "" && named || request == "" && query.Has("request") && !named {
		return &requests.Problem{Status: http.StatusBadRequest, Message: "Name one release request (request=<its qualified id>), or projects (project=<its slug>, repeatable), or neither for every project."}
	}
	if a.Live == nil {
		return &requests.Problem{Status: http.StatusServiceUnavailable, Message: "The live streams are not served here."}
	}
	var until time.Time
	if c := auth.ClaimsFrom(r.Context()); c != nil && c.ExpiresAt != nil {
		until = c.ExpiresAt.Time
	}
	if request == "" {
		ids, err := a.Requests.ResolveProjects(r.Context(), projects)
		if err != nil {
			return err
		}
		return a.Live.ServeProjects(w, r, ids, until)
	}
	repoID, id, err := a.Requests.Resolve(r.Context(), requests.Named{Repository: requests.AnyRepository, Request: request})
	if err != nil {
		return err
	}
	return a.Live.ServeRequest(w, r, repoID, id, until)
}

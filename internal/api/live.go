package api

import (
	"errors"
	"net/http"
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
// release request, or which ones of a project changed (qits-5566). Both are
// found as getReleaseRequest and listProjectReleaseRequests find them.
func (a API) StreamReleaseRequests(w http.ResponseWriter, r *http.Request) {
	request, project := strings.TrimSpace(r.URL.Query().Get("request")), strings.TrimSpace(r.URL.Query().Get("project"))
	err := a.stream(w, r, request, project)
	switch {
	case err == nil:
	case errors.Is(err, live.ErrTooMany), errors.Is(err, live.ErrClosed):
		app.JSON(w, http.StatusServiceUnavailable, apigen.APIError{Message: "No live stream now: " + strings.TrimPrefix(err.Error(), "live: ") + ". Dial again."})
	default:
		calls.Fail(w, r, a.Log, err)
	}
}

func (a API) stream(w http.ResponseWriter, r *http.Request, request, project string) error {
	if (request == "") == (project == "") {
		return &requests.Problem{Status: http.StatusBadRequest, Message: "Name one release request (request=<its qualified id>) or one project (project=<its slug>)."}
	}
	if a.Live == nil {
		return &requests.Problem{Status: http.StatusServiceUnavailable, Message: "The live streams are not served here."}
	}
	var until time.Time
	if c := auth.ClaimsFrom(r.Context()); c != nil && c.ExpiresAt != nil {
		until = c.ExpiresAt.Time
	}
	if project != "" {
		id, err := a.Requests.ResolveProject(r.Context(), project)
		if err != nil {
			return err
		}
		return a.Live.ServeProject(w, r, id, until)
	}
	repoID, id, err := a.Requests.Resolve(r.Context(), requests.Named{Repository: requests.AnyRepository, Request: request})
	if err != nil {
		return err
	}
	return a.Live.ServeRequest(w, r, repoID, id, until)
}

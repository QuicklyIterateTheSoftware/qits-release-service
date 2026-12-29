package requests

import (
	"context"
	"net/http"
	"slices"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// PlacesLimit is how many requests one read of places takes.
const PlacesLimit = 200

// Places are the queue and the placement of the project's requests (its id or
// slug) with these qualified ids, in their order, as ListProject answers them
// (qits-5566). One that is not a request of the project is left out. It reads
// what a place is made of and no more: for each request that waits for a gate,
// a push or its release, that alone.
func (s *Service) Places(ctx context.Context, project string, qualifiedIDs []string) ([]apigen.ReleaseRequestPlaceDto, error) {
	if len(qualifiedIDs) == 0 || len(qualifiedIDs) > PlacesLimit {
		return nil, refuse(http.StatusBadRequest, "requests names 1 to %d release requests by their qualified ids, separated by commas.", PlacesLimit)
	}
	q := s.queries()
	rows, err := q.ListProjectRequestsNamed(ctx, store.ListProjectRequestsNamedParams{Project: project, QualifiedIds: qualifiedIDs})
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(rows, func(a, b store.ReleaseRequest) int {
		return slices.Index(qualifiedIDs, a.QualifiedID) - slices.Index(qualifiedIDs, b.QualifiedID)
	})
	places := map[string]queue.Summary{}
	if i := slices.IndexFunc(rows, func(r store.ReleaseRequest) bool { return slices.Contains(ListedOpenStates, r.State) }); i >= 0 {
		plan, err := s.queueOf().Plan(ctx, q, rows[i].ProjectID)
		if err != nil {
			return nil, err
		}
		places = plan.Requests()
	}
	facts, err := s.facts(ctx, q, rows)
	if err != nil {
		return nil, err
	}
	behind := map[string]string{}
	var ids []string
	for _, r := range rows {
		if r.State == Queued && r.QueuedBehind != nil {
			ids = append(ids, *r.QueuedBehind)
		}
	}
	if len(ids) > 0 {
		names, err := q.QualifiedIDsOf(ctx, ids)
		if err != nil {
			return nil, err
		}
		for _, n := range names {
			behind[n.ID] = n.QualifiedID
		}
	}
	var gated, releasing []store.ReleaseRequest
	for _, r := range rows {
		_, live := places[r.ID]
		switch {
		case r.State == Failed || r.State == Released:
			releasing = append(releasing, r)
		case r.State == Rejected || r.State == Folded && !live: // a live one's steps say what it waits for
			gated = append(gated, r)
		}
	}
	releases, err := readReleases(ctx, q, releasing)
	if err != nil {
		return nil, err
	}
	gates, err := gateFactsOf(ctx, q, gated)
	if err != nil {
		return nil, err
	}
	out := make([]apigen.ReleaseRequestPlaceDto, 0, len(rows))
	for _, r := range rows {
		sum, live := places[r.ID]
		v, err := s.waiting(ctx, r, live, behind, gates, releases)
		if err != nil {
			return nil, err
		}
		out = append(out, apigen.ReleaseRequestPlaceDto{QualifiedID: r.QualifiedID,
			Queue: placeOf(v, facts[r.ID], sum, live), Placement: placementOf(v, facts[r.ID], sum, live)})
	}
	return out, nil
}

// waiting is the part of r's view that placeOf and placementOf read.
func (s *Service) waiting(ctx context.Context, r store.ReleaseRequest, live bool, behind map[string]string, gates gateFacts, releases map[string]*store.ReleaseRelease) (View, error) {
	v := View{State: r.State, ProjectID: r.ProjectID}
	v.Detail = r.Detail
	if r.QueuedBehind != nil {
		if name, ok := behind[*r.QueuedBehind]; ok {
			v.QueuedBehindQualifiedID = &name
		}
	}
	switch r.State {
	case Failed, Released:
		releaseView(r, releases[r.ID], &v)
	case Folded:
		if live {
			return v, nil // its steps say what it waits for
		}
		return v, s.gatesView(ctx, r, gates, &v)
	case Rejected:
		return v, s.gatesView(ctx, r, gates, &v)
	}
	return v, nil
}

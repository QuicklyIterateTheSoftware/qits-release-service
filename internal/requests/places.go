package requests

import (
	"context"
	"net/http"
	"slices"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// PlacesLimit is how many requests one read of places takes.
const PlacesLimit = 200

// Places are the queue and the placement of the projects' requests (ids or
// slugs; none is all projects) with these qualified ids, in their order, as the
// list of the same projects answers them (qits-5566): all in one queue. One that
// is not a request of the projects is left out. It reads
// what a place is made of and no more: for each request that waits for a gate,
// a push or its release, that alone.
func (s *Service) Places(ctx context.Context, projects []string, qualifiedIDs []string) ([]apigen.ReleaseRequestPlaceDto, error) {
	if len(qualifiedIDs) == 0 || len(qualifiedIDs) > PlacesLimit {
		return nil, refuse(http.StatusBadRequest, "requests names 1 to %d release requests by their qualified ids, separated by commas.", PlacesLimit)
	}
	q := s.queries()
	rows, err := q.ListProjectRequestsNamed(ctx, store.ListProjectRequestsNamedParams{Projects: append([]string{}, projects...), EveryProject: len(projects) == 0, QualifiedIds: qualifiedIDs})
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(rows, func(a, b store.ReleaseRequest) int {
		return slices.Index(qualifiedIDs, a.QualifiedID) - slices.Index(qualifiedIDs, b.QualifiedID)
	})
	places, err := s.summaries(ctx, q, rows, &oneQueue{projects})
	if err != nil {
		return nil, err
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
	// An unresolved review thread makes a request wait for its approval.
	var threads threadFacts
	if len(gated) > 0 {
		ids := make([]string, 0, len(gated))
		for _, r := range gated {
			ids = append(ids, r.ID)
		}
		if threads, err = readThreadFacts(ctx, q, ids); err != nil {
			return nil, err
		}
	}
	out := make([]apigen.ReleaseRequestPlaceDto, 0, len(rows))
	for _, r := range rows {
		sum, live := places[r.ID]
		v, err := s.waiting(ctx, r, live, behind, gates, threads, releases)
		if err != nil {
			return nil, err
		}
		out = append(out, apigen.ReleaseRequestPlaceDto{QualifiedID: r.QualifiedID,
			Queue: placeOf(v, facts[r.ID], sum, live), Placement: placementOf(v, facts[r.ID], sum, live)})
	}
	return out, nil
}

// waiting is the part of r's view that placeOf and placementOf read.
func (s *Service) waiting(ctx context.Context, r store.ReleaseRequest, live bool, behind map[string]string, gates gateFacts, threads threadFacts, releases map[string]*store.ReleaseRelease) (View, error) {
	v := View{State: r.State, ProjectID: r.ProjectID}
	v.Detail = r.Detail
	if r.QueuedBehind != nil {
		if name, ok := behind[*r.QueuedBehind]; ok {
			v.QueuedBehindQualifiedID = &name
		}
	}
	switch {
	case r.State == Failed || r.State == Released:
		releaseView(r, releases[r.ID], &v)
	case r.State == Rejected || r.State == Folded && !live: // a live one's steps say what it waits for
		if err := s.gatesView(ctx, r, gates, &v); err != nil {
			return v, err
		}
		threadsView(r, threads, &v)
	}
	return v, nil
}

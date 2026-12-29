package api

import (
	"context"
	"errors"
	"net/http"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/calls"
	"qits.wohlben.eu/qits-release-service/internal/nodehome"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The doors of the list of nodes whose new release requests get their containers from
// nodes-control (qits-5342).

func (a API) listPlacementNodes(ctx context.Context, _ apigen.ListPlacementNodesCall) (none apigen.ListPlacementNodesAnswer, _ error) {
	rows, err := a.Nodes.List(ctx)
	if err != nil {
		return none, err
	}
	return apigen.ListPlacementNodes200(placementNodes(rows)), nil
}

func (a API) putPlacementNodes(ctx context.Context, call apigen.PutPlacementNodesCall) (none apigen.PutPlacementNodesAnswer, _ error) {
	if err := requests.NodesAllowed(ctx); err != nil {
		return none, err
	}
	b, err := calls.Body(call.Body)
	if err != nil {
		return none, err
	}
	rows, err := a.Nodes.SetList(ctx, b.Nodes, requests.CallerFrom(ctx).AdminName())
	var bad *nodehome.BadListError
	switch {
	case errors.As(err, &bad):
		return none, &requests.Problem{Status: http.StatusBadRequest, Code: "INVALID_PLACEMENT_NODES", Message: bad.Why}
	case errors.Is(err, nodehome.ErrNoNodes):
		return none, &requests.Problem{Status: http.StatusServiceUnavailable, Code: "NODES_UNAVAILABLE", Message: "The nodes could not be read from nodes-control; ask again shortly."}
	case err != nil:
		return none, err
	}
	return apigen.PutPlacementNodes200(placementNodes(rows)), nil
}

func placementNodes(rows []store.ReleaseNode) apigen.PlacementNodesDto {
	out := apigen.PlacementNodesDto{Nodes: make([]apigen.PlacementNodeDto, 0, len(rows))}
	for _, r := range rows {
		out.Nodes = append(out.Nodes, apigen.PlacementNodeDto{Position: r.Position + 1, Name: r.NodeName, AddedAt: r.AddedAt, AddedBy: r.AddedBy})
	}
	return out
}

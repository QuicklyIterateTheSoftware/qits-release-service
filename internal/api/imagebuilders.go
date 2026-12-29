package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/calls"
	"qits.wohlben.eu/qits-release-service/internal/imagebuilder"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// The doors of the nodes' shared image builders (qits-5760).

func (a API) listImageBuilders(ctx context.Context, _ apigen.ListImageBuildersCall) (none apigen.ListImageBuildersAnswer, _ error) {
	v, err := a.imageBuilders(ctx)
	if err != nil {
		return none, err
	}
	return apigen.ListImageBuilders200(v), nil
}

func (a API) putImageBuilder(ctx context.Context, call apigen.PutImageBuilderCall) (none apigen.PutImageBuilderAnswer, _ error) {
	if err := requests.NodesAllowed(ctx); err != nil {
		return none, err
	}
	b, err := calls.Body(call.Body)
	if err != nil {
		return none, err
	}
	if m := b.MemoryMb; m != nil && (*m < imagebuilder.MinMemoryMB || *m > imagebuilder.MaxMemoryMB) {
		return none, &requests.Problem{Status: http.StatusBadRequest, Code: "INVALID_MEMORY",
			Message: fmt.Sprintf("memoryMb is %d; it has to be between %d and %d.", *m, imagebuilder.MinMemoryMB, imagebuilder.MaxMemoryMB)}
	}
	switch err := a.Builders.Enable(ctx, call.Node(), b.MemoryMb, requests.CallerFrom(ctx).AdminName()); {
	case errors.Is(err, imagebuilder.ErrUnknownNode):
		return none, &requests.Problem{Status: http.StatusNotFound, Code: "UNKNOWN_NODE", Message: "There is no node " + call.Node() + "."}
	case errors.Is(err, imagebuilder.ErrNoNodes):
		return none, &requests.Problem{Status: http.StatusServiceUnavailable, Code: "NODES_UNAVAILABLE", Message: "The nodes could not be read from qits-system; ask again shortly."}
	case err != nil:
		return none, err
	}
	v, err := a.imageBuilders(ctx)
	if err != nil {
		return none, err
	}
	return apigen.PutImageBuilder200(v), nil
}

func (a API) deleteImageBuilder(ctx context.Context, call apigen.DeleteImageBuilderCall) (none apigen.DeleteImageBuilderAnswer, _ error) {
	if err := requests.NodesAllowed(ctx); err != nil {
		return none, err
	}
	if err := a.Builders.Disable(ctx, call.Node(), requests.CallerFrom(ctx).AdminName()); err != nil {
		return none, err
	}
	v, err := a.imageBuilders(ctx)
	if err != nil {
		return none, err
	}
	return apigen.DeleteImageBuilder200(v), nil
}

func (a API) imageBuilders(ctx context.Context) (apigen.ImageBuildersDto, error) {
	rows, err := a.Builders.List(ctx)
	if err != nil {
		return apigen.ImageBuildersDto{}, err
	}
	out := apigen.ImageBuildersDto{Builders: make([]apigen.ImageBuilderDto, 0, len(rows))}
	for _, r := range rows {
		out.Builders = append(out.Builders, apigen.ImageBuilderDto{Node: r.NodeName, On: r.Enabled, Usable: imagebuilder.Usable(r), State: r.State,
			Detail: r.Problem, MemoryMb: r.MemoryMb, Builds: r.Builds, CleanedAt: r.CleanedAt, Cleaned: r.CleanResult, ChangedAt: r.ChangedAt, ChangedBy: r.ChangedBy})
	}
	return out, nil
}

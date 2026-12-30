package api

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/calls"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/enum"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// A request's move to another node on command (qits-3964): `qits
// release-request relocate` and the request page's Move button.

// relocateReleaseRequest moves a request to another node: its volume is held anew there,
// and its steps run from the first one whose output the volume held.
func (a API) relocateReleaseRequest(ctx context.Context, call apigen.RelocateReleaseRequestCall) (none apigen.RelocateReleaseRequestAnswer, _ error) {
	b, err := calls.OptionalBody(call.Body)
	if err != nil {
		return none, err
	}
	// Force waits for a step that runs to end, instead of refusing; with a
	// target, it also moves the request there when that node holds as many
	// requests as it builds at once (qits-4022), which only a person or an admin agent may.
	force := enum.Or(b.Force)
	v, err := a.Requests.MaySteer(ctx, call.RepoID(), call.RequestID(), requests.CallerFrom(ctx))
	if err != nil {
		return none, err
	}
	refused := func(code, why string) error {
		return &requests.Problem{Status: http.StatusConflict, Code: code, Message: v.QualifiedID + " does not move: " + why + "."}
	}
	if force && b.Target != "" && !requests.CallerFrom(ctx).Admin() {
		// qits-4022, qits-5558: only a person or an admin agent moves a request past a node's bound.
		return none, &requests.Problem{Status: http.StatusForbidden, Message: v.QualifiedID +
			" does not move: force with a node named moves it past what that node builds at once, which only a person's own sign-in or an admin agent may ask; ask without force, or without a node."}
	}
	if !slices.Contains(requests.ListedOpenStates, v.State) {
		return none, refused("REQUEST_NOT_MOVABLE", "it ended ("+v.State+")")
	}
	got, err := a.Checkout.Relocate(ctx, v.ID, b.Target, force, a.Requests.QueueReader().Targets)
	switch {
	case errors.Is(err, checkout.ErrNoTarget):
		return none, &requests.Problem{Status: http.StatusBadRequest, Code: "NO_SUCH_NODE", Message: "No node " + b.Target + " at qits-system."}
	case errors.Is(err, checkout.ErrStepRuns):
		return none, refused("STEP_RUNS", why(err, checkout.ErrStepRuns)+" runs; ask with force to move it once that step ended")
	case errors.Is(err, checkout.ErrNotMovable):
		return none, refused("REQUEST_NOT_MOVABLE", why(err, checkout.ErrNotMovable))
	case errors.Is(err, checkout.ErrNoRoom):
		return none, refused("NO_ROOM", "no other node has room or a free place for it now")
	case errors.Is(err, checkout.ErrTargetFull):
		return none, refused("NO_ROOM", why(err, checkout.ErrTargetFull)+" holds as many requests as it builds at once; ask with force to move it there anyway")
	case system.NoAnswer(err):
		return none, &requests.Problem{Status: http.StatusServiceUnavailable, Code: "NODES_UNAVAILABLE", Message: "The nodes could not be read from qits-system; ask again shortly."}
	case err != nil:
		return none, err
	}
	if force && b.Target != "" && a.Log != nil {
		a.Log.Info("a request moves past what its node builds at once, if need be", "request", v.QualifiedID, "to", got.To, "by", requests.CallerFrom(ctx).AdminName())
	}
	moved := apigen.ReleaseRequestRelocationDto{QualifiedID: v.QualifiedID, From: got.From, To: got.To, WaitsForStep: got.Waits, Detail: ""}
	if got.Waits {
		moved.Detail = "It moves from " + got.From + " to " + got.To + " once the step that runs ended; no other step starts before."
	} else {
		moved.Detail = "It moves from " + got.From + " to " + got.To + " now; its steps run there from the first one whose output its volume held."
	}
	return apigen.RelocateReleaseRequest202(moved), nil
}

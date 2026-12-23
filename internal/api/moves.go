package api

import (
	"errors"
	"net/http"
	"slices"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// A request's move to another node on command (qits-3964): `qits
// release-request relocate` and the request page's Move button.

func (h handlers) moveRoutes(m map[string]http.Handler) {
	m["POST "+request+"/{requestId}/relocate"] = h.serve(h.relocate)
}

type relocateBody struct {
	// Target is the node's name or id; "" is the node with the most room.
	Target string `json:"target"`
	// Force waits for a step that runs to end, instead of refusing; with
	// Target, it also moves the request there when that node holds as many
	// requests as it builds at once (qits-4022), which only a person may.
	Force bool `json:"force"`
}

type relocateAnswer struct {
	RequestID   string `json:"requestId"`
	QualifiedID string `json:"qualifiedId"`
	// From is the node that holds the request now, To the node it moves to.
	From string `json:"from"`
	To   string `json:"to"`
	// WaitsForStep says the move is made once the step that runs ended.
	WaitsForStep bool   `json:"waitsForStep"`
	Detail       string `json:"detail"`
}

// relocate moves a request to another node: its volume is held anew there,
// and its steps run from the first one whose output the volume held.
func (h handlers) relocate(r *http.Request) (int, any, error) {
	var b relocateBody
	if err := decode(r, &b, false); err != nil {
		return 0, nil, err
	}
	v, err := h.s.MaySteer(r.Context(), r.PathValue("repoId"), r.PathValue("requestId"), requests.CallerFrom(r.Context()))
	if err != nil {
		return 0, nil, err
	}
	refused := func(code, why string) error {
		return &requests.Problem{Status: http.StatusConflict, Code: code, Message: v.QualifiedID + " does not move: " + why + "."}
	}
	if b.Force && b.Target != "" && !requests.CallerFrom(r.Context()).Person() {
		// qits-4022: only a person moves a request past a node's bound.
		return 0, nil, &requests.Problem{Status: http.StatusForbidden, Message: v.QualifiedID +
			" does not move: force with a node named moves it past what that node builds at once, which only a person's own sign-in may ask; ask without force, or without a node."}
	}
	if !slices.Contains(requests.ListedOpenStates, v.State) {
		return 0, nil, refused("REQUEST_NOT_MOVABLE", "it ended ("+v.State+")")
	}
	got, err := h.c.Relocate(r.Context(), v.ID, b.Target, b.Force, h.s.QueueReader().Targets)
	switch {
	case errors.Is(err, checkout.ErrNoTarget):
		return 0, nil, &requests.Problem{Status: http.StatusBadRequest, Code: "NO_SUCH_NODE", Message: "No node " + b.Target + " at qits-system."}
	case errors.Is(err, checkout.ErrStepRuns):
		return 0, nil, refused("STEP_RUNS", why(err, checkout.ErrStepRuns)+" runs; ask with force to move it once that step ended")
	case errors.Is(err, checkout.ErrNotMovable):
		return 0, nil, refused("REQUEST_NOT_MOVABLE", why(err, checkout.ErrNotMovable))
	case errors.Is(err, checkout.ErrNoRoom):
		return 0, nil, refused("NO_ROOM", "no other node has room or a free place for it now")
	case errors.Is(err, checkout.ErrTargetFull):
		return 0, nil, refused("NO_ROOM", why(err, checkout.ErrTargetFull)+" holds as many requests as it builds at once; ask with force to move it there anyway")
	case err != nil:
		return 0, nil, err
	}
	a := relocateAnswer{RequestID: v.ID, QualifiedID: v.QualifiedID, From: got.From, To: got.To, WaitsForStep: got.Waits}
	if got.Waits {
		a.Detail = "It moves from " + got.From + " to " + got.To + " once the step that runs ended; no other step starts before."
	} else {
		a.Detail = "It moves from " + got.From + " to " + got.To + " now; its steps run there from the first one whose output its volume held."
	}
	return http.StatusAccepted, a, nil
}

package requests

import (
	"context"
	"errors"
	"log/slog"

	"qits.wohlben.eu/qits-release-service/internal/shutdown"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The seams the gates read through, each with the stand-in this feature
// (qits-3377) runs with until the feature that owns it plugs in.

// Gate is one gate's state on a fold: PENDING, PASSED, FAILED or UNKNOWN
// (the Java ReleaseGates states), and a sentence. Checks are the rows a
// reader acts on one by one: the upstream-in-flight gate lists the qualified
// ids of the upstream requests that hold it, or that were overridden once it
// passed, each the upstreamRequestId its override takes (qits-3942). Every
// other gate lists none.
type Gate struct {
	State  string   `json:"state"`
	Detail string   `json:"detail"`
	Checks []string `json:"checks,omitempty"`
}

// The gate states.
const (
	GatePending = "PENDING"
	GatePassed  = "PASSED"
	GateFailed  = "FAILED"
	GateUnknown = "UNKNOWN"
	// GateSkipped: only the deployment gate of a release that is not deployed
	// on purpose (PhaseSkipped).
	GateSkipped = "SKIPPED"
)

// Automations is the automations gate and the approvals automations need
// (feature qits-3378). Gate answers PENDING while an automation owed on the
// fold still runs (the build does not start), FAILED when one failed (the
// request is REJECTED), PASSED when none is owed or all are done.
// Requirements adds an automation:<kind> requirement for each kind whose
// committed paths the fold changes (Java AutomationContentSource).
type Automations interface {
	Gate(ctx context.Context, r store.ReleaseRequest, sha string) (Gate, error)
	Requirements(ctx context.Context, r store.ReleaseRequest, sha string, changed []string) ([]Requirement, error)
}

// NoAutomations is the stand-in until qits-3378: no automation is owed.
type NoAutomations struct{}

// Gate passes: no automation is owed.
func (NoAutomations) Gate(context.Context, store.ReleaseRequest, string) (Gate, error) {
	return Gate{State: GatePassed, Detail: "No automation is owed on this fold."}, nil
}

// Requirements are none.
func (NoAutomations) Requirements(context.Context, store.ReleaseRequest, string, []string) ([]Requirement, error) {
	return nil, nil
}

// Downstream answers the repository names downstream of a repository
// (Java reads qits-maintenance's
// GET /maintenance/api/repositories/{repoId}/downstream, cached 5 minutes).
// Of is the whole closure: the repositories that pin it, directly or not.
// Direct is only the repositories that pin it themselves (depth 1).
// ErrClosureUnknown says it cannot tell.
type Downstream interface {
	Of(ctx context.Context, repoID string) ([]string, error)
	Direct(ctx context.Context, repoID string) ([]string, error)
}

// PactStates is what a Downstream may answer too: whether consumer uses
// nothing of upstream, both repository names, but its pact states. Those are
// the packages named …golden-masters.
type PactStates interface {
	OnlyPactStates(ctx context.Context, consumer, upstream string) (bool, error)
}

// ErrClosureUnknown is a downstream closure that cannot be read. An active
// request whose closure is unknown makes the gate UNKNOWN, which never
// holds (Java UpstreamRequests.java:188-192).
var ErrClosureUnknown = errors.New("the downstream closure cannot be read")

// UnknownDownstream is the stand-in until this service reads the
// dependency graph: every closure is unknown, so no request holds another.
type UnknownDownstream struct{}

// Of is always ErrClosureUnknown.
func (UnknownDownstream) Of(context.Context, string) ([]string, error) { return nil, ErrClosureUnknown }

// Direct is always ErrClosureUnknown.
func (UnknownDownstream) Direct(context.Context, string) ([]string, error) {
	return nil, ErrClosureUnknown
}

// Releaser takes a request whose fold passed every gate (state READY) and
// releases it: stamp, tag, merge to main, publish, deploy (feature
// qits-3379). It runs at once, on the request's standing volume: the fold
// worktree holds the checked-out, built fold, so nothing is set up again.
// It must check the request is still READY at r.MergedSha before it acts,
// and stop before the tag while the shadow run is on (qits-3380).
type Releaser interface {
	Ready(ctx context.Context, r View)
}

// HoldAtReady is the stand-in until qits-3379: the request stays READY and
// nothing is tagged, merged, published or deployed.
type HoldAtReady struct {
	Log *slog.Logger
}

// Ready logs the hand-over.
func (h HoldAtReady) Ready(_ context.Context, r View) {
	if h.Log != nil {
		h.Log.Info("a request passed every gate; it stays READY until qits-3379 releases it", "request", r.QualifiedID, "mergedSha", r.MergedSha)
	}
}

func (s *Service) automations() Automations {
	if s.Automations != nil {
		return s.Automations
	}
	return NoAutomations{}
}

func (s *Service) downstream() Downstream {
	if s.Downstream != nil {
		return s.Downstream
	}
	return UnknownDownstream{}
}

func (s *Service) releaser() Releaser {
	if s.Releaser != nil {
		return s.Releaser
	}
	if s.Releases != nil {
		return passAtReady{s}
	}
	return HoldAtReady{Log: s.log()}
}

// passAtReady releases at once: a request that went READY is planned and,
// outside the shadow run, released in the same pass.
type passAtReady struct{ s *Service }

// Ready runs a release pass.
func (p passAtReady) Ready(ctx context.Context, r View) {
	if err := p.s.ReleasePass(ctx); err != nil {
		shutdown.Log(p.s.log(), p.s.Lifetime, ctx, err, "a release pass failed; the next one tries again", "request", r.QualifiedID, "error", err)
	}
}

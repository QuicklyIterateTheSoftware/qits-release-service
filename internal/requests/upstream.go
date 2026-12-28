package requests

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The upstream-in-flight gate (Java epic qits-897: UpstreamRequests.java,
// gate/UpstreamInFlightGate.java), ported against this service's own
// request rows. A request's build waits while a request of an upstream
// repository is in flight, so it does not build against what that one is
// about to change.
//
//   - A candidate is a request of the same project, another repository, in
//     FOLDED or READY (Java PENDING, READY, RELEASED; UR:69-73, 181-183).
//   - It is in flight when it is READY, or FOLDED with its build running at
//     its fold (Java: a QA run QUEUED or RUNNING; UR:260-292). A released
//     request still publishing counts in Java too; qits-3379 brings that.
//   - It is upstream when its repository's DIRECT downstream names this
//     request's repository: this repository pins that one itself (depth 1
//     in the closure; qits-4222). Java used the whole closure (UR:186-200),
//     but an indirect downstream gains nothing by waiting: when the
//     upstream releases, the repositories in between have not, so the held
//     request builds against the same inputs anyway. The closure comes
//     through Downstream; an unknown one never holds (UNKNOWN; UR:188-192).
//     Two requests directly upstream of each other hold neither
//     (UR:197-225).
//   - This request's repository uses more of it than its pact states
//     (qits-5532). Changed pact states are an ordinary owed bump: they never
//     delay a build. When that cannot be read, the request waits.
//   - It applies only while the fold's build has not started (UG:76-90).
//   - A person, an admin agent or the delivery desk overrides it per upstream
//     request; an override never expires (C:1143-1146).

// upstreamGate reads the gate for r, whose fold's verdict is v.
func (s *Service) upstreamGate(ctx context.Context, r store.ReleaseRequest, v *store.ReleaseBuildVerdict) (Gate, error) {
	if v != nil && v.State != VerdictWaiting {
		return Gate{State: GatePassed, Detail: "The build started; upstream releases no longer hold it."}, nil
	}
	q := s.queries()
	candidates, err := q.ListProjectRequestsInStates(ctx, store.ListProjectRequestsInStatesParams{ProjectID: r.ProjectID, States: []string{Folded, Ready}})
	if err != nil {
		return Gate{}, err
	}
	overrides, err := q.ListOverrides(ctx, r.ID)
	if err != nil {
		return Gate{}, err
	}
	own := repoNames(r)
	// holding and overridden carry qualified ids, the upstreamRequestId an
	// override takes (Override resolves an id or a qualified id); the
	// detail adds who overrode. Candidates come in created_at, id order.
	var holding, unknown, overridden, overriders []string
	for _, c := range candidates {
		if c.RepoID == r.RepoID {
			continue
		}
		active, err := s.inFlight(ctx, q, c)
		if err != nil {
			return Gate{}, err
		}
		if !active {
			continue
		}
		up, known := s.upstreamOf(ctx, c, own)
		switch {
		case !known:
			unknown = append(unknown, c.QualifiedID)
			continue
		case !up:
			continue
		}
		if s.onlyPactStates(ctx, r, c) {
			continue
		}
		// A cycle holds neither side.
		if back, known := s.upstreamOf(ctx, r, repoNames(c)); known && back {
			continue
		}
		if i := slices.IndexFunc(overrides, func(o store.ReleaseUpstreamOverride) bool { return o.UpstreamRequestID == c.ID }); i >= 0 {
			overridden = append(overridden, c.QualifiedID)
			overriders = append(overriders, c.QualifiedID+" ("+overrides[i].DecidedBy+")")
			continue
		}
		holding = append(holding, c.QualifiedID)
	}
	switch {
	case len(holding) > 0:
		return Gate{State: GatePending, Detail: "Waiting for upstream releases: " + strings.Join(holding, ", ") + ".", Checks: holding}, nil
	case len(unknown) > 0:
		return Gate{State: GateUnknown, Detail: "Requests in flight whose dependencies cannot be read, so they do not hold this one: " + strings.Join(unknown, ", ") + "."}, nil
	case len(overridden) > 0:
		return Gate{State: GatePassed, Detail: "Overridden: " + strings.Join(overriders, ", ") + ".", Checks: overridden}, nil
	}
	return Gate{State: GatePassed, Detail: "No upstream release is in flight."}, nil
}

// inFlight says whether c is in flight: READY, or its build runs.
func (s *Service) inFlight(ctx context.Context, q *store.Queries, c store.ReleaseRequest) (bool, error) {
	if c.State == Ready {
		return true, nil
	}
	if c.MergedSha == nil {
		return false, nil
	}
	v, err := q.GetVerdict(ctx, store.GetVerdictParams{RequestID: c.ID, Sha: *c.MergedSha})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil && v.State == VerdictRunning, err
}

// upstreamOf says whether c's repository is directly upstream of a
// repository named any of names: one that pins c's repository itself.
// known is false when the closure cannot be read.
func (s *Service) upstreamOf(ctx context.Context, c store.ReleaseRequest, names []string) (up, known bool) {
	closure, err := s.downstream().Direct(ctx, c.RepoID)
	if err != nil {
		return false, false
	}
	return slices.ContainsFunc(closure, func(n string) bool { return slices.Contains(names, n) }), true
}

// onlyPactStates says whether r's repository uses nothing of c's but its
// pact states; false when that cannot be read.
func (s *Service) onlyPactStates(ctx context.Context, r, c store.ReleaseRequest) bool {
	p, ok := s.downstream().(PactStates)
	if !ok || repoName(r) == "" || repoName(c) == "" {
		return false
	}
	only, err := p.OnlyPactStates(ctx, repoName(r), repoName(c))
	if err != nil && ctx.Err() == nil {
		s.log().WarnContext(ctx, "what a repository uses of an upstream one cannot be read, so its request waits",
			"request", r.QualifiedID, "upstream", c.QualifiedID, "error", err)
	}
	return err == nil && only
}

func repoNames(r store.ReleaseRequest) []string {
	names := []string{r.RepoID}
	if r.RepoName != nil {
		names = append(names, *r.RepoName)
	}
	return names
}

// Override lifts the upstream-in-flight gate of request ref for one
// upstream request (POST …/upstream-overrides; Java
// ReleaseRequestController.java:1133-1215 and ReleaseRequests.java:3284-3350).
// A person or the platform's delivery desk may (Java
// PersonCheck.requireAdminOrDesk, PC:122-150), and an admin agent (qits-5558).
func (s *Service) Override(ctx context.Context, repoID, ref, upstreamRef string, note *string, c Caller) (View, error) {
	q := s.queries()
	r, err := resolve(ctx, q, repoID, ref)
	if err != nil {
		return View{}, err
	}
	if !c.Admin() && !c.approvingDesk() {
		return View{}, refuse(http.StatusForbidden, "Only a person, an admin agent or the platform's delivery desk may make this decision, verified here: "+
			"a person's own sign-in, an admin agent's token, or the delivery desk's token.")
	}
	upstreamRef = strings.TrimSpace(upstreamRef)
	if upstreamRef == "" {
		return View{}, refuse(http.StatusBadRequest, "upstreamRequestId is required: an override names the one upstream request it lifts.")
	}
	up, err := q.GetProjectRequest(ctx, store.GetProjectRequestParams{Project: r.ProjectID, Ref: upstreamRef})
	if errors.Is(err, pgx.ErrNoRows) {
		return View{}, refuse(http.StatusNotFound, "Release request not found in this request's project: %s", upstreamRef)
	}
	if err != nil {
		return View{}, err
	}
	v, err := q.GetVerdict(ctx, store.GetVerdictParams{RequestID: r.ID, Sha: text(r.MergedSha)})
	started := err == nil && v.State != VerdictWaiting
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return View{}, err
	}
	if r.State != Folded || r.MergedSha == nil || started {
		return View{}, refuse(http.StatusConflict, "Release request %s is not waiting to start its build (it must be FOLDED, with no build started on its fold), "+
			"so there is no upstream gate to override.", r.QualifiedID)
	}
	active, err := s.inFlight(ctx, q, up)
	if err != nil {
		return View{}, err
	}
	if upstream, known := s.upstreamOf(ctx, up, repoNames(r)); !active || !known || !upstream || up.RepoID == r.RepoID {
		return View{}, refuse(http.StatusConflict, "The override is moot: %s is not building", up.QualifiedID)
	}
	actor := c.Principal
	if actor == "" {
		actor = c.Subject
	}
	if err := q.UpsertOverride(ctx, store.UpsertOverrideParams{RequestID: r.ID, UpstreamRequestID: up.ID, DecidedBy: actor,
		DecidedAt: now(), Note: note, DecidedByAgentID: c.agentID()}); err != nil {
		return View{}, err
	}
	if err := s.Evaluate(ctx, r.ID); err != nil && !errors.Is(err, ErrGithost) {
		return View{}, err
	}
	return s.view(ctx, r.ID)
}

// repoName is r's repository name, "" when the request does not carry one.
func repoName(r store.ReleaseRequest) string {
	if r.RepoName != nil {
		return *r.RepoName
	}
	return ""
}

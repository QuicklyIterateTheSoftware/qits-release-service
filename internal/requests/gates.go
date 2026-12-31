package requests

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The gates of a fold, in the order Java's RR.evaluate reads them
// (ReleaseRequests.java:6706-7238): automations and upstream-in-flight
// before the build starts, then the build (Java's "ci" gate), then
// approval. Each has its own state per fold commit.
const (
	KindAutomations = "automations"
	KindUpstream    = "upstream-in-flight"
	KindBuild       = "ci"
	KindApproval    = "approval"
)

// The build verdict states (release_build_verdict), which
// internal/checkout stores per fold commit.
const (
	VerdictWaiting    = "WAITING"
	VerdictRunning    = "RUNNING"
	VerdictGreen      = "GREEN"
	VerdictRed        = "RED"
	VerdictBlocked    = "BLOCKED"
	VerdictSuperseded = "SUPERSEDED"
)

// VerdictPlan is the reason of a RED verdict whose fold has no plan: its
// release files do not compose (internal/checkout FailPlan).
const VerdictPlan = "PLAN"

// The approval states of a fold (Java ReleaseRequest.ApprovalState).
const (
	ApprovalNotRequired = "NOT_REQUIRED"
	ApprovalWaiting     = "WAITING"
	ApprovalApproved    = "APPROVED"
	ApprovalDeclined    = "DECLINED"
)

// The decisions on a fold.
const (
	DecisionApproved = "APPROVED"
	DecisionDeclined = "DECLINED"
)

// The states of an approval requirement's announcement.
const (
	noticeOpen      = "OPEN"
	noticeSatisfied = "SATISFIED"
	noticeDeclined  = "DECLINED"
	noticeVoid      = "VOID"
	// preRunDone marks the fold whose ReleaseRequestChanged (preRun DONE)
	// went out; it is no requirement.
	preRunDone = "PRE_RUN_DONE"
)

// MayBuild says whether the build of r's fold at sha may start: the gates
// before it (automations, upstream-in-flight) let it. why says what it
// waits for. The standing checkout asks before it leases a build step.
func (s *Service) MayBuild(ctx context.Context, requestID, sha string) (ok bool, why string, err error) {
	q := s.queries()
	for _, kind := range []string{KindAutomations, KindUpstream} {
		g, err := q.GetGate(ctx, store.GetGateParams{RequestID: requestID, Sha: sha, Kind: kind})
		if errors.Is(err, pgx.ErrNoRows) {
			return false, "the " + kind + " gate is not read yet", nil
		}
		if err != nil {
			return false, "", err
		}
		if g.State != GatePassed && g.State != GateUnknown {
			return false, "the " + kind + " gate: " + text(g.Detail), nil
		}
	}
	return true, "", nil
}

// AwaitsApproval says whether r's fold at sha waits for an approval not
// given yet (qits-4250): its build gate PASSED and its approval gate
// PENDING, as the last evaluation stored them. The standing checkout ends
// the request's container for it; no other gate does.
func (s *Service) AwaitsApproval(ctx context.Context, requestID, sha string) (bool, error) {
	q := s.queries()
	state := func(kind string) (string, error) {
		g, err := q.GetGate(ctx, store.GetGateParams{RequestID: requestID, Sha: sha, Kind: kind})
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return g.State, err
	}
	build, err := state(KindBuild)
	if err != nil || build != GatePassed {
		return false, err
	}
	approval, err := state(KindApproval)
	return approval == GatePending, err
}

// EvaluateAll reads the gates of every request whose fold landed, as
// Evaluate. A request whose gates cannot be read now is read on the next
// pass; only a database failure ends it.
func (s *Service) EvaluateAll(ctx context.Context) error {
	rows, err := s.queries().ListRequestsToEvaluate(ctx, GateStates)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if err := s.Evaluate(ctx, r.ID); err != nil {
			if errors.Is(err, ErrGithost) {
				continue
			}
			return err
		}
	}
	return nil
}

// facts are what a fold's gates read outside the request's lock: the
// githost, qits-3378's automations and the downstream closures.
type facts struct {
	// reqsErr says the githost could not tell what the fold needs an approval
	// for now; the requirements themselves are read under the lock.
	reqsErr    error
	automation Gate
	upstream   Gate
	verdict    *store.ReleaseBuildVerdict
	// empty: the source automations settled and the fold adds nothing to
	// main (qits-3995). Such a request is withdrawn, never built.
	empty bool
}

// Evaluate reads the gates of the request's newest fold and moves the
// request: REJECTED on a failed automation, a red build or a decline; READY
// once every gate passed, which hands it to the Releaser at once; else it
// stays FOLDED, its detail naming what it waits for. Each gate's state is
// stored per fold commit. A githost that cannot be read answers ErrGithost:
// the request waits for the next pass.
func (s *Service) Evaluate(ctx context.Context, id string) error {
	r, err := s.queries().GetRequest(ctx, id)
	if err != nil {
		return err
	}
	if !slices.Contains(GateStates, r.State) || r.MergedSha == nil {
		return nil
	}
	sha := *r.MergedSha
	f, err := s.factsOf(ctx, r, sha)
	if err != nil {
		return err
	}
	var box outbox
	var ready *View
	var activated []string
	err = s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		cur, err := q.GetRequest(ctx, id)
		if err != nil {
			return err
		}
		if !slices.Contains(GateStates, cur.State) || cur.MergedSha == nil || *cur.MergedSha != sha {
			return nil
		}
		// PUBLISH ONLY IF CHANGED (qits-3995): a fold that adds nothing to
		// main once its source automations ran has nothing to release. It is
		// withdrawn here, before any build, rather than left for a person.
		if f.empty && cur.FoldOwedAt == nil {
			activated, err = s.end(ctx, q, cur, EmptyFoldReason, &box)
			return err
		}
		// The verdict is read again under the lock: only a verdict of this
		// very fold, as it stands now, lets the request go READY.
		if f.verdict, err = verdictAt(ctx, q, id, sha); err != nil {
			return err
		}
		after, err := s.decide(ctx, q, cur, f, &box)
		if err != nil {
			return err
		}
		if err := s.saveState(ctx, q, cur, after, &box); err != nil {
			return err
		}
		if after.State == Ready && cur.State != Ready {
			if err := q.ClearRetryableReleaseDueAt(ctx, store.ClearRetryableReleaseDueAtParams{RequestID: id, FoldSha: sha}); err != nil {
				return err
			}
			ready = &View{}
		}
		return nil
	})
	if err != nil {
		return err
	}
	box.send(ctx)
	for _, a := range activated {
		s.foldUntilSettled(ctx, a)
	}
	if ready != nil {
		v, err := s.view(ctx, id)
		if err != nil {
			return err
		}
		s.releaser().Ready(ctx, v)
	}
	return f.reqsErr
}

// factsOf reads what the gates need from outside the database.
func (s *Service) factsOf(ctx context.Context, r store.ReleaseRequest, sha string) (facts, error) {
	var f facts
	f.reqsErr = s.refreshRequirements(ctx, r, sha)
	if f.reqsErr != nil && !errors.Is(f.reqsErr, ErrGithost) {
		return f, f.reqsErr
	}
	g, err := s.automations().Gate(ctx, r, sha)
	if err != nil {
		g = Gate{State: GatePending, Detail: "The automations cannot be read now: " + clip(err.Error())}
	}
	f.automation = g
	if g.State != GateFailed && r.FoldOwedAt == nil {
		if f.empty, err = s.foldAddsNothing(ctx, r, sha); err != nil {
			return f, err
		}
	}
	if f.verdict, err = verdictAt(ctx, s.queries(), r.ID, sha); err != nil {
		return f, err
	}
	f.upstream, err = s.upstreamGate(ctx, r, f.verdict)
	return f, err
}

// verdictAt is the build verdict of the request's fold at sha; nil when
// there is none yet.
func verdictAt(ctx context.Context, q *store.Queries, id, sha string) (*store.ReleaseBuildVerdict, error) {
	v, err := q.GetVerdict(ctx, store.GetVerdictParams{RequestID: id, Sha: sha})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// decide runs the gates in Java's order and answers the request as they
// leave it. It stores each gate's state and queues the announcements.
func (s *Service) decide(ctx context.Context, q *store.Queries, r store.ReleaseRequest, f facts, box *outbox) (store.ReleaseRequest, error) {
	sha := *r.MergedSha
	at := now()
	gates := map[string]Gate{
		KindAutomations: f.automation,
		KindUpstream:    f.upstream,
		KindBuild:       buildGate(f.verdict, sha),
		KindApproval:    {State: GatePending, Detail: "Waits for the gates before it."},
	}
	after := r
	wait := func(detail string) store.ReleaseRequest {
		after.State, after.Detail = Folded, ptr(detail)
		return after
	}
	if err := s.voidLeftBehind(ctx, q, r, box); err != nil {
		return r, err
	}
	switch {
	case f.automation.State == GateFailed:
		after.State, after.Detail = Rejected, ptr("An automation failed on "+short(sha)+": "+f.automation.Detail)
	case f.automation.State != GatePassed && planFailed(f.verdict):
		// A fold with no plan runs no automation either, so its automations
		// never decide: the plan's failure rejects it (qits-3994).
		after.State, after.Detail = Rejected, ptr(gates[KindBuild].Detail)
	case f.automation.State != GatePassed:
		after = wait("Waiting for the automations of " + short(sha) + ": " + f.automation.Detail)
	case f.upstream.State == GatePending:
		after = wait(f.upstream.Detail)
	default:
		if err := s.announcePreRun(ctx, q, r, at, box); err != nil {
			return r, err
		}
		var err error
		after, err = s.afterBuild(ctx, q, r, f, gates, box)
		if err != nil {
			return r, err
		}
	}
	for kind, g := range gates {
		if err := q.UpsertGate(ctx, store.UpsertGateParams{RequestID: r.ID, Sha: sha, Kind: kind, State: g.State,
			Detail: ptr(clip(g.Detail)), UpdatedAt: at, Checks: g.Checks}); err != nil {
			return r, err
		}
	}
	return after, nil
}

// afterBuild runs the build gate, the approval and the last holds.
func (s *Service) afterBuild(ctx context.Context, q *store.Queries, r store.ReleaseRequest, f facts, gates map[string]Gate, box *outbox) (store.ReleaseRequest, error) {
	sha := *r.MergedSha
	after := r
	wait := func(detail string) (store.ReleaseRequest, error) {
		after.State, after.Detail = Folded, ptr(detail)
		return after, nil
	}
	build := gates[KindBuild]
	switch {
	case build.State == GateFailed:
		after.State, after.Detail = Rejected, ptr(build.Detail)
		return after, nil
	case build.State != GatePassed:
		return wait(build.Detail)
	}
	needs, err := readingAt(ctx, q, r.ID, sha)
	if err != nil {
		return r, err
	}
	if f.reqsErr != nil || needs == nil {
		gates[KindApproval] = Gate{State: GatePending, Detail: "The approval requirements are read once the githost answers."}
		return wait("Waiting for the githost to read the approval requirements of " + short(sha) + ".")
	}
	decisions, err := s.decisionsAt(ctx, q, r, sha)
	if err != nil {
		return r, err
	}
	authors, err := authorsOf(ctx, q, r)
	if err != nil {
		return r, err
	}
	st := standingOf(*needs, decisions, authors)
	if err := s.announceRequirements(ctx, q, r, needs.reqs, st, authors, box); err != nil {
		return r, err
	}
	gates[KindApproval] = st.gate()
	if st.state == ApprovalDeclined {
		after.State, after.Detail = Rejected, ptr(st.declined)
		return after, nil
	}
	// An unresolved review thread holds the approval gate PENDING, a fold
	// that needs no approval too (qits-3639).
	threads, err := q.ListUnresolvedThreads(ctx, r.ID)
	if err != nil {
		return r, err
	}
	if len(threads) > 0 {
		why := unresolvedReason(len(threads))
		if st.state == ApprovalWaiting {
			why = st.open() + "; " + why
		}
		gates[KindApproval] = Gate{State: GatePending, Detail: "Waiting for approval: " + why + "."}
		return wait("Waiting for approval of " + short(sha) + ": " + why)
	}
	if st.state == ApprovalWaiting {
		return wait("Waiting for approval of " + short(sha) + ": " + st.open())
	}
	others, err := q.ListRequestsInStates(ctx, store.ListRequestsInStatesParams{RepoID: r.RepoID, States: []string{Ready}})
	if err != nil {
		return r, err
	}
	for _, o := range others {
		if o.ID != r.ID {
			return wait("Waiting for " + o.QualifiedID + ", an earlier release of this repository, to finish.")
		}
	}
	if r.FoldOwedAt != nil {
		return wait("Waiting for the fold to be made again: a source changed.")
	}
	// Preserve a READY request's release-hold detail written by noteHold
	// (qits-3954); noteHold clears it once the holder finishes. If the current
	// fold's release already stopped, surface why instead of clearing detail
	// (qits-5794).
	after.State = Ready
	rel, err := q.GetReleaseOfFold(ctx, store.GetReleaseOfFoldParams{RequestID: r.ID, FoldSha: sha})
	switch {
	case err == nil && isStoppedRelease(rel):
		after.Detail = ptr(stoppedReleaseDetail(rel))
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return r, err
	case r.State == Ready && strings.Contains(text(r.Detail), holdSuffix):
		after.Detail = r.Detail
	case err == nil && r.State == Ready && text(r.Detail) != "" && text(r.Detail) == text(rel.Detail):
		after.Detail = r.Detail
	default:
		after.Detail = nil
	}
	return after, nil
}

// planFailed says the fold's build failed because its plan does not
// compose.
func planFailed(v *store.ReleaseBuildVerdict) bool {
	return v != nil && v.State == VerdictRed && text(v.Reason) == VerdictPlan
}

// buildGate is the build verdict of the fold as a gate.
func buildGate(v *store.ReleaseBuildVerdict, sha string) Gate {
	if v == nil {
		return Gate{State: GatePending, Detail: "Waiting for the build of " + short(sha) + " to start."}
	}
	detail := text(v.Detail)
	switch v.State {
	case VerdictGreen:
		return Gate{State: GatePassed, Detail: "The build of " + short(sha) + " passed."}
	case VerdictRed:
		return Gate{State: GateFailed, Detail: "The build of " + short(sha) + " failed (" + text(v.Reason) + "): " + detail}
	case VerdictBlocked:
		return Gate{State: GatePending, Detail: "The build of " + short(sha) + " is blocked: " + detail}
	case VerdictRunning:
		return Gate{State: GatePending, Detail: "Building " + short(sha) + "."}
	}
	return Gate{State: GatePending, Detail: "Waiting for the build of " + short(sha) + " to start: " + detail}
}

// saveState stores the request's state and detail when they changed, and
// announces a state move.
func (s *Service) saveState(ctx context.Context, q *store.Queries, before, after store.ReleaseRequest, box *outbox) error {
	if before.State == after.State && text(before.Detail) == text(after.Detail) {
		return nil
	}
	after.UpdatedAt = now()
	applyAttemptTiming(&before, &after, after.UpdatedAt)
	if err := q.SetRequestState(ctx, store.SetRequestStateParams{
		ID: after.ID, State: after.State, Detail: after.Detail, UpdatedAt: after.UpdatedAt,
		AttemptStartedAt: after.AttemptStartedAt, AttemptFinishedAt: after.AttemptFinishedAt,
	}); err != nil {
		return err
	}
	if before.State == after.State {
		return nil
	}
	return s.announceState(ctx, q, after, before.State, box)
}

// standing is a fold's approval: each requirement satisfied, open or
// declined by the decisions of each actor (Java ApprovalStanding,
// AS:93-175).
type standing struct {
	state     string
	satisfied map[string]store.ReleaseApproval
	declinedR map[string]bool
	declined  string
	reqs      []Requirement
}

// standingOf judges the requirements of the reading now. An actor's newest
// decision counts when it is a decline; else the approvals since the actor's
// last decline count together (qits-5220).
func standingOf(now reading, decisions []decided, authors []string) standing {
	reqs := now.reqs
	st := standing{satisfied: map[string]store.ReleaseApproval{}, declinedR: map[string]bool{}, reqs: reqs}
	counting := map[string][]decided{}
	var order []string
	for _, d := range decisions {
		had, seen := counting[d.Actor]
		if !seen {
			order = append(order, d.Actor)
		}
		if d.Decision == DecisionDeclined || seen && had[len(had)-1].Decision == DecisionDeclined {
			had = nil
		}
		counting[d.Actor] = append(had, d)
	}
	for _, req := range reqs {
		for _, actor := range order {
			var may []decided
			for _, d := range counting[actor] {
				if qualifies(req, d.Roles, []string{d.Actor}, authors) {
					may = append(may, d)
				}
			}
			if len(may) == 0 {
				continue
			}
			if d := may[0]; d.Decision == DecisionDeclined {
				st.declinedR[req.ID] = true
				if st.declined == "" {
					st.declined = "Declined by " + d.Actor
					if d.Note != nil && *d.Note != "" {
						st.declined += ": " + *d.Note
					}
				}
				continue
			}
			if prev, ok := st.satisfied[req.ID]; ok {
				if prev.Kind == apigen.ApprovalKindRequest.String() {
					continue
				}
				if by, ok := satisfies(may, req, now); ok && by.Kind == apigen.ApprovalKindRequest.String() {
					st.satisfied[req.ID] = by
				}
				continue
			}
			if by, ok := satisfies(may, req, now); ok {
				st.satisfied[req.ID] = by
			}
		}
	}
	switch {
	case len(reqs) == 0:
		st.state = ApprovalNotRequired
	case len(st.declinedR) > 0:
		st.state = ApprovalDeclined
	case len(st.satisfied) == len(reqs):
		st.state = ApprovalApproved
	default:
		st.state = ApprovalWaiting
	}
	return st
}

// open names the requirements no approval satisfies yet.
func (st standing) open() string {
	var out []string
	for _, r := range st.openReqs() {
		out = append(out, r.ID+" ("+r.Reason+") admits "+strings.Join(r.Admits, ", "))
	}
	return strings.Join(out, "; ")
}

func (st standing) openReqs() []Requirement {
	var out []Requirement
	for _, r := range st.reqs {
		if _, ok := st.satisfied[r.ID]; !ok && !st.declinedR[r.ID] {
			out = append(out, r)
		}
	}
	return out
}

// gate is the approval as a gate (Java ApprovalGate.java:52-68).
func (st standing) gate() Gate {
	switch st.state {
	case ApprovalNotRequired:
		return Gate{State: GatePassed, Detail: "No approval is required."}
	case ApprovalApproved:
		var by []string
		for _, r := range st.reqs {
			if d := st.satisfied[r.ID]; !slices.Contains(by, d.Actor) {
				by = append(by, d.Actor)
			}
		}
		return Gate{State: GatePassed, Detail: "Approved by " + strings.Join(by, ", ") + "."}
	case ApprovalDeclined:
		return Gate{State: GateFailed, Detail: st.declined}
	}
	return Gate{State: GatePending, Detail: "Waiting for approval: " + st.open()}
}

// authorsOf are the request's authors: who added its branches (Java
// ApprovalNotices.java:245-255).
func authorsOf(ctx context.Context, q *store.Queries, r store.ReleaseRequest) ([]string, error) {
	sources, err := q.ListSources(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	return authorsIn(r, sources), nil
}

// authorsIn are r's authors among its sources, in the order they were added.
func authorsIn(r store.ReleaseRequest, sources []store.ReleaseRequestSource) []string {
	authors := []string{}
	for _, src := range sources {
		if src.Branch != r.MainBranch && src.AddedBy != nil && !slices.Contains(authors, *src.AddedBy) {
			authors = append(authors, *src.AddedBy)
		}
	}
	return authors
}

// announceRequirements announces each requirement's state on the fold,
// once per state: OPEN when the fold reaches the approval, SATISFIED or
// DECLINED as decisions come.
func (s *Service) announceRequirements(ctx context.Context, q *store.Queries, r store.ReleaseRequest, reqs []Requirement,
	st standing, authors []string, box *outbox) error {
	for _, req := range reqs {
		state := noticeOpen
		switch {
		case st.declinedR[req.ID]:
			state = noticeDeclined
		case st.satisfied[req.ID].Actor != "":
			state = noticeSatisfied
		}
		if err := s.announceRequirement(ctx, q, r, *r.MergedSha, req, state, authors, box); err != nil {
			return err
		}
	}
	return nil
}

// announceRequirement announces one requirement's state once.
func (s *Service) announceRequirement(ctx context.Context, q *store.Queries, r store.ReleaseRequest, sha string, req Requirement,
	state string, authors []string, box *outbox) error {
	at := now()
	fresh, err := q.InsertNotice(ctx, store.InsertNoticeParams{RequestID: r.ID, Sha: sha, RequirementID: req.ID, State: state, AnnouncedAt: at})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !fresh {
		return nil
	}
	if err != nil {
		return err
	}
	project := r.ProjectID
	if r.ProjectSlug != nil && *r.ProjectSlug != "" {
		project = *r.ProjectSlug
	}
	e := events.ApprovalRequirementChanged{
		ReleaseRequestQualifiedID: r.QualifiedID, ProjectID: project, RepoName: r.RepoName,
		MergedSha: sha, RequirementID: req.ID, Reason: req.Reason, Admits: nonNil(req.Admits), ExcludesAuthors: req.ExcludesAuthors,
		Authors: nonNil(authors), State: state, ChangedAt: events.Instant(at),
	}
	box.add(func(ctx context.Context) { _ = s.Events.Publish(ctx, events.NameApprovalRequirementChanged, at, e) })
	return nil
}

// voidLeftBehind announces VOID, once, for every requirement announced at
// an older fold of the request (Java ApprovalNotices.java:158-216).
func (s *Service) voidLeftBehind(ctx context.Context, q *store.Queries, r store.ReleaseRequest, box *outbox) error {
	left, err := q.ListNoticesLeftBehind(ctx, store.ListNoticesLeftBehindParams{RequestID: r.ID, Sha: *r.MergedSha})
	if err != nil {
		return err
	}
	for _, n := range left {
		if n.RequirementID == "" {
			continue
		}
		req := Requirement{ID: n.RequirementID, Reason: "the fold moved on", Admits: []string{}}
		if err := s.announceRequirement(ctx, q, r, n.Sha, req, noticeVoid, nil, box); err != nil {
			return err
		}
	}
	return nil
}

// announcePreRun publishes ReleaseRequestChanged with preRun DONE once per
// fold, when the gates before the build let it start (Java
// RR.evaluate:6936-6956). Under the shadow prefix no listener acts on it.
func (s *Service) announcePreRun(ctx context.Context, q *store.Queries, r store.ReleaseRequest, at time.Time, box *outbox) error {
	fresh, err := q.InsertNotice(ctx, store.InsertNoticeParams{RequestID: r.ID, Sha: *r.MergedSha, RequirementID: "", State: preRunDone, AnnouncedAt: at})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !fresh {
		return nil
	}
	if err != nil {
		return err
	}
	sources, err := q.ListSources(ctx, r.ID)
	if err != nil {
		return err
	}
	e := events.Changed{
		ProjectID: events.IDUnnamed(r.ProjectID, text(r.ProjectSlug)), ProjectSlug: text(r.ProjectSlug),
		RepoID: events.IDUnnamed(r.RepoID, text(r.RepoName)), RepoName: r.RepoName, ReleaseRequestQualifiedID: r.QualifiedID, BackingBranch: r.FoldBranch, MergedSha: *r.MergedSha,
		ChangedAt: events.Instant(at), Priority: priorityOfSources(sources), PreRun: "DONE",
	}
	box.add(func(ctx context.Context) { _ = s.Events.Publish(ctx, events.NameChanged, at, e) })
	return nil
}

func text(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// EmptyFoldReason is why a request whose fold adds nothing is withdrawn
// (qits-3995).
const EmptyFoldReason = "Withdrawn: " + automations.EmptyFoldDetail + " (publish only if changed)"

// emptyFoldGrace is how old a request is before its fold may be found
// empty. A request an ask opens carries its bump from the start (AskBump
// stores it in the transaction that creates the request); the grace stays
// as a margin for an ask that joins a request just opened.
var emptyFoldGrace = 30 * time.Second

// foldAddsNothing says whether r's fold at sha is settled and empty: every
// source automation ended fresh or not applicable, and the fold adds
// nothing to main. A githost that cannot be read is ErrGithost.
func (s *Service) foldAddsNothing(ctx context.Context, r store.ReleaseRequest, sha string) (bool, error) {
	if now().Sub(r.CreatedAt) < emptyFoldGrace {
		return false, nil
	}
	q := s.queries()
	rows, err := q.ListAutomationsAt(ctx, store.ListAutomationsAtParams{RequestID: r.ID, Sha: sha})
	if err != nil {
		return false, err
	}
	if !automations.SourcesSettled(rows) {
		return false, nil
	}
	empty, err := automations.AddsNothing(ctx, q, s.Githost, r, sha)
	if err != nil {
		if errors.Is(err, automations.ErrGithost) {
			return false, fmt.Errorf("%w: %v", ErrGithost, err)
		}
		return false, err
	}
	return empty, nil
}

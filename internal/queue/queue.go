// Package queue says where each step run and each release request stands
// in the order the platform runs them (qits-3953): what runs now, what runs
// next and in which order, what waits on something and why, and what ended.
//
// The order is the scheduler's. A worktree runs one step at a time, in its
// plan's order, and asks for the next step's lease as soon as the one
// before it ends. internal/nodehome grants release leases by the request's
// priority, then by when the request's run started (qits-3950), then
// oldest ask first, and a lease that does not fit does not hold back the
// ones behind it. So the steps that wait for a lease are in that order
// (Priority, RunStart, TurnAt), and a step that waits for an earlier step
// of its own pipeline is behind that step.
//
// The predicted times come from the median run time of the last five good
// runs of the same step of the same repository; nothing is predicted
// without one.
package queue

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// Group is where a step or a request stands in the order the platform runs work.
type Group = apigen.ReleaseQueueDtoGroup

// The groups, in the order the lists answer them.
var (
	Running = apigen.ReleaseQueueDtoGroupRunning
	Next    = apigen.ReleaseQueueDtoGroupNext
	Waiting = apigen.ReleaseQueueDtoGroupWaiting
	// Stopped is a step that has not started and does not move by itself:
	// its request is in a StoppedRequestStates state, and no step before it
	// in its pipeline runs or asks for its lease (qits-3973). A push folds
	// the request again and makes new steps; a QA rerun or an approval
	// moves the request on, and its steps with it.
	Stopped  = apigen.ReleaseQueueDtoGroupStopped
	Finished = apigen.ReleaseQueueDtoGroupFinished
)

// Groups are the groups in answer order.
var Groups = []Group{Running, Next, Waiting, Stopped, Finished}

// StoppedRequestStates are the request states a request does not leave by
// itself (internal/requests): REJECTED, CONFLICTED and SOURCE_MISSING wait
// for a push, a rerun or an approval, a FAILED release for a rerun, and
// the ended states for nothing. A live step of such a request that waits
// is STOPPED, not WAITING.
var StoppedRequestStates = []string{"REJECTED", "CONFLICTED", "SOURCE_MISSING", "FAILED", "WITHDRAWN", "OBSOLETE", "FINALIZED"}

// LiveStates are the states of a step that has not ended.
var LiveStates = []string{apigen.ReleaseStepStateQueued.String(), apigen.ReleaseStepStateStarting.String(), apigen.ReleaseStepStateLeased.String(), apigen.ReleaseStepStateRunning.String(), apigen.ReleaseStepStateEnding.String()}

// EndedStates are the states of a step that ended.
var EndedStates = []string{"SUCCEEDED", "FAILED", "SKIPPED", "SUPERSEDED", "OWED"}

// Place is where one step run or request stands.
type Place = apigen.ReleaseQueueDto

// Row is one step run with its request and worktree.
type Row struct {
	Step         store.ReleaseStepRun
	QualifiedID  string
	RequestState string
	// RequestDetail is the request's detail: why it stopped, for one in a
	// StoppedRequestStates state.
	RequestDetail *string
	ProjectID     string
	ProjectSlug   *string
	RepoID        string
	RepoName      string
	WorktreeKind  string
	WorktreeName  string
	// JobPlace is where the step's job was planned to run, as stored; nil
	// for a step older than jobs.
	JobPlace *string
	// TurnAt is when the step's turn in its pipeline came (live steps only).
	TurnAt time.Time
	// Priority is the request's (requests.Rank), higher first, and
	// RunStart when its run started (live steps only).
	Priority int
	RunStart time.Time
}

// Priorities are the request priorities, lowest first. requests.Priorities
// is this list.
var Priorities = []string{"LOWEST", "LOW", "MEDIUM", "HIGH", "HIGHER", "BLOCKING"}

// DefaultPriority is the index in Priorities of a request whose sources
// name none (MEDIUM).
const DefaultPriority = 2

// Key names a step of a repository, for its expected run time.
type Key struct{ RepoID, Phase, Step string }

// Durations are the expected run times by step.
type Durations map[Key]time.Duration

// Expected is the expected run time of r, or 0 when none is known.
func (d Durations) Expected(r Row) time.Duration {
	return d[keyOf(r)]
}

func keyOf(r Row) Key { return Key{r.RepoID, r.Step.Phase, r.Step.Step} }

// GroupOf is the group of a step run.
func GroupOf(s store.ReleaseStepRun) Group {
	switch s.State {
	case apigen.ReleaseStepStateRunning.String(), apigen.ReleaseStepStateEnding.String():
		return Running
	case apigen.ReleaseStepStateStarting.String(), apigen.ReleaseStepStateLeased.String():
		if s.GrantedAt != nil || s.StartedAt != nil {
			return Running
		}
		return Next
	case apigen.ReleaseStepStateQueued.String():
		return Waiting
	}
	return Finished
}

// Plan is the live steps of one project, or of several in one queue, in
// answer order, each with its place.
type Plan struct {
	Rows   []Row
	Places map[int64]Place
}

// Compute orders the live rows and gives each its place. The scheduler serves
// all projects by one order, so rows of several stand in one queue (qits-5892).
// now is the clock the predictions start from.
func Compute(rows []Row, d Durations, now time.Time) Plan {
	places := make(map[int64]Place, len(rows))
	byWorktree := map[int64][]Row{}
	var running, next, waiting []Row
	for _, r := range rows {
		byWorktree[r.Step.WorktreeID] = append(byWorktree[r.Step.WorktreeID], r)
		switch GroupOf(r.Step) {
		case Running:
			running = append(running, r)
		case Next:
			next = append(next, r)
		case Waiting:
			waiting = append(waiting, r)
		}
	}
	for _, ws := range byWorktree {
		slices.SortFunc(ws, func(a, b Row) int {
			return cmp.Or(cmp.Compare(a.Step.Generation, b.Step.Generation), cmp.Compare(a.Step.Position, b.Step.Position), cmp.Compare(a.Step.ID, b.Step.ID))
		})
	}

	// Running: oldest start first. Each finishes at its start and its
	// expected time.
	slices.SortFunc(running, func(a, b Row) int {
		return cmp.Or(compareTime(startOf(a), startOf(b)), cmp.Compare(a.Step.ID, b.Step.ID))
	})
	// The predicted ends of what runs on each target, earliest first: a
	// step that waits for room there starts when one of them ends.
	frees := map[string][]time.Time{}
	for _, r := range running {
		p := Place{Group: Running, Position: nil, Reason: nil, PredictedStartAt: nil, PredictedFinishAt: nil}
		if e := d.Expected(r); e > 0 {
			p.PredictedFinishAt = ptr(maxTime(startOf(r).Add(e), now))
		}
		places[r.Step.ID] = p
		if p.PredictedFinishAt != nil && r.Step.TargetID != nil {
			frees[*r.Step.TargetID] = append(frees[*r.Step.TargetID], *p.PredictedFinishAt)
		}
	}
	for t := range frees {
		slices.SortFunc(frees[t], compareTime)
	}

	// Next: the scheduler's order: the higher priority first, then the
	// run that started first, then the oldest turn.
	slices.SortFunc(next, func(a, b Row) int {
		return cmp.Or(cmp.Compare(b.Priority, a.Priority), compareTime(a.RunStart, b.RunStart),
			compareTime(a.TurnAt, b.TurnAt), cmp.Compare(a.Step.ID, b.Step.ID))
	})
	onTarget := map[string]int{}
	for i, r := range next {
		p := Place{Group: Next, Position: ptr(int32(i + 1)), Reason: waitOf(r), PredictedStartAt: nil, PredictedFinishAt: nil}
		if t := r.Step.TargetID; t != nil {
			if k := onTarget[*t]; k < len(frees[*t]) {
				p.PredictedStartAt = ptr(frees[*t][k])
			}
			onTarget[*t]++
		}
		if p.PredictedStartAt != nil {
			if e := d.Expected(r); e > 0 {
				p.PredictedFinishAt = ptr(p.PredictedStartAt.Add(e))
			}
		}
		places[r.Step.ID] = p
	}

	// Waiting: each behind the step before it in its pipeline, which says
	// when it may start.
	for _, ws := range byWorktree {
		var before *Row
		for i := range ws {
			r := ws[i]
			if GroupOf(r.Step) != Waiting {
				before = &ws[i]
				continue
			}
			p := Place{Group: Waiting, Reason: waitingReason(r, before), Position: nil, PredictedStartAt: nil, PredictedFinishAt: nil}
			if before != nil {
				if prev, ok := places[before.Step.ID]; ok && prev.PredictedFinishAt != nil {
					p.PredictedStartAt = ptr(maxTime(*prev.PredictedFinishAt, now))
					if e := d.Expected(r); e > 0 {
						p.PredictedFinishAt = ptr(p.PredictedStartAt.Add(e))
					}
				}
			}
			places[r.Step.ID] = p
			before = &ws[i]
		}
	}
	slices.SortFunc(waiting, func(a, b Row) int {
		return cmp.Or(compareTime(a.TurnAt, b.TurnAt), cmp.Compare(a.Step.WorktreeID, b.Step.WorktreeID),
			cmp.Compare(a.Step.Position, b.Step.Position), cmp.Compare(a.Step.ID, b.Step.ID))
	})

	ordered := make([]Row, 0, len(rows))
	ordered = append(ordered, running...)
	ordered = append(ordered, next...)
	ordered = append(ordered, waiting...)
	return Plan{Rows: ordered, Places: places}
}

// waitOf is why a step that asked for its lease does not run yet: the
// lease's own wait, as the step's detail holds it.
func waitOf(r Row) *string {
	if r.Step.Detail != nil && *r.Step.Detail != "" {
		return r.Step.Detail
	}
	if r.Step.State == apigen.ReleaseStepStateStarting.String() {
		return ptr("Asking for its container.")
	}
	return ptr("Waiting for a target with room for it.")
}

// waitingReason is why a QUEUED step does not ask for its lease yet.
func waitingReason(r Row, before *Row) *string {
	if r.Step.Detail != nil && *r.Step.Detail != "" {
		return r.Step.Detail
	}
	if before != nil {
		return ptr(fmt.Sprintf("Waits for %s/%s, the step before it.", before.Step.Phase, before.Step.Step))
	}
	switch r.RequestState {
	case "QUEUED":
		return ptr("Its request is queued behind another request.")
	}
	return ptr("Waits for its turn in the pipeline.")
}

// WithStopped moves the WAITING steps of a request that does not move by
// itself to STOPPED (qits-3973), each with its request's state and detail
// as its reason, and answers them after the WAITING ones. A step behind one
// that runs or asks for its lease still WAITs: its pipeline moves.
func (p Plan) WithStopped() Plan {
	places := make(map[int64]Place, len(p.Places))
	for id, pl := range p.Places {
		places[id] = pl
	}
	byWorktree := map[int64][]Row{}
	for _, r := range p.Rows {
		byWorktree[r.Step.WorktreeID] = append(byWorktree[r.Step.WorktreeID], r)
	}
	for _, ws := range byWorktree {
		slices.SortFunc(ws, func(a, b Row) int {
			return cmp.Or(cmp.Compare(a.Step.Generation, b.Step.Generation), cmp.Compare(a.Step.Position, b.Step.Position), cmp.Compare(a.Step.ID, b.Step.ID))
		})
		moving := false
		for _, r := range ws {
			pl := places[r.Step.ID]
			switch {
			case pl.Group == Running || pl.Group == Next:
				moving = true
			case pl.Group == Waiting && !moving && slices.Contains(StoppedRequestStates, r.RequestState):
				places[r.Step.ID] = Place{Group: Stopped, Reason: stoppedReason(r), Position: nil, PredictedStartAt: nil, PredictedFinishAt: nil}
			}
		}
	}
	rows := make([]Row, 0, len(p.Rows))
	var stopped []Row
	for _, r := range p.Rows {
		if places[r.Step.ID].Group == Stopped {
			stopped = append(stopped, r)
			continue
		}
		rows = append(rows, r)
	}
	return Plan{Rows: append(rows, stopped...), Places: places}
}

// stoppedReason is why a STOPPED step does not move: its request's state
// and detail.
func stoppedReason(r Row) *string {
	if d := text(r.RequestDetail); d != "" {
		return ptr("The request is " + r.RequestState + ": " + d)
	}
	return ptr("The request is " + r.RequestState + ".")
}

// EndedPlace is the place of an ended step.
func EndedPlace() Place {
	return Place{Group: Finished, Position: nil, Reason: nil, PredictedStartAt: nil, PredictedFinishAt: nil}
}

// Summary is the place of a request, from the places of its live steps.
type Summary struct {
	Place
	// Step is the live step that decides the place: the running one, the
	// first that waits for its lease, or the first that waits; nil when
	// the request has no live step.
	Step *Row
	// Rank is the request's place among the requests with live steps:
	// the order of its first step in the plan.
	Rank int
}

// Requests sums up the places of each request's live steps: RUNNING when
// one of them runs, NEXT when one waits for its lease, WAITING when its
// steps wait for each other. The NEXT requests are numbered from 1 in the
// order of their first waiting lease. A request with no live step has no
// summary.
func (p Plan) Requests() map[string]Summary {
	out := map[string]Summary{}
	next := 0
	for i := range p.Rows {
		r := p.Rows[i]
		pl := p.Places[r.Step.ID]
		s, seen := out[r.Step.RequestID]
		if !seen {
			s = Summary{Place: Place{Group: pl.Group, Reason: pl.Reason, PredictedStartAt: pl.PredictedStartAt, Position: nil, PredictedFinishAt: nil}, Step: &p.Rows[i], Rank: len(out)}
			if pl.Group == Next {
				next++
				s.Position = ptr(int32(next))
			}
			if pl.Group != Running {
				s.Reason = ptr(r.Step.Phase + "/" + r.Step.Step + ": " + text(pl.Reason))
			}
		}
		// The request ends when its last live step is predicted to end;
		// unknown when any of them is unknown.
		switch {
		case !seen:
			s.PredictedFinishAt = pl.PredictedFinishAt
		case s.PredictedFinishAt != nil && pl.PredictedFinishAt != nil && pl.PredictedFinishAt.After(*s.PredictedFinishAt):
			s.PredictedFinishAt = pl.PredictedFinishAt
		case pl.PredictedFinishAt == nil:
			s.PredictedFinishAt = nil
		}
		out[r.Step.RequestID] = s
	}
	return out
}

// Load reads the expected run times of the steps rows name.
func Load(ctx context.Context, q *store.Queries, rows []Row) (Durations, error) {
	d := Durations{}
	if len(rows) == 0 {
		return d, nil
	}
	repos, steps := map[string]bool{}, map[string]bool{}
	for _, r := range rows {
		repos[r.RepoID], steps[r.Step.Step] = true, true
	}
	got, err := q.ListStepDurations(ctx, store.ListStepDurationsParams{RepoIds: keys(repos), Steps: keys(steps)})
	if err != nil {
		return nil, err
	}
	for _, g := range got {
		d[Key{g.RepoID, g.Phase, g.Step}] = time.Duration(g.Seconds * float64(time.Second)).Round(time.Second)
	}
	return d, nil
}

// LiveOf reads the live step runs of the projects (ids or slugs), of all
// projects when there is none.
func LiveOf(ctx context.Context, q *store.Queries, projects []string) ([]Row, error) {
	got, err := q.ListQueueLiveSteps(ctx, store.ListQueueLiveStepsParams{Projects: append([]string{}, projects...), EveryProject: len(projects) == 0, Priorities: Priorities, DefaultPriority: DefaultPriority})
	if err != nil {
		return nil, err
	}
	rows := make([]Row, 0, len(got))
	for _, g := range got {
		rows = append(rows, Row{Step: g.ReleaseStepRun, QualifiedID: g.QualifiedID, RequestState: g.RequestState, RequestDetail: g.RequestDetail,
			ProjectID: g.ProjectID, ProjectSlug: g.ProjectSlug, RepoID: g.RepoID, RepoName: g.RepoName, WorktreeKind: g.WorktreeKind, WorktreeName: g.WorktreeName, JobPlace: g.JobPlace, TurnAt: g.TurnAt,
			Priority: int(g.Priority), RunStart: g.AttemptStartedAt})
	}
	return rows, nil
}

// expectedFor is how long Reader.Plan keeps an expected run time: reading them
// is by far the dearest part of a plan (qits-5566), and a median of five runs
// hardly moves.
const expectedFor = time.Minute

// expectation is one kept run time, 0 when none is known.
type expectation struct {
	run time.Duration
	at  time.Time
}

// Plan is OfProjects with run times that are up to expectedFor old, for the
// reads that come again with every change of the queue: one statement, and
// another one for the steps it has no run time of.
func (r *Reader) Plan(ctx context.Context, q *store.Queries, projects []string) (Plan, error) {
	return r.PlanAt(ctx, q, projects, r.now())
}

// PlanAt is Plan with its predictions made at now. At the zero time they depend
// on the steps alone, so two plans can be compared.
func (r *Reader) PlanAt(ctx context.Context, q *store.Queries, projects []string, now time.Time) (Plan, error) {
	rows, err := LiveOf(ctx, q, projects)
	if err != nil {
		return Plan{}, err
	}
	d, err := r.durations(ctx, q, rows)
	if err != nil {
		return Plan{}, err
	}
	return Compute(rows, d, now), nil
}

func (r *Reader) durations(ctx context.Context, q *store.Queries, rows []Row) (Durations, error) {
	r.expectedMu.Lock()
	defer r.expectedMu.Unlock()
	now := r.now()
	var missing []Row
	for _, row := range rows {
		if e, ok := r.expected[keyOf(row)]; !ok || now.Sub(e.at) >= expectedFor {
			missing = append(missing, row)
		}
	}
	if len(missing) > 0 {
		read, err := Load(ctx, q, missing)
		if err != nil {
			return nil, err
		}
		for k, e := range r.expected {
			if now.Sub(e.at) >= expectedFor {
				delete(r.expected, k)
			}
		}
		if r.expected == nil {
			r.expected = map[Key]expectation{}
		}
		for _, row := range missing {
			r.expected[keyOf(row)] = expectation{run: read[keyOf(row)], at: now}
		}
	}
	d := Durations{}
	for _, row := range rows {
		d[keyOf(row)] = r.expected[keyOf(row)].run
	}
	return d, nil
}

// OfProjects is the one plan of the live steps of the projects (ids or slugs),
// of all projects when there is none.
func OfProjects(ctx context.Context, q *store.Queries, projects []string, now time.Time) (Plan, Durations, error) {
	rows, err := LiveOf(ctx, q, projects)
	if err != nil {
		return Plan{}, nil, err
	}
	d, err := Load(ctx, q, rows)
	if err != nil {
		return Plan{}, nil, err
	}
	return Compute(rows, d, now), d, nil
}

func startOf(r Row) time.Time {
	switch {
	case r.Step.StartedAt != nil:
		return *r.Step.StartedAt
	case r.Step.GrantedAt != nil:
		return *r.Step.GrantedAt
	}
	return r.TurnAt
}

func compareTime(a, b time.Time) int { return a.Compare(b) }

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func text(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func ptr[T any](v T) *T { return &v }

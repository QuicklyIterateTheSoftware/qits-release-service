package queue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/failures"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// StepView is one step run as the project-wide reads answer it. JobID is the
// job it belongs to and Place where that job was planned to run (PREPARER,
// CONTAINER), as stored, so a later rule of places rewrites no history
// (qits-4253); both are nil for a step older than jobs.
type StepView struct {
	ID                 int64   `json:"id"`
	RequestID          string  `json:"requestId"`
	RequestQualifiedID string  `json:"requestQualifiedId"`
	RequestState       string  `json:"requestState"`
	ProjectID          string  `json:"projectId"`
	ProjectSlug        *string `json:"projectSlug"`
	RepoID             string  `json:"repoId"`
	Repository         string  `json:"repository"`
	WorktreeID         int64   `json:"worktreeId"`
	WorktreeKind       string  `json:"worktreeKind"`
	Worktree           string  `json:"worktree"`
	JobID              *int64  `json:"jobId"`
	Place              *string `json:"place"`
	Generation         int64   `json:"generation"`
	Position           int32   `json:"position"`
	Phase              string  `json:"phase"`
	Step               string  `json:"step"`
	Owner              string  `json:"owner"`
	Sha                string  `json:"sha"`
	State              string  `json:"state"`
	Attempt            int32   `json:"attempt"`
	Queue              Place   `json:"queue"`
	TargetID           *string `json:"targetId"`
	TargetName         *string `json:"targetName"`
	MemoryMB           *int32  `json:"memoryMb"`
	MemoryHeldMB       int32   `json:"memoryHeldMb"`
	ExitCode           *int32  `json:"exitCode"`
	OOMKilled          *bool   `json:"oomKilled"`
	Failure            *string `json:"failure"`
	Detail             *string `json:"detail"`
	// Failures are what failed in a FAILED step, read from its log
	// (qits-4026); empty otherwise.
	Failures        failures.List `json:"failures"`
	QueuedAt        time.Time     `json:"queuedAt"`
	StartedAt       *time.Time    `json:"startedAt"`
	FinishedAt      *time.Time    `json:"finishedAt"`
	DurationSeconds *int64        `json:"durationSeconds"`
	ExpectedSeconds *int64        `json:"expectedSeconds"`
	LogPath         string        `json:"logPath"`
}

// Counts are how many steps of each group an answer holds.
type Counts struct {
	Running int `json:"running"`
	Next    int `json:"next"`
	Waiting int `json:"waiting"`
	// Stopped are the steps of requests that do not move by themselves
	// (qits-3973), apart from Waiting.
	Stopped  int `json:"stopped"`
	Finished int `json:"finished"`
}

// Answer is the project-wide read of the step runs.
type Answer struct {
	Steps  []StepView `json:"steps"`
	Counts Counts     `json:"counts"`
}

// TargetNames names the targets by id (qits-system's targets).
type TargetNames interface {
	TargetNames(ctx context.Context) (map[string]string, error)
}

// Reader answers the project-wide reads.
type Reader struct {
	DB *db.Pool
	// Targets names the targets; nil names none.
	Targets TargetNames
	// Now is the clock; time.Now when nil.
	Now func() time.Time
	Log *slog.Logger

	// Leases lists this service's live leases (qits-3961); nil reads none.
	Leases Uses

	mu      sync.Mutex
	names   map[string]string
	namedAt time.Time

	usesMu   sync.Mutex
	usesRead []system.Use
	usesAt   time.Time

	// Preparers reads the targets' standing release preparers (qits-4253);
	// nil reads none.
	Preparers Preparers

	preparersMu   sync.Mutex
	preparersRead []system.Preparer
	preparersAt   time.Time
}

// namesFor is how long the target names are kept: targets are seldom renamed.
const namesFor = time.Minute

// The limits of the ended steps a read answers.
const (
	DefaultLimit = 50
	MaxLimit     = 500
)

// Filter narrows the project-wide read.
type Filter struct {
	// Groups and States keep the steps in one of them; both empty keep all.
	Groups, States []string
	// Repository is a repository's id or name; Request a request's id or
	// qualified id. Empty keeps all.
	Repository, Request string
	// Limit caps the ended steps.
	Limit int
}

// ErrFilter is a filter the read does not know.
var ErrFilter = errors.New("queue: unknown filter")

// ParseFilter reads the query parameters of the project-wide read.
func ParseFilter(state, repository, request, limit string) (Filter, error) {
	f := Filter{Repository: strings.TrimSpace(repository), Request: strings.TrimSpace(request), Limit: DefaultLimit}
	for _, w := range strings.Split(state, ",") {
		w = strings.ToUpper(strings.TrimSpace(w))
		switch {
		case w == "":
		case w == "LIVE":
			f.Groups = append(f.Groups, Running, Next, Waiting)
		case slices.Contains(Groups, w):
			f.Groups = append(f.Groups, w)
		case slices.Contains(LiveStates, w) || slices.Contains(EndedStates, w):
			f.States = append(f.States, w)
		default:
			return f, fmt.Errorf("%w: state is a comma list of RUNNING, NEXT, WAITING, STOPPED, FINISHED, LIVE or a step state (%s, %s), not %q",
				ErrFilter, strings.Join(LiveStates, ", "), strings.Join(EndedStates, ", "), w)
		}
	}
	if l := strings.TrimSpace(limit); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 1 || n > MaxLimit {
			return f, fmt.Errorf("%w: limit is a number from 1 to %d, not %q", ErrFilter, MaxLimit, limit)
		}
		f.Limit = n
	}
	return f, nil
}

// keeps says whether the filter keeps a step of group g in state s.
func (f Filter) keeps(g, s string) bool {
	if len(f.Groups) == 0 && len(f.States) == 0 {
		return true
	}
	return slices.Contains(f.Groups, g) || slices.Contains(f.States, s)
}

// endedStates are the ended states the filter asks for; none when it asks
// for no ended step.
func (f Filter) endedStates() []string {
	if len(f.Groups) == 0 && len(f.States) == 0 || slices.Contains(f.Groups, Finished) {
		return EndedStates
	}
	var out []string
	for _, s := range f.States {
		if slices.Contains(EndedStates, s) {
			out = append(out, s)
		}
	}
	return out
}

func (f Filter) matches(r Row) bool {
	return (f.Repository == "" || r.RepoID == f.Repository || r.RepoName == f.Repository) &&
		(f.Request == "" || r.Step.RequestID == f.Request || strings.EqualFold(r.QualifiedID, f.Request))
}

func (r *Reader) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

func (r *Reader) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}

// TargetNames are the targets' names at qits-system by their ids, kept for a
// few seconds; nil when it cannot be read.
func (r *Reader) TargetNames(ctx context.Context) map[string]string { return r.targetNames(ctx) }

// targetNames are the targets' names, kept for namesFor. A failed read
// names none; the ids are still answered.
func (r *Reader) targetNames(ctx context.Context) map[string]string {
	if r.Targets == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.names != nil && r.now().Sub(r.namedAt) < namesFor {
		return r.names
	}
	names, err := r.Targets.TargetNames(ctx)
	if err != nil {
		r.log().Warn("the targets' names could not be read from qits-system; the steps name their target by id", "error", err)
		return r.names
	}
	r.names, r.namedAt = names, r.now()
	return names
}

// Steps answers a project's step runs (its id or slug) in execution order:
// the live ones the filter keeps, then the newest ended ones, at most
// f.Limit.
func (r *Reader) Steps(ctx context.Context, project string, f Filter) (Answer, error) {
	q := store.Open(r.DB)
	now := r.now()
	plan, d, err := OfProject(ctx, q, project, now)
	if err != nil {
		return Answer{}, err
	}
	plan = plan.WithStopped()
	names := r.targetNames(ctx)
	out := Answer{Steps: []StepView{}}
	for _, row := range plan.Rows {
		p := plan.Places[row.Step.ID]
		if !f.matches(row) || !f.keeps(p.Group, row.Step.State) {
			continue
		}
		out.Steps = append(out.Steps, viewOf(row, p, d, names, now))
		out.count(p.Group)
	}
	if states := f.endedStates(); len(states) > 0 {
		ended, err := q.ListQueueEndedSteps(ctx, store.ListQueueEndedStepsParams{Project: project, States: states,
			Repository: text0(f.Repository), Request: text0(f.Request), MaxRows: int32(f.Limit)})
		if err != nil {
			return Answer{}, err
		}
		rows := make([]Row, 0, len(ended))
		for _, g := range ended {
			rows = append(rows, Row{Step: g.ReleaseStepRun, QualifiedID: g.QualifiedID, RequestState: g.RequestState, ProjectID: g.ProjectID, ProjectSlug: g.ProjectSlug,
				RepoID: g.RepoID, RepoName: g.RepoName, WorktreeKind: g.WorktreeKind, WorktreeName: g.WorktreeName, JobPlace: text0(g.JobPlace)})
		}
		de, err := Load(ctx, q, rows)
		if err != nil {
			return Answer{}, err
		}
		for _, row := range rows {
			out.Steps = append(out.Steps, viewOf(row, EndedPlace(), de, names, now))
			out.count(Finished)
		}
	}
	return out, nil
}

func (a *Answer) count(g string) {
	switch g {
	case Running:
		a.Counts.Running++
	case Next:
		a.Counts.Next++
	case Waiting:
		a.Counts.Waiting++
	case Stopped:
		a.Counts.Stopped++
	default:
		a.Counts.Finished++
	}
}

// ErrNoStep is a step run of no request of the project.
var ErrNoStep = errors.New("queue: no such step run in the project")

// Step answers one step run of a project, or of any when project is "", with
// its place.
func (r *Reader) Step(ctx context.Context, project string, id int64) (StepView, error) {
	q := store.Open(r.DB)
	g, err := q.GetQueueStep(ctx, store.GetQueueStepParams{Project: project, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return StepView{}, ErrNoStep
	}
	if err != nil {
		return StepView{}, err
	}
	now := r.now()
	row := Row{Step: g.ReleaseStepRun, QualifiedID: g.QualifiedID, RequestState: g.RequestState, ProjectID: g.ProjectID, ProjectSlug: g.ProjectSlug,
		RepoID: g.RepoID, RepoName: g.RepoName, WorktreeKind: g.WorktreeKind, WorktreeName: g.WorktreeName, JobPlace: g.JobPlace}
	if GroupOf(row.Step) == Finished {
		d, err := Load(ctx, q, []Row{row})
		if err != nil {
			return StepView{}, err
		}
		return viewOf(row, EndedPlace(), d, r.targetNames(ctx), now), nil
	}
	// A live step's place is among the project's live steps.
	plan, d, err := OfProject(ctx, q, g.ProjectID, now)
	if err != nil {
		return StepView{}, err
	}
	plan = plan.WithStopped()
	for _, live := range plan.Rows {
		if live.Step.ID == id {
			return viewOf(live, plan.Places[id], d, r.targetNames(ctx), now), nil
		}
	}
	// It ended between the two reads (or is past the plan's limit): its
	// group alone.
	return viewOf(row, Place{Group: GroupOf(row.Step)}, d, r.targetNames(ctx), now), nil
}

// viewOf is the view of one row at its place.
func viewOf(r Row, p Place, d Durations, names map[string]string, now time.Time) StepView {
	s := r.Step
	v := StepView{ID: s.ID, RequestID: s.RequestID, RequestQualifiedID: r.QualifiedID, RequestState: r.RequestState, ProjectID: r.ProjectID, ProjectSlug: r.ProjectSlug,
		RepoID: r.RepoID, Repository: r.RepoName, WorktreeID: s.WorktreeID, WorktreeKind: r.WorktreeKind, Worktree: r.WorktreeName,
		JobID: s.JobID, Place: r.JobPlace,
		Generation: s.Generation, Position: s.Position, Phase: s.Phase, Step: s.Step, Owner: s.Owner, Sha: s.Sha, State: s.State,
		Attempt: s.Attempt, Queue: p, TargetID: s.TargetID, MemoryMB: s.MemoryMb, ExitCode: s.ExitCode, OOMKilled: s.OomKilled,
		Failure: s.Failure, Detail: s.Detail, Failures: failures.Of(s.State == "FAILED", s.Failures), QueuedAt: s.CreatedAt, StartedAt: s.StartedAt, FinishedAt: s.FinishedAt,
		LogPath: fmt.Sprintf("/release/api/repositories/%s/release-requests/%s/steps/%d/log", r.RepoID, s.RequestID, s.ID)}
	if s.TargetID != nil {
		if n, ok := names[*s.TargetID]; ok && n != "" {
			v.TargetName = &n
		}
	}
	// A running step holds the memory its lease asked for; one that waits
	// or ended holds none.
	if p.Group == Running && s.MemoryMb != nil {
		v.MemoryHeldMB = *s.MemoryMb
	}
	if s.StartedAt != nil {
		end := now
		if s.FinishedAt != nil {
			end = *s.FinishedAt
		}
		v.DurationSeconds = ptr(int64(max(end.Sub(*s.StartedAt), 0) / time.Second))
	}
	if e := d.Expected(r); e > 0 {
		v.ExpectedSeconds = ptr(int64(e / time.Second))
	}
	return v
}

func text0(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Clock is the reader's now.
func (r *Reader) Clock() time.Time { return r.now() }

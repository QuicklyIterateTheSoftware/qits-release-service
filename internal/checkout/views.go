package checkout

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/failures"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// View is a request's standing checkout: its volume and its worktrees.
type View struct {
	// Volume is nil until the request is owed one.
	Volume    *VolumeView    `json:"volume"`
	Worktrees []WorktreeView `json:"worktrees"`
}

// VolumeView is the request's volume.
type VolumeView struct {
	WorkKey  string  `json:"workKey"`
	State    string  `json:"state"`
	TargetID *string `json:"targetId"`
	// TargetName is that target's name; null when it is not known.
	TargetName *string   `json:"targetName"`
	SyncedSha  *string   `json:"syncedSha"`
	Attempts   int32     `json:"attempts"`
	Detail     *string   `json:"detail"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

// WorktreeView is one worktree of the volume.
type WorktreeView struct {
	ID         int64     `json:"id"`
	Kind       string    `json:"kind"`
	Name       string    `json:"name"`
	Path       string    `json:"path"`
	Branch     string    `json:"branch"`
	Generation int64     `json:"generation"`
	WantedSha  *string   `json:"wantedSha"`
	Sha        *string   `json:"sha"`
	State      string    `json:"state"`
	Detail     *string   `json:"detail"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

// StepView is one run of a step.
type StepView struct {
	ID         int64   `json:"id"`
	WorktreeID int64   `json:"worktreeId"`
	Generation int64   `json:"generation"`
	Position   int32   `json:"position"`
	Phase      string  `json:"phase"`
	Step       string  `json:"step"`
	Owner      string  `json:"owner"`
	Sha        string  `json:"sha"`
	State      string  `json:"state"`
	Attempt    int32   `json:"attempt"`
	LeaseID    *string `json:"leaseId"`
	// JobID is the job the step belongs to (qits-3601); null for a step
	// planned before jobs were.
	JobID *int64 `json:"jobId"`
	// MemoryMB is the release memory the lease asks for (0: a checkout or
	// dependency step); TargetID the target qits-system placed it on. Both
	// are null until the step asks for its lease, or is placed.
	MemoryMB *int32  `json:"memoryMb"`
	TargetID *string `json:"targetId"`
	// TargetName is that target's name; null when it is not known.
	TargetName *string `json:"targetName"`
	ExitCode   *int32  `json:"exitCode"`
	OOMKilled  *bool   `json:"oomKilled"`
	Detail     *string `json:"detail"`
	// Failures are what failed in a FAILED step, read from its log: the
	// failing tests or the compiler errors (qits-4026). Empty otherwise,
	// and where the log names none: the detail then ends with its last lines.
	Failures   failures.List `json:"failures"`
	CreatedAt  time.Time     `json:"createdAt"`
	StartedAt  *time.Time    `json:"startedAt"`
	FinishedAt *time.Time    `json:"finishedAt"`
}

// Read answers the standing checkout of a request.
func (s *Service) Read(ctx context.Context, requestID string) (View, error) {
	q := s.queries()
	view := View{Worktrees: []WorktreeView{}}
	v, err := q.GetVolume(ctx, requestID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return view, err
	default:
		var names map[string]string
		if v.TargetID != nil {
			names = s.targetNames(ctx)
		}
		view.Volume = &VolumeView{WorkKey: v.WorkKey, State: v.State, TargetID: v.TargetID, TargetName: targetNamed(names, v.TargetID), SyncedSha: v.SyncedSha,
			Attempts: v.Attempts, Detail: v.Detail, UpdatedAt: v.UpdatedAt}
	}
	worktrees, err := q.ListWorktrees(ctx, requestID)
	if err != nil {
		return view, err
	}
	for _, w := range worktrees {
		view.Worktrees = append(view.Worktrees, WorktreeView{ID: w.ID, Kind: w.Kind, Name: w.Name, Path: w.Path, Branch: w.Branch,
			Generation: w.Generation, WantedSha: w.WantedSha, Sha: w.Sha, State: w.State, Detail: w.Detail, UpdatedAt: w.UpdatedAt})
	}
	return view, nil
}

// targetNames are the targets' names by id, nil when they are not known.
func (s *Service) targetNames(ctx context.Context) map[string]string {
	if s.TargetNames == nil {
		return nil
	}
	return s.TargetNames(ctx)
}

func targetNamed(names map[string]string, id *string) *string {
	if id == nil || names[*id] == "" {
		return nil
	}
	name := names[*id]
	return &name
}

// Steps answers the step runs of a request, newest first.
func (s *Service) Steps(ctx context.Context, requestID string) ([]StepView, error) {
	runs, err := s.queries().ListStepRuns(ctx, requestID)
	if err != nil {
		return nil, err
	}
	var names map[string]string
	if slices.ContainsFunc(runs, func(r store.ReleaseStepRun) bool { return r.TargetID != nil }) {
		names = s.targetNames(ctx)
	}
	steps := make([]StepView, 0, len(runs))
	for _, r := range runs {
		steps = append(steps, StepView{ID: r.ID, WorktreeID: r.WorktreeID, Generation: r.Generation, Position: r.Position,
			Phase: r.Phase, Step: r.Step, Owner: r.Owner, Sha: r.Sha, State: r.State, Attempt: r.Attempt, LeaseID: r.LeaseID, JobID: r.JobID,
			MemoryMB: r.MemoryMb, TargetID: r.TargetID, TargetName: targetNamed(names, r.TargetID), ExitCode: r.ExitCode, OOMKilled: r.OomKilled, Detail: r.Detail, Failures: failures.Of(r.State == StepFailed, r.Failures), CreatedAt: r.CreatedAt, StartedAt: r.StartedAt,
			FinishedAt: r.FinishedAt})
	}
	return steps, nil
}

// Watch is what GET on a request shows of its standing checkout, so a
// person can follow a request with one read: the volume, the worktrees and
// every step run, newest first, each with its state, lease, memory and
// target. The fold's verdict is the request's own buildVerdict.
type Watch struct {
	View
	Steps []StepView `json:"steps"`
}

// Watch answers the standing checkout of a request and its step runs.
func (s *Service) Watch(ctx context.Context, requestID string) (Watch, error) {
	view, err := s.Read(ctx, requestID)
	if err != nil {
		return Watch{}, err
	}
	steps, err := s.Steps(ctx, requestID)
	if err != nil {
		return Watch{}, err
	}
	return Watch{View: view, Steps: steps}, nil
}

// PipelineView is the pipeline of one fold of a request (qits-4251): every
// move of every worktree of that fold (the fold, its sources, automations,
// release commit and release, a replan, a volume held anew) appended its
// jobs to it, in order.
type PipelineView struct {
	ID      int64  `json:"id"`
	FoldSha string `json:"foldSha"`
	// CliVersion is the qits CLI the steps of an older pipeline used; null
	// on every new one, as no step uses it (qits-4717).
	CliVersion *string   `json:"cliVersion"`
	CreatedAt  time.Time `json:"createdAt"`
	Jobs       []JobView `json:"jobs"`
	// jobless are the moves that planned no step, oldest first: read as
	// attempts alone (Attempts).
	jobless []AttemptView
}

// JobView is a run of consecutive steps of one worktree move in one place:
// PREPARER, the target's standing preparer, or CONTAINER, the request's own
// container. It names its move (qits-4251): the worktree, its kind, name
// and label (qits-4009), the generation, the commit it runs at, and the
// worktree's kind when it was planned.
type JobView struct {
	ID            int64      `json:"id"`
	Position      int32      `json:"position"`
	Name          string     `json:"name"`
	Place         string     `json:"place"`
	WorktreeID    int64      `json:"worktreeId"`
	WorktreeKind  string     `json:"worktreeKind"`
	WorktreeName  string     `json:"worktreeName"`
	WorktreeLabel string     `json:"worktreeLabel"`
	Generation    int64      `json:"generation"`
	Sha           string     `json:"sha"`
	Kind          string     `json:"kind"`
	CreatedAt     time.Time  `json:"createdAt"`
	Steps         []StepView `json:"steps"`
}

// AttemptView is one build attempt of a fold: the jobs of one move of a
// worktree, as GET …/builds answered a pipeline before a fold had one
// (folds[].pipelines). Its id is its first job's. A move that planned no
// step (its plan does not compose, its branch is no safe name) has no jobs
// and an id of its own, which no job shares. It stays until landing and the
// CLI read folds[].pipeline (qits-4253).
type AttemptView struct {
	ID            int64     `json:"id"`
	WorktreeID    int64     `json:"worktreeId"`
	WorktreeKind  string    `json:"worktreeKind"`
	WorktreeName  string    `json:"worktreeName"`
	WorktreeLabel string    `json:"worktreeLabel"`
	Generation    int64     `json:"generation"`
	Sha           string    `json:"sha"`
	CreatedAt     time.Time `json:"createdAt"`
	Jobs          []JobView `json:"jobs"`
}

// Attempts are p's build attempts, newest first: its jobs by worktree
// move, each move's jobs in order, and the moves without a job where they
// were planned among them.
func (p PipelineView) Attempts() []AttemptView {
	type move struct{ worktree, generation int64 }
	at := map[move]int{}
	var out []AttemptView
	for _, j := range p.Jobs {
		m := move{j.WorktreeID, j.Generation}
		i, ok := at[m]
		if !ok {
			i = len(out)
			at[m] = i
			out = append(out, AttemptView{ID: j.ID, WorktreeID: j.WorktreeID, WorktreeKind: j.WorktreeKind, WorktreeName: j.WorktreeName,
				WorktreeLabel: j.WorktreeLabel, Generation: j.Generation, Sha: j.Sha, CreatedAt: j.CreatedAt, Jobs: []JobView{}})
		}
		out[i].Jobs = append(out[i].Jobs, j)
	}
	for _, m := range p.jobless {
		i := slices.IndexFunc(out, func(a AttemptView) bool { return a.ID > m.ID })
		if i < 0 {
			i = len(out)
		}
		out = slices.Insert(out, i, m)
	}
	slices.Reverse(out)
	if out == nil {
		out = []AttemptView{}
	}
	return out
}

// Pipelines answers a request's pipelines, one per fold, newest first.
func (s *Service) Pipelines(ctx context.Context, requestID string) ([]PipelineView, error) {
	q := s.queries()
	pipes, err := q.ListPipelines(ctx, requestID)
	if err != nil {
		return nil, err
	}
	jobs, err := q.ListJobsOfRequest(ctx, requestID)
	if err != nil {
		return nil, err
	}
	jobless, err := q.ListJoblessMovesOfRequest(ctx, requestID)
	if err != nil {
		return nil, err
	}
	steps, err := s.Steps(ctx, requestID)
	if err != nil {
		return nil, err
	}
	worktrees, err := q.ListWorktrees(ctx, requestID)
	if err != nil {
		return nil, err
	}
	byWorktree := make(map[int64]store.ReleaseWorktree, len(worktrees))
	for _, w := range worktrees {
		byWorktree[w.ID] = w
	}
	byJob := map[int64][]StepView{}
	for i := len(steps) - 1; i >= 0; i-- {
		if j := steps[i].JobID; j != nil {
			byJob[*j] = append(byJob[*j], steps[i])
		}
	}
	byPipe := map[int64][]JobView{}
	for _, j := range jobs {
		st := byJob[j.ID]
		if st == nil {
			st = []StepView{}
		}
		w := byWorktree[j.WorktreeID]
		byPipe[j.PipelineID] = append(byPipe[j.PipelineID], JobView{ID: j.ID, Position: j.Position, Name: j.Name, Place: j.Place,
			WorktreeID: j.WorktreeID, WorktreeKind: w.Kind, WorktreeName: w.Name, WorktreeLabel: worktreeLabel(w),
			Generation: j.Generation, Sha: j.Sha, Kind: j.Kind, CreatedAt: j.CreatedAt, Steps: st})
	}
	movesOf := map[int64][]AttemptView{}
	for _, m := range jobless {
		w := byWorktree[m.WorktreeID]
		movesOf[m.PipelineID] = append(movesOf[m.PipelineID], AttemptView{ID: m.ID, WorktreeID: m.WorktreeID, WorktreeKind: w.Kind,
			WorktreeName: w.Name, WorktreeLabel: worktreeLabel(w), Generation: m.Generation, Sha: m.Sha, CreatedAt: m.CreatedAt, Jobs: []JobView{}})
	}
	out := make([]PipelineView, 0, len(pipes))
	for _, p := range pipes {
		js := byPipe[p.ID]
		if js == nil {
			js = []JobView{}
		}
		out = append(out, PipelineView{ID: p.ID, FoldSha: p.FoldSha, CliVersion: p.CliVersion, CreatedAt: p.CreatedAt, Jobs: js, jobless: movesOf[p.ID]})
	}
	return out, nil
}

// worktreeLabel is what a person calls a worktree: an automation's label,
// else its name.
func worktreeLabel(w store.ReleaseWorktree) string {
	if w.Kind == KindAutomation {
		if k, ok := automations.KindOf(w.Name); ok && k.Label != "" {
			return k.Label
		}
	}
	return w.Name
}

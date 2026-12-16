package checkout

import (
	"context"
	"errors"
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
	WorkKey   string    `json:"workKey"`
	State     string    `json:"state"`
	TargetID  *string   `json:"targetId"`
	SyncedSha *string   `json:"syncedSha"`
	Attempts  int32     `json:"attempts"`
	Detail    *string   `json:"detail"`
	UpdatedAt time.Time `json:"updatedAt"`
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
	MemoryMB  *int32  `json:"memoryMb"`
	TargetID  *string `json:"targetId"`
	ExitCode  *int32  `json:"exitCode"`
	OOMKilled *bool   `json:"oomKilled"`
	Detail    *string `json:"detail"`
	// Failures are what failed in a FAILED step, read from its log: the
	// failing tests or the compiler errors (qits-4026). Empty otherwise,
	// and where the log names none: the detail then ends with its last lines.
	Failures   failures.List `json:"failures"`
	CreatedAt  time.Time          `json:"createdAt"`
	StartedAt  *time.Time         `json:"startedAt"`
	FinishedAt *time.Time         `json:"finishedAt"`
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
		view.Volume = &VolumeView{WorkKey: v.WorkKey, State: v.State, TargetID: v.TargetID, SyncedSha: v.SyncedSha,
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

// Steps answers the step runs of a request, newest first.
func (s *Service) Steps(ctx context.Context, requestID string) ([]StepView, error) {
	runs, err := s.queries().ListStepRuns(ctx, requestID)
	if err != nil {
		return nil, err
	}
	steps := make([]StepView, 0, len(runs))
	for _, r := range runs {
		steps = append(steps, StepView{ID: r.ID, WorktreeID: r.WorktreeID, Generation: r.Generation, Position: r.Position,
			Phase: r.Phase, Step: r.Step, Owner: r.Owner, Sha: r.Sha, State: r.State, Attempt: r.Attempt, LeaseID: r.LeaseID, JobID: r.JobID,
			MemoryMB: r.MemoryMb, TargetID: r.TargetID, ExitCode: r.ExitCode, OOMKilled: r.OomKilled, Detail: r.Detail, Failures: failures.Of(r.State == StepFailed, r.Failures), CreatedAt: r.CreatedAt, StartedAt: r.StartedAt,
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

// PipelineView is one pipeline of a request: one move of a worktree, its
// jobs in order, each with its steps in order (qits-3601). It names its
// worktree (qits-4009): its kind, its name, and its label, an automation's
// label (CLI tapes) or else the name.
type PipelineView struct {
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

// JobView is a run of consecutive steps in one place: PREPARER, the
// target's standing preparer, or CONTAINER, the request's own container.
type JobView struct {
	ID       int64      `json:"id"`
	Position int32      `json:"position"`
	Name     string     `json:"name"`
	Place    string     `json:"place"`
	Steps    []StepView `json:"steps"`
}

// Pipelines answers a request's pipelines, newest first.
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
		byPipe[j.PipelineID] = append(byPipe[j.PipelineID], JobView{ID: j.ID, Position: j.Position, Name: j.Name, Place: j.Place, Steps: st})
	}
	out := make([]PipelineView, 0, len(pipes))
	for _, p := range pipes {
		js := byPipe[p.ID]
		if js == nil {
			js = []JobView{}
		}
		w := byWorktree[p.WorktreeID]
		out = append(out, PipelineView{ID: p.ID, WorktreeID: p.WorktreeID, WorktreeKind: w.Kind, WorktreeName: w.Name,
			WorktreeLabel: worktreeLabel(w), Generation: p.Generation, Sha: p.Sha, CreatedAt: p.CreatedAt, Jobs: js})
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

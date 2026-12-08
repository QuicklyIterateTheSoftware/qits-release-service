package checkout

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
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
	ID         int64      `json:"id"`
	WorktreeID int64      `json:"worktreeId"`
	Generation int64      `json:"generation"`
	Position   int32      `json:"position"`
	Phase      string     `json:"phase"`
	Step       string     `json:"step"`
	Owner      string     `json:"owner"`
	Sha        string     `json:"sha"`
	State      string     `json:"state"`
	Attempt    int32      `json:"attempt"`
	LeaseID    *string    `json:"leaseId"`
	ExitCode   *int32     `json:"exitCode"`
	OOMKilled  *bool      `json:"oomKilled"`
	Detail     *string    `json:"detail"`
	CreatedAt  time.Time  `json:"createdAt"`
	StartedAt  *time.Time `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt"`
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
			Phase: r.Phase, Step: r.Step, Owner: r.Owner, Sha: r.Sha, State: r.State, Attempt: r.Attempt, LeaseID: r.LeaseID,
			ExitCode: r.ExitCode, OOMKilled: r.OomKilled, Detail: r.Detail, CreatedAt: r.CreatedAt, StartedAt: r.StartedAt,
			FinishedAt: r.FinishedAt})
	}
	return steps, nil
}

package checkout

import (
	"context"

	"qits.wohlben.eu/qits-release-service/internal/store"
)

// VolumeWindow is s.volumeWindow, for the tests.
func VolumeWindow(s *Service, ctx context.Context, r store.ReleaseRequest, w store.ReleaseWorktree, run store.ReleaseStepRun) (string, error) {
	return s.volumeWindow(ctx, r, w, run)
}

// StagedOf is s.stagedOf, for the tests.
func StagedOf(s *Service, ctx context.Context, w store.ReleaseWorktree, run store.ReleaseStepRun) (string, error) {
	return s.stagedOf(ctx, w, run)
}

// PublishOutcome is s.publishOutcome, for the tests.
func PublishOutcome(s *Service, ctx context.Context, w store.ReleaseWorktree) (string, string, error) {
	out, err := s.publishOutcome(ctx, w)
	return out.State, out.Detail, err
}

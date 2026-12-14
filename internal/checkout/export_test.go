package checkout

import (
	"context"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/publish"

	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// VolumeWindow is s.volumeWindow, for the tests.
func VolumeWindow(s *Service, ctx context.Context, r store.ReleaseRequest, w store.ReleaseWorktree, run store.ReleaseStepRun) (string, error) {
	return s.volumeWindow(ctx, r, w, run)
}

// StagedOf is s.stagedOf, for the tests.
func StagedOf(s *Service, ctx context.Context, w store.ReleaseWorktree, run store.ReleaseStepRun) (string, error) {
	return s.stagedOf(ctx, w, run)
}

// EarlierPublishes is s.earlierPublishes, for the tests.
func EarlierPublishes(s *Service, ctx context.Context, w store.ReleaseWorktree, run store.ReleaseStepRun) (publish.Earlier, error) {
	return s.earlierPublishes(ctx, w, run)
}

// PublishOutcome is s.publishOutcome, for the tests.
func PublishOutcome(s *Service, ctx context.Context, w store.ReleaseWorktree) (string, string, error) {
	out, err := s.publishOutcome(ctx, w)
	return out.State, out.Detail, err
}

// TokenLife is s.tokenLife, for the tests.
func TokenLife(s *Service, step dsl.PlanStep) time.Duration { return s.tokenLife(step) }

// Pipeline is the pipeline runner in front of s's System, for the tests;
// nil without one.
func Pipeline(s *Service) interface {
	StartStep(context.Context, system.StepLease) (system.Lease, error)
	FindStep(context.Context, string) (system.Lease, bool, error)
	Step(context.Context, string) (system.Lease, bool, error)
	EndStep(context.Context, string, string) error
	LogPage(context.Context, string, string) (system.LogPage, error)
} {
	if s.pipe == nil {
		return nil
	}
	return s.pipe
}

// Barriers and EndRequest are the pipeline runner's, for the tests.
func Barriers(s *Service, ctx context.Context) error { return s.pipe.barriers(ctx) }

func EndRequest(s *Service, ctx context.Context, requestID string) error {
	return s.pipe.endRequest(ctx, requestID)
}

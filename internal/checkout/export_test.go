package checkout

import (
	"context"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/publish"

	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/testcount"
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

// PublishOutcome is s.publishOutcomeWith for a manifest of m's artifacts
// (one go artifact when none), for the tests.
func PublishOutcome(s *Service, ctx context.Context, w store.ReleaseWorktree, m ...publish.Manifest) (string, string, []publish.Published, error) {
	man := publish.Manifest{Version: "1.0.0", GoVersion: "v1.0.0", Artifacts: []publish.Artifact{{ID: "a1", Type: publish.TypeGo, Name: "qits-x"}}}
	if len(m) > 0 {
		man = m[0]
	}
	out, err := s.publishOutcomeWith(ctx, w, man)
	return out.State, out.Detail, out.Published, err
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

// VolumePatience is volumePatience, for the tests.
const VolumePatience = volumePatience

// RefusedQuick, RefusedPause and VolumeRefusal are refusedQuick, refusedPause
// and volumeRefusal, for the tests.
const (
	RefusedQuick = refusedQuick
	RefusedPause = refusedPause
)

func VolumeRefusal(words string) bool { return volumeRefusal(words) }

// MoveAnew holds request id's volume anew, as a move to another node does
// (s.moveAnew), for the tests.
func MoveAnew(s *Service, ctx context.Context, id string) error {
	v, err := s.queries().GetVolume(ctx, id)
	if err != nil {
		return err
	}
	return s.moveAnew(ctx, v, "moved by the test")
}

// InQueue is inQueue, for the tests.
var InQueue = inQueue

// ForgetManifests empties s's kept bound manifests, for the tests.
func ForgetManifests(s *Service) {
	s.mu.Lock()
	s.manifests = nil
	s.mu.Unlock()
}

// Manifest is s.manifest, for the tests.
func Manifest(s *Service, ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) (publish.Manifest, []publish.Blocked, []string, error) {
	return s.manifest(ctx, r, rel)
}

// PlanJobs adds the jobs of w's newest move to its fold's pipeline, as
// planned does (foldOf, planJobs), for the tests.
func PlanJobs(ctx context.Context, q *store.Queries, w store.ReleaseWorktree, r store.ReleaseRequest, steps []dsl.PlanStep, at time.Time) ([]int64, error) {
	fold, err := foldOf(ctx, q, w, r)
	if err != nil {
		return nil, err
	}
	return planJobs(ctx, q, w, fold, steps, at)
}

// SharedHold is s.sharedHold, for the tests.
func SharedHold(s *Service, ctx context.Context, w store.ReleaseWorktree) (string, error) {
	return s.sharedHold(ctx, w)
}

// MoveRedo is moveCost's redo, for the tests.
func (s *Service) MoveRedo(ctx context.Context, requestID string) (time.Duration, error) {
	c, err := s.moveCost(ctx, requestID)
	return c.redo, err
}

// MoveKept is moveCost's kept, for the tests.
func MoveKept(s *Service, ctx context.Context, requestID string) (string, error) {
	c, err := s.moveCost(ctx, requestID)
	return c.kept, err
}

// NodeFull is nodeFull, for the tests.
const NodeFull = nodeFull

// Volumes is the phase of a pass that asks for the volumes.
func Volumes(s *Service, ctx context.Context) error { return s.volumes(ctx) }

// OrphanAge is orphanAge.
const OrphanAge = orphanAge

// Downloads is downloads, for the tests.
var Downloads = downloads

// ImageBuildOwnerRef is imageBuildOwnerRef, for the tests.
var ImageBuildOwnerRef = imageBuildOwnerRef

// CounterOfTests reads the running steps' logs for their tests at every call, as
// RunTestCounts of one process does, for the tests.
func CounterOfTests(s *Service) func(context.Context) error {
	reads := map[int64]*testRead{}
	return func(ctx context.Context) error { return s.testCounts(ctx, reads) }
}

// ExpectedTests is s.expectedTests and SaveTests s.saveTests, for the tests.
func ExpectedTests(s *Service, ctx context.Context, run store.ReleaseStepRun) (*int64, error) {
	return s.expectedTests(ctx, run)
}
func SaveTests(s *Service, ctx context.Context, run store.ReleaseStepRun, t testcount.Tally) error {
	return s.saveTests(ctx, run, t)
}

// SaveStep stores run as every change of a step is stored, and announces it.
func SaveStep(s *Service, ctx context.Context, run store.ReleaseStepRun) error {
	return s.saveStep(ctx, run)
}

// StepEvent is stepEvent, for the tests.
func StepEvent(s *Service, ctx context.Context, run store.ReleaseStepRun) events.StepChanged {
	return s.stepEvent(ctx, run)
}

// StepIsTold is stepIsTold, for the tests.
func StepIsTold(run store.ReleaseStepRun) bool { return stepIsTold(run) }

// ToldPhases are toldPhases, for the tests.
var ToldPhases = toldPhases

// OnPassed has fn told of every pass Run makes: whether it held the lock, and
// whether Run waits now, no kick pending. To be called before Run.
func OnPassed(s *Service, fn func(ran, idle bool)) {
	s.passed = func(ran bool) { fn(ran, ran && len(s.kicks()) == 0) }
}

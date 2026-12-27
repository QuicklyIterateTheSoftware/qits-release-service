package checkout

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
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/pglock"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// A person's cancel and rerun of one step (qits-3953), the parity of the
// removed `qits ci cancel` and `qits ci retry`.

// FailCancelled: a person cancelled the step.
const FailCancelled = "CANCELLED"

// ErrNotCancellable refuses to cancel a step that ended, or one that may
// have pushed part of its output.
var ErrNotCancellable = errors.New("the step cannot be cancelled")

// ErrBusy: the checkout pass held its lock for longer than a cancel waits.
var ErrBusy = errors.New("the checkout is busy; ask again")

// ErrNotStopped: the step's command or lease could not be ended now.
var ErrNotStopped = errors.New("the step's command could not be stopped now")

// cancelWait is how long a cancel waits for the checkout pass to let go.
var cancelWait = 15 * time.Second

// liveStates are the states of a step that has not ended.
var liveStates = []string{apigen.ReleaseStepStateQueued.String(), apigen.ReleaseStepStateStarting.String(), apigen.ReleaseStepStateLeased.String(), apigen.ReleaseStepStateRunning.String(), apigen.ReleaseStepStateEnding.String()}

// Cancel stops a live step of a request: its command or lease ends, and
// the step fails with FailCancelled, as any failed step does: the rest of
// its move is skipped and its worktree fails, so a fold's build turns red.
// It runs under the checkout pass's lock, so no pass follows the step at
// the same time. A step that ended, one whose verdict is being read
// (ENDING), and a publish step (it may have pushed part of its output) are
// refused with ErrNotCancellable. A step that lost a process for its memory
// teaches that its limit was too small.
func (s *Service) Cancel(ctx context.Context, requestID string, stepRunID int64, by, reason string) (store.ReleaseStepRun, error) {
	unlock, err := s.passLock(ctx)
	if err != nil {
		return store.ReleaseStepRun{}, err
	}
	defer unlock()
	q := s.queries()
	run, err := q.GetStepRun(ctx, stepRunID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && run.RequestID != requestID {
		return store.ReleaseStepRun{}, ErrNoStep
	}
	if err != nil {
		return store.ReleaseStepRun{}, err
	}
	switch {
	case !slices.Contains(liveStates, run.State):
		return run, fmt.Errorf("%w: it ended already (%s)", ErrNotCancellable, run.State)
	case run.State == apigen.ReleaseStepStateEnding.String():
		return run, fmt.Errorf("%w: it exited and its verdict is being read", ErrNotCancellable)
	case publishes(run):
		return run, fmt.Errorf("%w: %s/%s may have pushed part of its output; it is left to finish", ErrNotCancellable, run.Phase, run.Step)
	}
	why := "Cancelled by " + by
	if reason = strings.TrimRight(strings.TrimSpace(reason), "."); reason != "" {
		why += ": " + reason
	}
	keep := func() error { return nil }
	teach := func() {}
	if ref := run.LeaseID; ref != nil || run.OwnerRef != nil {
		if ref == nil {
			ref = run.OwnerRef
		}
		// A cancelled step keeps its log too (qits-4008): read before the
		// command ends, as ending it may take the log with it. A read
		// that fails keeps what it read and never holds the cancel.
		read, err := s.readLog(ctx, *ref)
		if err != nil && !errors.Is(err, system.ErrNoLog) {
			s.log().Warn("a cancelled step's log could not be read whole", "step run", run.ID, "error", err)
		}
		keep = func() error {
			s.keepTests(ctx, run, read)
			return s.keepLog(ctx, run.ID, *ref, read.Whole, err)
		}
		if s.pipe != nil && stepOwnerRef.MatchString(*ref) && s.seekable(*ref) && (strings.Contains(read.Whole, OOMKillMarker) || brokenByKill(run)) {
			// It lost a process for its memory (qits-5462): a person who
			// cancels it is often first to see it, and its next run asks more.
			teach = func() {
				r, err := q.GetRequest(ctx, run.RequestID)
				if err == nil {
					err = s.learn(ctx, r, run, read.Whole, true, false)
				}
				if err != nil {
					s.log().Warn("the memory of a cancelled step was not recorded", "step run", run.ID, "error", err)
				}
			}
		}
		if err := s.System.EndStep(ctx, *ref, "cancelled by "+by); err != nil {
			// The command may still run: the step is not marked, so the
			// pass keeps following it.
			return run, fmt.Errorf("%w: %v", ErrNotStopped, err)
		}
	}
	w, err := q.GetWorktree(ctx, run.WorktreeID)
	if err != nil {
		return run, err
	}
	// Stored before the step reads as ended: a reader of an ended step finds
	// its log (StepLog).
	if err := keep(); err != nil {
		return run, err
	}
	if err := s.fail(ctx, &w, run, FailCancelled, why+"."); err != nil {
		return run, err
	}
	teach()
	s.log().Info("a step was cancelled", "request", run.RequestID, "step", run.ID, "name", run.Phase+"/"+run.Step, "by", by)
	s.Kick()
	return q.GetStepRun(ctx, run.ID)
}

// publishes says whether run pushes or publishes something: the publish
// phase, and an automation's publish step.
func publishes(run store.ReleaseStepRun) bool {
	if run.Phase == string(dsl.Publish) {
		return true
	}
	_, publish := automations.KindOfStep(run.Step)
	return run.Phase == string(dsl.Automation) && publish
}

// passLock takes the checkout pass's lock, waiting up to cancelWait while
// a pass holds it.
func (s *Service) passLock(ctx context.Context) (func(), error) {
	deadline := time.Now().Add(cancelWait)
	for {
		unlock, ok, err := pglock.For(s.DB).Try(ctx, "checkout-pass")
		if err != nil {
			return nil, err
		}
		if ok {
			return unlock, nil
		}
		if time.Now().After(deadline) {
			return nil, ErrBusy
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// ErrNotRerunnableStep refuses to run a step's pipeline again.
var ErrNotRerunnableStep = errors.New("the step's pipeline cannot run again now")

// StepRun reads one step run of a request.
func (s *Service) StepRun(ctx context.Context, requestID string, stepRunID int64) (store.ReleaseStepRun, store.ReleaseWorktree, error) {
	q := s.queries()
	run, err := q.GetStepRun(ctx, stepRunID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && run.RequestID != requestID {
		return run, store.ReleaseWorktree{}, ErrNoStep
	}
	if err != nil {
		return run, store.ReleaseWorktree{}, err
	}
	w, err := q.GetWorktree(ctx, run.WorktreeID)
	return run, w, err
}

// RerunSource runs a source worktree's pipeline again at the same commit:
// it moves once more, and every dependency step whose key files did not
// change is skipped. Its pipeline must have ended (READY or FAILED).
func (s *Service) RerunSource(ctx context.Context, w store.ReleaseWorktree) error {
	if w.Kind != apigen.ReleaseWorktreeKindSource.String() {
		return fmt.Errorf("%w: %s is no source worktree", ErrNotRerunnableStep, w.Name)
	}
	if w.State != Ready && w.State != Failed {
		return fmt.Errorf("%w: its pipeline is %s", ErrNotRerunnableStep, w.State)
	}
	moved, err := s.queries().MoveWorktree(ctx, store.MoveWorktreeParams{ID: w.ID, WantedSha: w.WantedSha, UpdatedAt: s.now()})
	if err != nil {
		return err
	}
	s.worktreeChanged(ctx, moved)
	s.Kick()
	return nil
}

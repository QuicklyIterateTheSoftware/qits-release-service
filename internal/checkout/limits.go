package checkout

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// The limits of a step run (qits-3377). The pass judges both from the times
// it stored, never from a timer in memory, so a restart keeps them.
const (
	// DefaultStartTimeout is how long a lease may stay GRANTED (held on a
	// target, not started) before it is ended and asked for again
	// (QITS_RELEASE_STEP_START_TIMEOUT). A QUEUED lease waits for a target
	// with room, its release memory too: that wait has no limit.
	DefaultStartTimeout = 900 * time.Second
	// MaxStartRetries is how often a step whose lease never started is
	// asked for again before it fails.
	MaxStartRetries = 2
	// runGrace is how much longer than its timeout a step may run before
	// its lease is ended: the start of its container and the pass interval.
	runGrace = time.Minute
)

// DefaultIdleCap is how long a request's container may idle at the memory
// floor (QITS_RELEASE_CONTAINER_IDLE_CAP, qits-4250): at a gate, an
// upstream wait, between steps, between the build and the release. It
// then ends, and the request gets a new one when it can run. Measured
// 2026-12-16 to 12-20, such waits took 4 to 17 minutes at the median and up
// to 12.3 hours; a kept container holds its node's request place.
const DefaultIdleCap = 60 * time.Minute

func (s *Service) idleCap() time.Duration {
	if s.IdleCap > 0 {
		return s.IdleCap
	}
	return DefaultIdleCap
}

func (s *Service) startTimeout() time.Duration {
	if s.StartTimeout > 0 {
		return s.StartTimeout
	}
	return DefaultStartTimeout
}

// runLimit is how long run may run: its timeout, stored when its lease was
// asked for. A run from before that column reads it from its plan; 0 when
// the plan cannot be read now (the next pass tries again).
func (s *Service) runLimit(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun) time.Duration {
	if run.TimeoutSeconds != nil {
		return time.Duration(*run.TimeoutSeconds) * time.Second
	}
	step, err := s.stepOf(ctx, r, run)
	if err != nil {
		return 0
	}
	return time.Duration(step.TimeoutSeconds) * time.Second
}

// neverStarted ends a lease that was granted and did not start within the
// start limit. The step is asked for again as a new attempt, at most
// MaxStartRetries times; then it fails. requeued says it runs again.
func (s *Service) neverStarted(ctx context.Context, w *store.ReleaseWorktree, run store.ReleaseStepRun, l system.Lease) (requeued bool, err error) {
	target := l.TargetID
	if target == "" && run.TargetID != nil {
		target = *run.TargetID
	}
	why := "its lease was granted and never started on " + target
	s.end(ctx, l.ID, why)
	if run.StartTimeouts >= MaxStartRetries {
		return false, s.fail(ctx, w, run, FailNotStarted, fmt.Sprintf("%s (%d times, %s each)", why, run.StartTimeouts+1, s.startTimeout()))
	}
	run.StartTimeouts++
	run.Detail = ptr(clip(fmt.Sprintf("Attempt %d: %s within %s; it is asked for again.", run.Attempt, why, s.startTimeout())))
	return true, s.again(ctx, run)
}

// tokenTooShort says whether run's step token ends before its step could
// start and run to its limit: less than the start limit, the run limit and
// the grace are left. A step without a token never is.
func (s *Service) tokenTooShort(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun) bool {
	if run.TokenExpiresAt == nil {
		return false
	}
	need := s.startTimeout() + s.runLimit(ctx, r, run) + runGrace
	if need > ReadCredentialMaxLife-tokenQueue {
		// A token can never cover more than its kind's longest life: a
		// repo-read token's 2 hours would be renewed forever otherwise. It
		// is renewed once its queue allowance is spent.
		if step, err := s.stepOf(ctx, r, run); err == nil {
			need = min(need, s.tokenLife(step)-tokenQueue)
		}
	}
	return run.TokenExpiresAt.Sub(s.now()) < need
}

// renew ends a lease whose step token has too little life left, and asks
// for the step again: the next ask commissions a new token, and the revoke
// deletes the old one. It is no failure and counts against no attempts;
// only time bounds it, since a wait for memory is normal.
func (s *Service) renew(ctx context.Context, run store.ReleaseStepRun, l system.Lease) (requeued bool, err error) {
	s.end(ctx, l.ID, ReasonToken)
	run.TokenRenewals++
	run.Detail = ptr(clip(fmt.Sprintf("Attempt %d waited until its step token had too little life left; it is asked for again with a new token.", run.Attempt)))
	return true, s.again(ctx, run)
}

// overran ends the lease of a step that ran longer than its limit, and
// fails the step.
func (s *Service) overran(ctx context.Context, w *store.ReleaseWorktree, run store.ReleaseStepRun, l system.Lease, limit time.Duration) error {
	why := fmt.Sprintf("it ran longer than its limit of %d s", int64(limit/time.Second))
	// Its log so far, read while the container is still there.
	tail := ""
	read, readErr := s.readLog(ctx, l.ID)
	if err := s.keepLog(ctx, run, l.ID, read.Whole, readErr); err != nil {
		return err
	}
	s.keepTests(ctx, run, read)
	if readErr == nil && read.Kept != "" {
		if err := s.queries().SetStepLogTail(ctx, store.SetStepLogTailParams{ID: run.ID, LogTail: ptr(read.Kept)}); err != nil {
			return err
		}
		log := read.Tail
		if read.Whole != "" {
			log = read.Whole
		}
		note, sum := failureNote(log, read.GoErrors)
		tail = note
		if err := s.saveFailures(ctx, run.ID, sum); err != nil {
			return err
		}
	}
	s.end(ctx, l.ID, why)
	return s.fail(ctx, w, run, FailTimeout, why+"; its lease was ended"+tail)
}

// end ends a lease. A failure is logged only: the step's state never
// depends on it, and a later pass ends it.
func (s *Service) end(ctx context.Context, id, reason string) {
	if err := s.System.EndStep(ctx, id, reason); err != nil {
		s.log().Info("a step's lease could not be ended; a later pass ends it", "lease", id, "error", err)
	}
}

// stepOwnerRef is the owner ref of a step lease: step-<run id>-<attempt>.
var stepOwnerRef = regexp.MustCompile(`^step-([0-9]{1,18})-([0-9]{1,9})$`)

package checkout

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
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
	// maxSweepEnds is the most leftover leases one pass ends.
	maxSweepEnds = 20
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
// depends on it, and the sweep ends the lease on a later pass.
func (s *Service) end(ctx context.Context, id, reason string) {
	if err := s.System.EndStep(ctx, id, reason); err != nil {
		s.log().Info("a step's lease could not be ended; a later pass ends it", "lease", id, "error", err)
	}
}

// stepOwnerRef is the owner ref of a step lease: step-<run id>-<attempt>.
var stepOwnerRef = regexp.MustCompile(`^step-([0-9]{1,18})-([0-9]{1,9})$`)

// sweep ends this service's leases that are not ENDED and that no live
// step holds: one a pass could not end, one left by a crash, and those
// left before qits-3377. qits-system keeps every lease that is not ENDED in
// what it sends the target's runner, spec and all; many of them made that
// message too big for the runner, which then started nothing.
//
// qits-system lists only the caller's own leases. Of those, the sweep ends
// only a RELEASE lease whose owner ref names a step run of this database
// and whose work key is that run's request's: never one it did not make.
// At most maxSweepEnds a pass; a list qits-system does not answer is left
// to the next pass.
func (s *Service) sweep(ctx context.Context) error {
	list, err := s.System.OwnLeases(ctx)
	if err != nil {
		s.logTransient(transientOwnLeases,
			"this service's leases could not be listed; the next pass sweeps them",
			"this service's leases have not been listable from qits-system; check qits-system health",
			"error", err)
		return nil
	}
	s.transient.ok(transientOwnLeases)
	q := s.queries()
	live, err := q.ListLiveSteps(ctx)
	if err != nil {
		return err
	}
	held := map[string]bool{}
	for _, run := range live {
		if run.LeaseID != nil {
			held["id:"+*run.LeaseID] = true
		}
		if run.OwnerRef != nil {
			held["ref:"+*run.OwnerRef] = true
		}
	}
	ended := 0
	stillFailing := map[string]bool{}
	for _, l := range list {
		if ended >= maxSweepEnds {
			break
		}
		if l.State == system.Ending || l.State == system.Ended || held["id:"+l.ID] || held["ref:"+l.OwnerRef] {
			continue
		}
		mine, err := s.made(ctx, l)
		if err != nil {
			return err
		}
		if !mine {
			continue
		}
		if err := s.System.EndStep(ctx, l.ID, ReasonOrphan); err != nil {
			key := transientLeftover + l.ID
			stillFailing[key] = true
			s.logTransient(key,
				"a leftover lease could not be ended; the next pass tries again",
				"a leftover lease could not be ended at qits-system; check qits-system and the target runner",
				"lease", l.ID, "error", err)
			continue
		}
		s.transient.ok(transientLeftover + l.ID)
		s.log().Info("a leftover lease was ended", "lease", l.ID, "ownerRef", l.OwnerRef, "state", l.State)
		ended++
	}
	if ended < maxSweepEnds {
		s.transient.prunePrefix(transientLeftover, stillFailing)
	}
	return nil
}

// made says whether l is a step lease this service made: a RELEASE lease
// whose owner ref names a step run here, on that run's request's volume.
func (s *Service) made(ctx context.Context, l system.Lease) (bool, error) {
	m := stepOwnerRef.FindStringSubmatch(l.OwnerRef)
	if m == nil || l.SlotType != "" && l.SlotType != slotRelease {
		return false, nil
	}
	id, _ := strconv.ParseInt(m[1], 10, 64)
	q := s.queries()
	run, err := q.GetStepRun(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	v, err := q.GetVolume(ctx, run.RequestID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return v.WorkKey == l.WorkKey, nil
}

// slotRelease is the slot type of every lease this service asks for.
const slotRelease = "RELEASE"

// endVolumeLeases ends every lease of this service on the work key that is
// not ENDED or ENDING, before the volume goes: none of the request's steps
// is live any more. Every one, whatever its owner ref and state
// (qits-3998): a step's, the request container's (<work key>-c<n>), an
// image build's, an EXITED or FAILED one too. qits-system refuses to purge
// a volume any lease still uses, and a request withdrawn with its
// container's lease EXITED kept its volume, and its node's place, for good
// (qlana-rr-50). With the pipeline they are read and ended at qits-system
// itself, not through the pipeline, which lists only the image builds and
// ends only its commands. ok is false when qits-system could not be asked
// or did not end one; the volume waits for the next try.
func (s *Service) endVolumeLeases(ctx context.Context, workKey string) (ok bool) {
	sys := s.System
	if s.pipe != nil {
		sys = s.pipe.System
	}
	list, err := sys.OwnLeases(ctx)
	if err != nil {
		s.log().Warn("the leases of a volume could not be listed", "workKey", workKey, "error", err)
		return false
	}
	ok = true
	for _, l := range list {
		if workKey == "" || l.WorkKey != workKey || l.State == system.Ending || l.State == system.Ended {
			continue
		}
		if err := sys.EndStep(ctx, l.ID, ReasonSuperseded); err != nil {
			s.log().Warn("a lease of a volume that goes could not be ended", "lease", l.ID, "error", err)
			ok = false
		}
	}
	return ok
}

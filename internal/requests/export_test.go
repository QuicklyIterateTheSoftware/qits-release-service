package requests

import (
	"context"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/store"
)

// ErrMoved is errMoved, for the race tests.
var ErrMoved = errMoved

// PlanRelease plans the release of request id's fold, without driving it.
func (s *Service) PlanRelease(ctx context.Context, id string) error {
	r, err := s.queries().GetRequest(ctx, id)
	if err != nil {
		return err
	}
	return s.planRelease(ctx, r)
}

// Drive drives a release under its lock, as a pass does.
func (s *Service) Drive(ctx context.Context, requestID, fold string) error {
	return s.drive(ctx, requestID, fold)
}

// Advance moves a release as read, with no lock: a stale driver.
func (s *Service) Advance(ctx context.Context, rel store.ReleaseRelease) error {
	return s.advance(ctx, rel)
}

// FailRelease fails a release as read.
func (s *Service) FailRelease(ctx context.Context, rel store.ReleaseRelease, why string) error {
	return s.failRelease(ctx, rel, halt{why, true, FailureGate})
}

// ReadyNow is the hand-over at READY.
func (s *Service) ReadyNow(ctx context.Context) { passAtReady{s}.Ready(ctx, View{}) }

// MoveState moves request id from the state from to to, as the release does.
func (s *Service) MoveState(ctx context.Context, id, from, to string) error {
	r, err := s.queries().GetRequest(ctx, id)
	if err != nil {
		return err
	}
	before, after := r, r
	before.State, after.State = from, to
	var box outbox
	if err := s.moveState(ctx, s.queries(), before, after, &box); err != nil {
		return err
	}
	box.send(ctx)
	return nil
}

// SetLockWait sets how long a rerun waits for a pass; it answers the old.
func SetLockWait(d time.Duration) time.Duration {
	old := lockWait
	lockWait = d
	return old
}

// NoEmptyFoldGrace lets a test find a fresh request's fold empty
// (qits-3995); the answer restores the grace.
func NoEmptyFoldGrace() func() {
	was := emptyFoldGrace
	emptyFoldGrace = 0
	return func() { emptyFoldGrace = was }
}

// AfterOpen runs f once Open committed and folded the request it placed the
// branch on, before it answers: where an automations pass can read a request
// an ask opened (qits-3995).
func (s *Service) AfterOpen(f func(ctx context.Context, requestID string)) { s.opened = f }

// SetPatchTime sets how long one read of the changed coverage reads patches;
// it answers the old.
func SetPatchTime(d time.Duration) time.Duration {
	old := patchTime
	patchTime = d
	return old
}

// SetContractTime sets how long one read of the contract changes reads files;
// it answers the old.
func SetContractTime(d time.Duration) time.Duration {
	old := contractTime
	contractTime = d
	return old
}

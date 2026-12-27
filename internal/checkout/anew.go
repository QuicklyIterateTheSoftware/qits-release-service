package checkout

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// notReadyWait starts the detail of a command the target refuses for now
// (target.ErrNotReady: its container's step daemon is not connected, has not
// taken it, or refused it, as in the preparer while the request's directory
// is not there). follow stores it after "Waiting: ".
const notReadyWait = "the target cannot start the command yet; it waits: "

// startFailedWait starts the detail of a command whose start failed in any
// other way (qits-4386): the target did not answer, or answered that it
// could not start it. It is not a refusal, so no volume is held anew for it
// (refusedLong).
const startFailedWait = "its node did not start the command: "

// volumePatience is how long a preparer command may be refused for its
// request's directory before the request's volume is held anew (holdAnew).
// The runner makes the directory within seconds of the hold; a refusal that
// lasts is one that never ends by waiting.
const volumePatience = 5 * time.Minute

// refusedQuick is how long a command refused for its request's volume is
// tried again on every pass: its node makes the directory within seconds of
// the hold. Past it, it is tried only every refusedPause (qits-4724): each
// try asks for the release memory the preparer gave back since.
const (
	refusedQuick = 30 * time.Second
	refusedPause = 30 * time.Second
)

// anewNote is the volume's detail while it is held anew.
const anewNote = "The preparer could not reach the request's volume; the old volume is purged and a new one is held."

// purgeRetry is how soon a volume that qits-system still ends or purges is
// asked after again (qits-4373). A container ends and a runner purges within
// seconds to a minute. Backed off as a failure is (10 s, doubled each time),
// the ask found the volume gone minutes late, and meanwhile the node the
// request moves to filled up: qlana-rr-101 on 2026-12-22 waited 70 s, then
// 80 s more.
const purgeRetry = 5 * time.Second

// purgeRetryLate is how soon it is asked after once the move is late
// (placeHold).
const purgeRetryLate = 30 * time.Second

// purgedNote is the volume's detail once the old volume's purge is asked for.
const purgedNote = "The old volume is purged; a new one is held once it is gone."

// volumesAnew holds anew the volume of every request whose preparer commands
// the target refused for volumePatience (qits-3956).
//
// A preparer command runs in the request's directory, which qits-system's
// runner binds into the preparer's work volume when it makes the request's
// volume, but only while a preparer runs on its target. A volume made while
// none ran (the preparer replaced with a newer image, as when this service
// was deployed) stays plain, and every preparer command of that request is
// refused for good: qits-system's runner refused it ("the work volume of
// <key> is not held on this target"), and the step daemon does in the same
// words (qits-5443). The step waited for ever, its worktree in CHECKOUT:
// qsyss-rr-47, qaged-rr-24 and qword-rr-18 on 2026-12-15 from 18:53Z, after
// qits-release 2026.1215.180054 replaced the preparers. Waiting never ends
// that; a new volume, made while the preparer runs, does.
//
// The preparer's step daemon refuses in the same words while the directory is
// missing (qits-5443).
//
// It is read from the store alone (the step's state, its detail and when it
// was first refused, volume_refused_at), so any replica, and a process that just started, finds it.
func (s *Service) volumesAnew(ctx context.Context) error {
	if s.pipe == nil {
		return nil
	}
	live, err := s.queries().ListLiveSteps(ctx)
	if err != nil {
		return err
	}
	at, err := placesOf(ctx, s.queries(), live...)
	if err != nil {
		return err
	}
	byRequest := map[string][]store.ReleaseStepRun{}
	var refused []string
	for _, run := range live {
		byRequest[run.RequestID] = append(byRequest[run.RequestID], run)
		if s.refusedLong(run, at) && !slices.Contains(refused, run.RequestID) {
			refused = append(refused, run.RequestID)
		}
	}
	var failed items
	for _, id := range refused {
		if err := s.holdAnew(ctx, id, byRequest[id], at); err != nil {
			if err := failed.add(ctx, "the volume of request "+id, err); err != nil {
				return err
			}
		}
	}
	return failed.err()
}

// refusedLong says whether run is a preparer command the target refuses for
// its request's volume now, and did volumePatience ago (volume_refused_at).
//
// When it was first refused is kept apart from the detail (qits-4724): the
// detail alternates with the wait for release memory, and each change stores
// the step, so four requests on workstation were refused for good on
// 2026-12-22 and their volumes never held anew. That it is refused now is
// read from the detail: a step refused once that has waited for memory since
// may well have its volume by now.
func (s *Service) refusedLong(run store.ReleaseStepRun, at places) bool {
	return run.State == apigen.ReleaseStepStateLeased.String() && run.StartedAt == nil && at.of(run) == apigen.ReleaseStepPlacePreparer.String() &&
		run.VolumeRefusedAt != nil && volumeRefusal(text(run.Detail)) &&
		s.now().Sub(*run.VolumeRefusedAt) >= volumePatience
}

// volumeRefused is how the step daemon refuses a preparer command of a
// request whose volume the preparer does not hold (daemonproto.VolumeNotHeld).
// target.ErrNotReady is every refusal's error, so only the words tell them
// apart.
var volumeRefused = regexp.MustCompile(`the work volume of \S+ is not held on this target`)

// volumeRefusal says whether words, a refusal's or the detail that carries
// it, are the node's refusal for the request's volume: the only one a new
// volume ends. The runner also holds a command back while its node mirror is
// not routed yet (qits-3986), which a new volume does not bring sooner.
func volumeRefusal(words string) bool { return volumeRefused.MatchString(words) }

// volumeRefusedSince is run's volume_refused_at once its lease waits with detail:
// kept when it is set, however the detail changes, else now when detail is
// the volume's refusal. One whose stored detail says so already was refused
// before the column was (qits-4724): since that detail was stored.
func (s *Service) volumeRefusedSince(run store.ReleaseStepRun, detail *string) *time.Time {
	switch {
	case run.VolumeRefusedAt != nil || !volumeRefusal(text(detail)):
		return run.VolumeRefusedAt
	case volumeRefusal(text(run.Detail)):
		return &run.UpdatedAt
	}
	return ptr(s.now())
}

// refusal is what the pipeline remembers of a command its preparer refused
// for the request's volume.
type refusal struct {
	container string
	// first and last are when it was refused first and last.
	first, last time.Time
	answer      system.Lease
}

// refusedLately answers a command that container refused for its volume a
// moment ago as it was answered then, so it asks for no memory and no start:
// for refusedPause after each try, once it was refused for refusedQuick. The
// caller holds p.mu.
func (p *pipeline) refusedLately(ref, container string) (system.Lease, bool) {
	r, ok := p.refused[ref]
	now := p.s.now()
	if !ok || r.container != container || now.Sub(r.first) < refusedQuick || now.Sub(r.last) >= refusedPause {
		return system.Lease{}, false
	}
	return r.answer, true
}

// refuse remembers that container refused a command for its volume.
func (p *pipeline) refuse(container string, answer system.Lease) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r, ok := p.refused[answer.OwnerRef]
	if !ok || r.container != container {
		r = refusal{container: container, first: p.s.now()}
	}
	r.last, r.answer = p.s.now(), answer
	p.refused[answer.OwnerRef] = r
}

// holdAnew starts holding the request's volume anew: every worktree that is not
// done moves again at its commit, so its steps run again in the new volume,
// and the volume is owed again (hold purges the old one first). A request
// with a step that holds its container keeps its volume: that step uses it.
func (s *Service) holdAnew(ctx context.Context, requestID string, live []store.ReleaseStepRun, at places) error {
	q := s.queries()
	v, err := q.GetVolume(ctx, requestID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if v.State != apigen.ReleaseVolumeStateHeld.String() || holdsContainer(live, at) {
		return nil
	}
	s.log().Warn("the preparer cannot reach a request's volume; it is held anew", "workKey", v.WorkKey, "target", text(v.TargetID))
	return s.moveAnew(ctx, v, anewNote)
}

// moveAnew holds v anew, with note as its detail: every worktree of its
// request that is not done moves again at its commit, so its steps run
// again in the new volume, and every live step of it ends; the volume is
// owed again (hold purges the old one first). A worktree that is done keeps
// what it did: its steps' outputs are its verdict, or outside the volume (a
// publish, a deployment).
func (s *Service) moveAnew(ctx context.Context, v store.ReleaseVolume, note string) error {
	q := s.queries()
	requestID := v.RequestID
	worktrees, err := q.ListWorktrees(ctx, requestID)
	if err != nil {
		return err
	}
	for _, w := range worktrees {
		if w.State == Left || w.State == Ready || w.State == Failed || w.State == Lent || w.WantedSha == nil {
			continue
		}
		moved, err := q.MoveWorktree(ctx, store.MoveWorktreeParams{ID: w.ID, WantedSha: w.WantedSha, UpdatedAt: s.now()})
		if err != nil {
			return err
		}
		s.worktreeChanged(ctx, moved)
		// Its checkout steps too: they never ran, and never will in this volume.
		if err := s.supersede(ctx, moved, true); err != nil {
			return err
		}
	}
	// A done worktree's steps still live (none should) end too: nothing of
	// the request may run while its volume goes.
	for _, w := range worktrees {
		if w.State == Ready || w.State == Failed || w.State == Left || w.State == Lent || w.WantedSha == nil {
			if err := s.supersede(ctx, w, true); err != nil {
				return err
			}
		}
	}
	s.mu.Lock()
	if s.moved == nil {
		s.moved = map[string]bool{}
	}
	s.moved[requestID] = true
	s.mu.Unlock()
	return s.setVolume(ctx, v, apigen.ReleaseVolumeStateCommissioning.String(), ptr(clip(note)), 0, s.now())
}

// purgeOld lets a volume held before go, before it is held anew (holdAnew): a
// COMMISSIONING volume that names one. Its steps end first, and the
// request's container. done says the old volume is gone and the new one
// may be asked for.
func (s *Service) purgeOld(ctx context.Context, v *store.ReleaseVolume) (done bool, err error) {
	if v.VolumeName == nil {
		return true, nil
	}
	live, err := s.queries().ListLiveStepsOfRequest(ctx, v.RequestID)
	if err != nil {
		return false, err
	}
	for _, run := range live {
		// Superseded steps end first (holdAnew): nothing of the request may
		// run while its volume goes. They end within a pass or two: asked
		// again on the next pass.
		if run.State != apigen.ReleaseStepStateQueued.String() {
			detail := "Waiting for the request's steps to end before its volume is held anew."
			return false, s.setVolume(ctx, *v, apigen.ReleaseVolumeStateCommissioning.String(), &detail, v.Attempts, s.now())
		}
	}
	if s.pipe != nil {
		if err := s.pipe.endRequest(ctx, v.RequestID); err != nil {
			detail := clip("The request's container could not be ended before its volume is held anew; it is ended again: " + err.Error())
			return false, s.setVolume(ctx, *v, apigen.ReleaseVolumeStateCommissioning.String(), &detail, v.Attempts+1, s.now().Add(backoff(v.Attempts+1)))
		}
	}
	if !s.endVolumeLeases(ctx, v.WorkKey) {
		detail := "Waiting to end the request's leases before its volume is held anew; they are ended again."
		return false, s.setVolume(ctx, *v, apigen.ReleaseVolumeStateCommissioning.String(), &detail, v.Attempts+1, s.now().Add(backoff(v.Attempts+1)))
	}
	err = s.System.ReleaseVolume(ctx, v.WorkKey)
	if system.InUse(err) {
		// Its container still ends.
		return false, s.waitPurge(ctx, *v, fmt.Sprintf("The old volume %s is still in use; its purge is asked again: %v", *v.VolumeName, err))
	}
	if err != nil {
		detail := clip(fmt.Sprintf("qits-system did not purge the old volume %s yet; it is asked again: %v", *v.VolumeName, err))
		return false, s.setVolume(ctx, *v, apigen.ReleaseVolumeStateCommissioning.String(), &detail, v.Attempts+1, s.now().Add(backoff(v.Attempts+1)))
	}
	v.TargetID, v.VolumeName, v.Attempts = nil, nil, 0
	detail := purgedNote
	if v.MoveTo != nil {
		detail += " It is held on " + *v.MoveTo + "."
	}
	return true, s.setVolume(ctx, *v, apigen.ReleaseVolumeStateCommissioning.String(), &detail, 0, s.now())
}

// waitPurge stores that v waits for its old volume to go, and asks again
// soon: after purgeRetry while its move is young, else backed off up to
// purgeRetryLate.
func (s *Service) waitPurge(ctx context.Context, v store.ReleaseVolume, detail string) error {
	detail = clip(detail)
	if began := moveBegan(v); began != nil {
		again := purgeRetry
		if s.now().Sub(*began) >= placeHold {
			again = purgeRetryLate
		}
		return s.setVolume(ctx, v, apigen.ReleaseVolumeStateCommissioning.String(), &detail, v.Attempts, s.now().Add(again))
	}
	return s.setVolume(ctx, v, apigen.ReleaseVolumeStateCommissioning.String(), &detail, v.Attempts+1, s.now().Add(min(backoff(v.Attempts+1), purgeRetryLate)))
}

// lateMove warns, once, that v's move to a node takes longer than placeHold,
// so its place is no longer kept (keepsPlace): the first time v is due past
// it. Every ask stores the volume, so updated_at is when it was asked last.
func (s *Service) lateMove(v store.ReleaseVolume) {
	began := moveBegan(v)
	if v.MoveTo == nil || began == nil || s.now().Sub(*began) < placeHold || v.UpdatedAt.Sub(*began) >= placeHold {
		return
	}
	s.log().Warn("a move is not done after "+placeHold.String()+"; it gives up its place, and goes on", "workKey", v.WorkKey, "to", *v.MoveTo, "waits", text(v.Detail))
}

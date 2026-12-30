package checkout

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/publish"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// lostCheckEvery is how often each held volume is asked whether internal/nodehome
// lost it with its node (volumesLost). A step whose lease or command is lost
// asks at once (lostVolume).
const lostCheckEvery = 30 * time.Second

// lostNote starts the volume's detail while it is held anew after its node
// went offline.
const lostNote = "The node that held the request's volume went offline; the request moves to another node and runs again from its first step whose output the volume held: "

// volumesLost asks internal/nodehome, every lostCheckEvery, whether it still holds
// each held volume (qits-3962). A node offline past internal/nodehome's grace
// loses its volumes: a hold answers WORK_VOLUME_LOST, and the request is
// held anew (moveAnew). It also clears the requests the last pass moved.
func (s *Service) volumesLost(ctx context.Context) error {
	s.mu.Lock()
	s.moved = nil
	s.mu.Unlock()
	held, err := s.queries().ListHeldVolumes(ctx)
	if err != nil {
		return err
	}
	var failed items
	for _, v := range held {
		if !s.checkDue(v.WorkKey) {
			continue
		}
		if _, err := s.lostVolume(ctx, v); err != nil {
			if err := failed.add(ctx, "volume "+v.WorkKey, err); err != nil {
				return err
			}
		}
	}
	return failed.err()
}

// checkDue says whether workKey's volume is due to be asked again, and
// records the ask (a hold is one).
func (s *Service) checkDue(workKey string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.checked == nil {
		s.checked = map[string]time.Time{}
	}
	if last, ok := s.checked[workKey]; ok && s.now().Sub(last) < lostCheckEvery {
		return false
	}
	s.checked[workKey] = s.now()
	return true
}

// lostVolume asks internal/nodehome whether it still holds v, and holds it anew
// when it does not: lost says so. Another answer (internal/nodehome not reachable
// or not naming the target, the volume being purged) changes nothing; the next ask decides.
func (s *Service) lostVolume(ctx context.Context, v store.ReleaseVolume) (lost bool, err error) {
	if v.State != apigen.ReleaseVolumeStateHeld.String() {
		return false, nil
	}
	// qits-4173: a volume internal/nodehome holds anew goes only on a target that
	// reports what the request requires. A plan not read asks nothing now.
	requires, err := s.requiresOf(ctx, v.RequestID)
	if err != nil {
		return false, nil
	}
	got, err := s.System.HoldVolume(ctx, v.WorkKey, requires)
	if err == nil && elsewhere(v, got) {
		// Moving anew purges the volume, so one answer is not enough: its
		// target was found by a name, and targets that swap names while they
		// are read answer the wrong one, once (qits-4940).
		got, err = s.System.HoldVolume(ctx, v.WorkKey, requires)
	}
	why := ""
	switch {
	case system.Lost(err):
		why = err.Error()
	case err != nil:
		return false, nil
	case elsewhere(v, got):
		// internal/nodehome holds another volume for the key than this one: the
		// one this request filled is gone.
		why = "qits-system holds the work key on " + got.TargetID + " now, not on " + text(v.TargetID)
	default:
		return false, nil
	}
	s.log().Warn("a request's volume was lost with its node; it is held anew", "workKey", v.WorkKey, "target", text(v.TargetID), "why", why)
	return true, s.moveAnew(ctx, v, lostNote+why)
}

// elsewhere says whether got is another volume than the one v filled.
func elsewhere(v store.ReleaseVolume, got system.Volume) bool {
	return v.TargetID != nil && got.TargetID != *v.TargetID || v.VolumeName != nil && got.VolumeName != *v.VolumeName
}

// lostRequest is lostVolume for the request of a step whose lease or
// command was lost, read from the store: a node going away is the likeliest
// reason, and a step that waited for the periodic ask would be counted lost
// up to its last attempt first.
func (s *Service) lostRequest(ctx context.Context, requestID string) (bool, error) {
	v, err := s.queries().GetVolume(ctx, requestID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return s.lostVolume(ctx, v)
}

// wasMoved says whether the request was held anew in this pass: its steps
// were superseded, and what the pass read of them before is stale.
func (s *Service) wasMoved(requestID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.moved[requestID]
}

// heldSince is when the request's volume was last held, nil when it is not
// known (a volume held before qits-3962). A step that only fills the volume
// counts as done only when it succeeded since.
func (s *Service) heldSince(ctx context.Context, requestID string) (*time.Time, error) {
	v, err := s.queries().GetVolume(ctx, requestID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return v.HeldAt, nil
}

// PublishedNote starts the detail of a publish step skipped because it
// published at its commit in an earlier move of its worktree (qits-3962).
const PublishedNote = "Skipped: it published at this commit already, in move %d; what it published is in the registry, not on the volume, so it is not published twice."

// published skips run when it publishes (the release's publish artifacts
// step, an automation's publish step) and succeeded at its commit in an
// earlier move of its worktree: the request was moved to another volume
// (qits-3962), and what it published outlives the volume. The run takes
// that run's record (its summary, or the note that its log went unread),
// which the publish outcome reads.
func (s *Service) published(ctx context.Context, w store.ReleaseWorktree, run store.ReleaseStepRun) (bool, error) {
	_, automationPublish := automations.KindOfStep(run.Step)
	if run.Owner != string(dsl.OwnerPlatform) || !(isPublishArtifacts(run) || run.Phase == string(dsl.Automation) && automationPublish) {
		return false, nil
	}
	last, err := s.queries().LastGoodStepAtSha(ctx, store.LastGoodStepAtShaParams{
		WorktreeID: w.ID, Phase: run.Phase, Step: run.Step, Owner: run.Owner, Sha: run.Sha,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if last.ID == run.ID {
		return false, nil
	}
	if w.AskedGeneration != nil && last.Generation < *w.AskedGeneration {
		// qits-4045: it published for an earlier run. A run asked since
		// (RunAutomation) publishes its own output: replayed, the old summary
		// named the old commit, which the new ask's rules refused
		// (qsyss-rr-65). A release is asked when qits-artifacts lost what it
		// published (PublishAgain, qits-5285).
		return false, nil
	}
	if _, told := publish.ParseSummary(text(last.LogTail)); !told && !automationPublish && strings.HasPrefix(text(last.Detail), LogUnreadNote) {
		// Nothing says what it published (qits-5285): it runs again.
		return false, nil
	}
	if last.LogTail != nil {
		if err := s.queries().SetStepLogTail(ctx, store.SetStepLogTailParams{ID: run.ID, LogTail: last.LogTail}); err != nil {
			return false, err
		}
		run.LogTail = last.LogTail
	}
	detail := fmt.Sprintf(PublishedNote, last.Generation)
	if d := text(last.Detail); strings.HasPrefix(d, LogUnreadNote) {
		// Its log went unread: the outcome reads that from the detail.
		detail = d
	}
	run.ExitCode, run.StartedAt = last.ExitCode, last.StartedAt
	return true, s.finish(ctx, run, apigen.ReleaseStepStateSkipped.String(), detail)
}

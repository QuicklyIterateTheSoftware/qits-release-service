package checkout

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// ReleaseRequestPhaseEnded (qits-5566): one event for the end of a phase, in
// place of the ends of its steps. Nothing stores that it was sent. Its id and
// its content come from the stored steps alone, so sending it again, after a
// restart or by the other replica, is the same event at qits-events, which
// keeps and passes on the first.

// toldPhases are the phases whose end is an event. A failure in any other one
// is told by its step, and an automation's end has its own event.
var toldPhases = []string{string(dsl.Build), string(dsl.Publish)}

const (
	// owedEndsEvery is how often a pass looks for ends that were not sent: the
	// process stopped, or could not read the steps, between a step's end and
	// the event.
	owedEndsEvery = time.Minute
	// owedEndsBack is how far back that look goes.
	owedEndsBack = 15 * time.Minute
)

// toldEnds are the ends this process sent, by event id, so that it does not
// send them again at every look.
type toldEnds struct {
	mu     sync.Mutex
	sent   map[string]time.Time
	looked time.Time
}

// phaseEnd is how the phase of one move ended, given all steps of the move in
// their order: FAILED when one of its steps failed, SUCCEEDED when they are
// all done. ok is false while a step up to the phase's last is live, for a
// phase without steps, and for one that has no such end: superseded, owed, or
// skipped because an earlier phase failed.
func phaseEnd(runs []store.ReleaseStepRun, phase string) (state string, at time.Time, ok bool) {
	last := -1
	for i, run := range runs {
		if run.Phase == phase {
			last = i
		}
	}
	if last < 0 {
		return "", at, false
	}
	failed, incomplete := false, false
	for _, run := range runs[:last+1] {
		if slices.Contains(liveStates, run.State) {
			return "", at, false
		}
		switch run.State {
		case apigen.ReleaseStepStateFailed.String():
			failed = failed || run.Phase == phase
			incomplete = incomplete || run.Phase != phase
		case apigen.ReleaseStepStateSuperseded.String(), apigen.ReleaseStepStateOwed.String():
			incomplete = true
		}
		if run.Phase == phase && run.UpdatedAt.After(at) {
			at = run.UpdatedAt
		}
	}
	switch {
	case failed:
		return apigen.ReleaseStepStateFailed.String(), at, true
	case incomplete:
		return "", at, false
	}
	return apigen.ReleaseStepStateSucceeded.String(), at, true
}

// phasesEnded tells the phases of w's move that ended, if they did and this
// process did not tell them. What it cannot read or send is logged and left
// to the next look (phaseEndsOwed): the steps are stored already.
func (s *Service) phasesEnded(w store.ReleaseWorktree, generation int64) {
	if s.Events == nil {
		return
	}
	// The process may be stopping; the steps' end is stored, so this is sent
	// all the same. Nor does it carry who asked for the cancel that ended the
	// phase: the event must not differ from one sent again.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runs, err := s.queries().ListStepsOfMove(ctx, store.ListStepsOfMoveParams{WorktreeID: w.ID, Generation: generation})
	if err != nil {
		s.log().Warn("whether a phase ended could not be read; a later pass looks again", "worktree", w.ID, "error", err)
		return
	}
	for _, phase := range toldPhases {
		if state, at, ok := phaseEnd(runs, phase); ok {
			s.tellPhaseEnd(ctx, w, generation, phase, state, runs[0].Sha, at)
		}
	}
}

func (s *Service) tellPhaseEnd(ctx context.Context, w store.ReleaseWorktree, generation int64, phase, state, sha string, at time.Time) {
	id := uuid.NewSHA1(uuid.NameSpaceOID, fmt.Appendf(nil, "%s/%s/%d/%d/%s", events.NamePhaseEnded, w.RequestID, w.ID, generation, phase)).String()
	s.ends.mu.Lock()
	_, sent := s.ends.sent[id]
	s.ends.mu.Unlock()
	if sent {
		return
	}
	k := s.requestKeys(ctx, w.RequestID)
	if k.QualifiedID == "" {
		return // it would name no request; a later pass looks again
	}
	if s.Events.PublishAs(ctx, id, events.NamePhaseEnded, at, events.PhaseEnded{
		ReleaseRequestQualifiedID: k.QualifiedID, ProjectID: events.IDWithoutSlug(k.ProjectID, k.ProjectSlug), ProjectSlug: k.ProjectSlug, RepoName: k.RepoName,
		WorktreeID: w.ID, WorktreeKind: w.Kind, Generation: generation, Phase: phase, Sha: sha, State: state, ChangedAt: events.Instant(at),
	}) != nil {
		return
	}
	now := s.now()
	s.ends.mu.Lock()
	defer s.ends.mu.Unlock()
	if s.ends.sent == nil {
		s.ends.sent = map[string]time.Time{}
	}
	for old, when := range s.ends.sent {
		if now.Sub(when) > 2*owedEndsBack {
			delete(s.ends.sent, old)
		}
	}
	s.ends.sent[id] = now
}

// reportEnded tells the end of the build run belongs to: the report step runs
// after a build that failed, and is its last step.
func (s *Service) reportEnded(ctx context.Context, run store.ReleaseStepRun) {
	w, err := s.queries().GetWorktree(ctx, run.WorktreeID)
	if err != nil {
		s.log().Warn("whether a build ended could not be read; a later pass looks again", "worktree", run.WorktreeID, "error", err)
		return
	}
	if w.State == Failed || run.Generation != w.Generation {
		s.phasesEnded(w, run.Generation)
	}
}

// phaseEndsOwed tells the ends of the last minutes that this process did not
// tell, once every owedEndsEvery.
func (s *Service) phaseEndsOwed(ctx context.Context) error {
	now := s.now()
	s.ends.mu.Lock()
	due := s.ends.looked.IsZero() || now.Sub(s.ends.looked) >= owedEndsEvery
	s.ends.mu.Unlock()
	if !due || s.Events == nil {
		return nil
	}
	moves, err := s.queries().ListMovesWithPhasesEnded(ctx, store.ListMovesWithPhasesEndedParams{
		Phases: toldPhases, Since: now.Add(-owedEndsBack), Ended: requests.EndedStates, Settled: []string{Ready, Failed, Lent}})
	if err != nil {
		return err
	}
	for _, w := range moves {
		s.phasesEnded(w, w.Generation)
	}
	s.ends.mu.Lock()
	s.ends.looked = now
	s.ends.mu.Unlock()
	return nil
}

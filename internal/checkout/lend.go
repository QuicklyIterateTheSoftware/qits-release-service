package checkout

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// A release runs in its fold's worktree (qits-4251, owner decision
// 2026-12-21): the fold's directory is lent to the release's worktree and
// moved forward in place to the release commit, so what the fold prepared is
// there. The fold's row is LENT meanwhile and keeps its commit: nothing
// moves it (line) but a new fold before the tag, which takes the directory
// back (takeBack). After the tag no fold can come, so the directory is the
// release's for its publish phase and its reruns.
//
// Nothing of a lent release runs, and no image of it is built, but after its
// `move to the release commit` succeeded in the same move of the worktree
// (movedInPlace): a binary before qits-4251 plans the ordinary checkout
// there, which leaves the fold's build output when the commit is the same.

// errFoldBusy says the directory of a release that left it is not free.
var errFoldBusy = errors.New("the fold's worktree is not free")

// lentRelease says whether w is a release's worktree in its fold's
// directory. One made before qits-4251, or while the fold's could not be
// lent, has a directory of its own and is prepared like any other.
func lentRelease(w store.ReleaseWorktree) bool {
	return w.Kind == apigen.ReleaseWorktreeKindRelease.String() && w.Path == dsl.FoldWorktree
}

// releaseWorktree reads or makes the worktree of rel, in its fold's
// directory where the fold's worktree is done at the release's fold, else in
// one of its own. One that left (Republish) is lent the directory again:
// once the release is tagged, also when the fold's worktree is not done, as a
// binary before qits-4251 leaves it (its volume held anew, say). Nothing
// moves that fold on any more, so it is taken once no step of it runs.
func (s *Service) releaseWorktree(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) (store.ReleaseWorktree, error) {
	w, err := s.queries().GetWorktreeByName(ctx, store.GetWorktreeByNameParams{RequestID: r.ID, Kind: apigen.ReleaseWorktreeKindRelease.String(), Name: rel.Version})
	made := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) || made && !(lentRelease(w) && w.State == Left) {
		return w, err
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return w, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := store.Open(tx)
	fold, err := q.LendFoldWorktree(ctx, store.LendFoldWorktreeParams{RequestID: r.ID, WantedSha: &rel.FoldSha,
		Detail: ptr("Lent to the release " + rel.Version + "."), UpdatedAt: s.now()})
	if errors.Is(err, pgx.ErrNoRows) && made {
		if r.Version == nil || *r.Version != rel.Version {
			return w, errFoldBusy
		}
		fold, err = q.TakeFoldWorktree(ctx, store.TakeFoldWorktreeParams{RequestID: r.ID,
			Detail: ptr("Taken by the release " + rel.Version + ", which is tagged: no fold comes any more."), UpdatedAt: s.now()})
		if errors.Is(err, pgx.ErrNoRows) {
			return w, errFoldBusy
		}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		s.log().Warn("the fold's worktree cannot be lent to its release, which gets one of its own", "request", r.QualifiedID, "version", rel.Version)
		return s.worktree(ctx, r.ID, apigen.ReleaseWorktreeKindRelease.String(), rel.Version, dsl.ReleaseWorktree(rel.Version), r.FoldBranch)
	}
	if err != nil {
		return w, err
	}
	if !made {
		if w, err = q.InsertWorktree(ctx, store.InsertWorktreeParams{RequestID: r.ID, Kind: apigen.ReleaseWorktreeKindRelease.String(), Name: rel.Version,
			Path: dsl.FoldWorktree, Branch: r.FoldBranch, UpdatedAt: s.now()}); err != nil {
			return w, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return w, err
	}
	s.worktreeChanged(ctx, fold)
	// A taken fold's queued steps never run.
	return w, s.supersede(ctx, fold, true)
}

// movedInPlace says whether the steps of w, and its images, may start: w is
// no lent release, or its directory was moved to the release commit in its
// newest move. Else w is planned again, with that step.
func (s *Service) movedInPlace(ctx context.Context, w *store.ReleaseWorktree) (bool, error) {
	if !lentRelease(*w) {
		return true, nil
	}
	runs, err := s.queries().ListStepsOfMove(ctx, store.ListStepsOfMoveParams{WorktreeID: w.ID, Generation: w.Generation})
	if err != nil {
		return false, err
	}
	for _, run := range runs {
		if run.State == apigen.ReleaseStepStateSucceeded.String() && isReleaseMove(run) {
			return true, nil
		}
	}
	return false, s.replan(ctx, w, "its plan did not move the fold's directory to the release commit")
}

// isReleaseMove says whether run is a lent release's checkout.
func isReleaseMove(run store.ReleaseStepRun) bool {
	return run.Step == dsl.ReleaseMoveStepName && dsl.IsCheckout(run.Phase, run.Step, run.Owner)
}

// takeBack ends the release worktrees that hold the directory of a LENT
// fold worktree, before it moves: their steps are superseded.
func (s *Service) takeBack(ctx context.Context, fold store.ReleaseWorktree) error {
	all, err := s.queries().ListWorktrees(ctx, fold.RequestID)
	if err != nil {
		return err
	}
	for _, w := range all {
		if lentRelease(w) && w.State != Left {
			if err := s.leave(ctx, w, "its fold's worktree moves again before the tag"); err != nil {
				return err
			}
		}
	}
	return nil
}

// sharedHold says why no step of w starts now, "" when one may: another
// worktree of its directory (a fold's and its release's) has a step that
// did not end yet.
func (s *Service) sharedHold(ctx context.Context, w store.ReleaseWorktree) (string, error) {
	if w.Path != dsl.FoldWorktree {
		return "", nil
	}
	all, err := s.queries().ListWorktrees(ctx, w.RequestID)
	if err != nil {
		return "", err
	}
	for _, o := range all {
		if o.ID == w.ID || o.Path != w.Path {
			continue
		}
		live, err := s.queries().ListLiveStepsOfWorktree(ctx, o.ID)
		if err != nil {
			return "", err
		}
		for _, run := range live {
			if run.State != apigen.ReleaseStepStateQueued.String() {
				return clip(fmt.Sprintf("Waits for %s/%s of %s to end: both run in the fold's worktree.", run.Phase, run.Step, o.Name)), nil
			}
		}
	}
	return "", nil
}

// releaseMove is ReleaseMoveStep of a plan.
func releaseMove(plan dsl.Plan) (dsl.PlanStep, bool) {
	var steps []dsl.PlanStep
	for _, ph := range plan.Phases {
		steps = append(steps, ph.Steps...)
	}
	return dsl.ReleaseMoveStep(steps)
}

// withReleaseMove is a release's steps in its fold's directory: the
// checkout is a move in place. A plan without one is an error: nothing of a
// lent release starts without it (movedInPlace).
func withReleaseMove(steps []dsl.PlanStep) ([]dsl.PlanStep, error) {
	move, ok := dsl.ReleaseMoveStep(steps)
	if !ok {
		return nil, errors.New("the plan has no checkout to move the fold's worktree to the release commit with")
	}
	out := make([]dsl.PlanStep, len(steps))
	for i, st := range steps {
		if out[i] = st; dsl.IsCheckout(string(st.Phase), st.Name, string(st.Owner)) {
			out[i] = move
		}
	}
	return out, nil
}

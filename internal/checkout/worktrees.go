package checkout

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/archetypes"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// sync lines the worktrees of every held volume up with its request's
// newest fold: the fold worktree and the automations' at the fold's
// commit, each source's at the commit the fold took for it (the githost's
// head of the branch where the fold left it out). A source that left the
// request leaves its worktree. A read the githost does not answer leaves
// the volume to the next pass.
func (s *Service) sync(ctx context.Context) error {
	q := s.queries()
	rows, err := q.ListVolumesToSync(ctx, requests.FoldStates)
	if err != nil {
		return err
	}
	for _, row := range rows {
		r := row.ReleaseRequest
		complete, err := s.line(ctx, r)
		if err != nil {
			return err
		}
		if complete {
			if err := q.SetSyncedSha(ctx, store.SetSyncedShaParams{RequestID: r.ID, SyncedSha: r.MergedSha}); err != nil {
				return err
			}
		}
	}
	return nil
}

// line moves r's worktrees to its fold. complete is false when a source's
// commit could not be read.
func (s *Service) line(ctx context.Context, r store.ReleaseRequest) (complete bool, err error) {
	q := s.queries()
	fold, err := s.worktree(ctx, r.ID, KindFold, r.FoldBranch, dsl.FoldWorktree, r.FoldBranch)
	if err != nil {
		return false, err
	}
	if err := s.move(ctx, fold, *r.MergedSha); err != nil {
		return false, err
	}
	sources, err := q.ListSources(ctx, r.ID)
	if err != nil {
		return false, err
	}
	complete = true
	var names []string
	for _, src := range sources {
		names = append(names, src.Branch)
		sha := ""
		if src.HeadSha != nil {
			sha = *src.HeadSha
		} else {
			b, err := s.Githost.Branch(ctx, r.RepoID, src.Branch)
			if errors.Is(err, githost.ErrNotFound) {
				continue
			}
			if err != nil {
				s.log().Warn("a source's head could not be read; its worktree moves on a later pass", "request", r.QualifiedID, "branch", src.Branch, "error", err)
				complete = false
				continue
			}
			sha = b.SHA
		}
		w, err := s.worktree(ctx, r.ID, KindSource, src.Branch, dsl.SourceWorktree(src.Branch), src.Branch)
		if err != nil {
			return false, err
		}
		if err := s.move(ctx, w, sha); err != nil {
			return false, err
		}
	}
	all, err := q.ListWorktrees(ctx, r.ID)
	if err != nil {
		return false, err
	}
	for _, w := range all {
		switch {
		case w.State == Left:
		case w.Kind == KindAutomation:
			err = s.move(ctx, w, *r.MergedSha)
		case w.Kind == KindSource && !slices.Contains(names, w.Name):
			err = s.leave(ctx, w, "the branch left the request")
		}
		if err != nil {
			return false, err
		}
	}
	return complete, nil
}

// worktree reads or makes a worktree of the request.
func (s *Service) worktree(ctx context.Context, requestID, kind, name, path, branch string) (store.ReleaseWorktree, error) {
	q := s.queries()
	w, err := q.GetWorktreeByName(ctx, store.GetWorktreeByNameParams{RequestID: requestID, Kind: kind, Name: name})
	if !errors.Is(err, pgx.ErrNoRows) {
		return w, err
	}
	return q.InsertWorktree(ctx, store.InsertWorktreeParams{RequestID: requestID, Kind: kind, Name: name, Path: path, Branch: branch, UpdatedAt: s.now()})
}

// move gives the worktree a new commit: its next generation, whose steps
// the next plan makes. The older moves' queued steps are superseded, and
// their running dependency steps ended; a running checkout step finishes,
// so git never stops halfway through a worktree.
func (s *Service) move(ctx context.Context, w store.ReleaseWorktree, sha string) error {
	if w.WantedSha != nil && *w.WantedSha == sha && w.State != Left {
		return nil
	}
	moved, err := s.queries().MoveWorktree(ctx, store.MoveWorktreeParams{ID: w.ID, WantedSha: &sha, UpdatedAt: s.now()})
	if err != nil {
		return err
	}
	s.worktreeChanged(ctx, moved)
	return s.supersede(ctx, moved, false)
}

// leave ends a worktree: every live step of it ends, its checkout steps too.
func (s *Service) leave(ctx context.Context, w store.ReleaseWorktree, why string) error {
	if w.State != Left {
		w.State, w.Detail = Left, ptr("Left: "+why+".")
		if err := s.setWorktree(ctx, w); err != nil {
			return err
		}
	}
	return s.supersede(ctx, w, true)
}

// supersede ends the live steps of w's older generations (all of them when
// all is set). A queued one is superseded at once; one with a lease ends
// through ENDING, which the next pass follows until the lease is gone.
func (s *Service) supersede(ctx context.Context, w store.ReleaseWorktree, all bool) error {
	live, err := s.queries().ListLiveStepsOfWorktree(ctx, w.ID)
	if err != nil {
		return err
	}
	for _, run := range live {
		if !all && run.Generation >= w.Generation || run.State == StepEnding {
			continue
		}
		switch {
		case run.State == StepQueued:
			err = s.finish(ctx, run, StepSuperseded, ReasonSuperseded)
		case !all && run.Phase == string(dsl.Checkout):
			// It finishes; the newer move waits for it.
		default:
			run.State, run.Detail = StepEnding, ptr(ReasonSuperseded)
			if run.LeaseID != nil {
				if err := s.System.EndStep(ctx, *run.LeaseID, ReasonSuperseded); err != nil {
					s.log().Warn("a superseded step's lease could not be ended yet", "lease", *run.LeaseID, "error", err)
				}
			}
			err = s.saveStep(ctx, run)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// AddAutomation gives the request a worktree for an automation kind, at the
// fold's commit, and checks it out: the automations of feature qits-3378
// each run in their own. It answers the worktree; one already there is
// answered as it is.
func (s *Service) AddAutomation(ctx context.Context, requestID, kind string) (store.ReleaseWorktree, error) {
	if !SafeKind(kind) {
		return store.ReleaseWorktree{}, fmt.Errorf("%q is not an automation kind: a lowercase letter, then lowercase letters, digits and '-'", kind)
	}
	q := s.queries()
	r, err := q.GetRequest(ctx, requestID)
	if err != nil {
		return store.ReleaseWorktree{}, err
	}
	if !slices.Contains(requests.FoldStates, r.State) || r.MergedSha == nil {
		return store.ReleaseWorktree{}, fmt.Errorf("%s is %s with no fold to check out; an automation runs on a fold", r.QualifiedID, r.State)
	}
	w, err := s.worktree(ctx, r.ID, KindAutomation, kind, dsl.AutomationWorktree(kind), r.FoldBranch)
	if err != nil {
		return w, err
	}
	if w.WantedSha == nil {
		if err := s.move(ctx, w, *r.MergedSha); err != nil {
			return w, err
		}
		s.Kick()
	}
	return q.GetWorktree(ctx, w.ID)
}

// errUnreachable marks a plan the githost could not be asked for.
var errUnreachable = errors.New("the githost could not be read")

// plan makes the steps of every worktree's newest move: the checkout and
// dependency phases of the plan the repository's files at that commit
// compose. A worktree whose plan does not compose, or whose branch is no
// safe name, fails with the reason; one the githost cannot be asked for
// waits for the next pass.
func (s *Service) plan(ctx context.Context) error {
	q := s.queries()
	rows, err := q.ListUnplannedWorktrees(ctx)
	if err != nil {
		return err
	}
	for _, w := range rows {
		r, err := q.GetRequest(ctx, w.RequestID)
		if err != nil {
			return err
		}
		var steps []dsl.PlanStep
		if !SafeBranch(w.Branch) {
			err = fmt.Errorf("the branch %q holds characters a step does not take (letters, digits, '.', '_', '-' and '/'); it folds, but its own worktree is not checked out", w.Branch)
		} else {
			steps, err = s.stepsOf(ctx, r, *w.WantedSha, w.Kind == KindFold)
		}
		if errors.Is(err, errUnreachable) {
			w.Detail = ptr(clip("The steps are planned once the githost answers: " + err.Error()))
			if err := s.queries().SetWorktreeState(ctx, store.SetWorktreeStateParams{ID: w.ID, State: w.State, Detail: w.Detail, UpdatedAt: s.now()}); err != nil {
				return err
			}
			continue
		}
		if err := s.planned(ctx, w, steps, err); err != nil {
			return err
		}
	}
	return nil
}

// planned stores the steps of w's newest move, or its failure, in one
// transaction.
func (s *Service) planned(ctx context.Context, w store.ReleaseWorktree, steps []dsl.PlanStep, failure error) error {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := store.New(tx)
	at := s.now()
	for i, step := range steps {
		if _, err := q.InsertStepRun(ctx, store.InsertStepRunParams{
			RequestID: w.RequestID, WorktreeID: w.ID, Generation: w.Generation, Position: int32(i),
			Phase: string(step.Phase), Step: step.Name, Owner: string(step.Owner), Sha: *w.WantedSha,
			Digest: dsl.StepDigest(step), State: StepQueued, CreatedAt: at,
		}); err != nil {
			return err
		}
	}
	if err := q.SetWorktreePlanned(ctx, store.SetWorktreePlannedParams{ID: w.ID, Planned: w.Generation}); err != nil {
		return err
	}
	w.State, w.Detail = InCheckout, nil
	if len(steps) == 0 {
		w.State = Ready
	}
	if failure != nil {
		w.State, w.Detail = Failed, safe(ptr(failure.Error()))
	}
	if err := q.SetWorktreeState(ctx, store.SetWorktreeStateParams{ID: w.ID, State: w.State, Detail: w.Detail, UpdatedAt: at}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	s.worktreeChanged(ctx, w)
	return nil
}

// stepsOf are the checkout and dependency steps of the plan r's files at
// sha compose, and the build steps too for the fold's worktree (build).
func (s *Service) stepsOf(ctx context.Context, r store.ReleaseRequest, sha string, build bool) ([]dsl.PlanStep, error) {
	plan, err := s.planOf(ctx, r, sha)
	if err != nil {
		return nil, err
	}
	var steps []dsl.PlanStep
	for _, ph := range plan.Phases {
		if ph.Phase == dsl.Checkout || ph.Phase == dsl.Dependencies || build && ph.Phase == dsl.Build {
			for _, st := range ph.Steps {
				// Only the fold's build verifies the deployed pacts: a source
				// worktree mints no token for them.
				if !build && st.Owner == dsl.OwnerPlatform && st.Name == dsl.DeployedPactsStep {
					continue
				}
				steps = append(steps, st)
			}
		}
	}
	return steps, nil
}

// planOf composes the plan of r's repository at sha from its release.yml
// and release-steps.yml there, and keeps it: a commit's plan never changes.
func (s *Service) planOf(ctx context.Context, r store.ReleaseRequest, sha string) (dsl.Plan, error) {
	key := r.RepoID + "@" + sha
	s.mu.Lock()
	plan, ok := s.plans[key]
	s.mu.Unlock()
	if ok {
		return plan, nil
	}
	release, err := s.file(ctx, r.RepoID, sha, dsl.ReleasePath)
	if err != nil {
		return dsl.Plan{}, err
	}
	overrides, err := s.file(ctx, r.RepoID, sha, dsl.OverridesPath)
	if err != nil {
		return dsl.Plan{}, err
	}
	if release == nil {
		return dsl.Plan{}, fmt.Errorf("%s is not in the repository at %s, so it names no archetype and no steps", dsl.ReleasePath, sha)
	}
	plan, err = archetypes.Plan(release, overrides, false)
	if err != nil {
		return dsl.Plan{}, err
	}
	s.mu.Lock()
	if s.plans == nil || len(s.plans) >= 256 {
		s.plans = map[string]dsl.Plan{}
	}
	s.plans[key] = plan
	s.mu.Unlock()
	return plan, nil
}

// file reads a file at a commit; nil when it is not there.
func (s *Service) file(ctx context.Context, repoID, sha, path string) ([]byte, error) {
	content, err := s.Githost.File(ctx, repoID, sha, path)
	if errors.Is(err, githost.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %s at %s: %v", errUnreachable, path, sha, err)
	}
	return []byte(content), nil
}

// setWorktree stores the worktree's state and announces it.
func (s *Service) setWorktree(ctx context.Context, w store.ReleaseWorktree) error {
	w.UpdatedAt, w.Detail = s.now(), safe(w.Detail)
	if err := s.queries().SetWorktreeState(ctx, store.SetWorktreeStateParams{ID: w.ID, State: w.State, Detail: w.Detail, UpdatedAt: w.UpdatedAt}); err != nil {
		return err
	}
	s.worktreeChanged(ctx, w)
	return nil
}

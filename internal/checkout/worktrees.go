package checkout

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/archetypes"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// sync moves the fold's worktree of every held volume to its request's
// newest fold; an automation's moves when its kind is owed a run
// (RunAutomation). A request has no worktree for a source (qits-5504): the
// githost makes the fold, and every check of a source runs on the fold.
func (s *Service) sync(ctx context.Context) error {
	q := s.queries()
	var failed items
	if err := s.leaveSources(ctx, &failed); err != nil {
		return err
	}
	rows, err := q.ListVolumesToSync(ctx, requests.GateStates)
	if err != nil {
		return err
	}
	for _, row := range rows {
		r := row.ReleaseRequest
		err := s.line(ctx, r)
		if err == nil {
			err = q.SetSyncedSha(ctx, store.SetSyncedShaParams{RequestID: r.ID, SyncedSha: r.MergedSha})
		}
		if err != nil {
			if err := failed.add(ctx, "the worktrees of "+r.QualifiedID, err); err != nil {
				return err
			}
		}
	}
	return failed.err()
}

// leaveSources ends the source worktrees that a version before qits-5504
// made, whatever their request's fold: their queued steps are superseded,
// their running ones ended.
func (s *Service) leaveSources(ctx context.Context, failed *items) error {
	rows, err := s.queries().ListSourceWorktrees(ctx)
	if err != nil {
		return err
	}
	for _, w := range rows {
		if err := s.leave(ctx, w, "a request has no worktree for a branch any more"); err != nil {
			if err := failed.add(ctx, fmt.Sprintf("the source worktree %d", w.ID), err); err != nil {
				return err
			}
		}
	}
	return nil
}

// line moves r's fold worktree to its fold.
func (s *Service) line(ctx context.Context, r store.ReleaseRequest) error {
	fold, err := s.worktree(ctx, r.ID, apigen.ReleaseWorktreeKindFold.String(), r.FoldBranch, dsl.FoldWorktree, r.FoldBranch)
	if err != nil {
		return err
	}
	// A lent worktree stays where its release moved it while the request is
	// at the release's fold (qits-4251): moved back, it would take the
	// directory from under the release. Another fold takes it back.
	if fold.State != Lent || text(fold.WantedSha) != *r.MergedSha {
		if fold.State == Lent {
			if err := s.takeBack(ctx, fold); err != nil {
				return err
			}
		}
		if err := s.move(ctx, fold, *r.MergedSha); err != nil {
			return err
		}
	}
	return nil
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
		if !all && run.Generation >= w.Generation || run.State == apigen.ReleaseStepStateEnding.String() {
			continue
		}
		switch {
		case run.State == apigen.ReleaseStepStateQueued.String():
			err = s.finish(ctx, run, apigen.ReleaseStepStateSuperseded.String(), ReasonSuperseded)
		case !all && run.Phase == string(dsl.Checkout):
			// It finishes; the newer move waits for it.
		default:
			run.State, run.Detail = apigen.ReleaseStepStateEnding.String(), ptr(ReasonSuperseded)
			if run.LeaseID != nil {
				if err := s.System.EndStep(ctx, *run.LeaseID, ReasonSuperseded); err != nil {
					s.logTransient(transientSuperseded+*run.LeaseID,
						"a superseded step's lease could not be ended yet",
						"a superseded step's lease could not be ended at qits-system; check qits-system and the target runner",
						"lease", *run.LeaseID, "error", err)
				} else {
					s.transient.ok(transientSuperseded + *run.LeaseID)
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
	var failed items
	for _, w := range rows {
		if err := s.planOne(ctx, w); err != nil {
			if err := failed.add(ctx, fmt.Sprintf("the plan of worktree %d", w.ID), err); err != nil {
				return err
			}
		}
	}
	return failed.err()
}

// worktreeRunnable says whether a worktree of kind may plan or start new
// steps while its request r is in its state. Fold and automation
// worktrees run only while the request holds a landed fold (GateStates),
// never while SOURCE_MISSING or CONFLICTED (whose merged_sha, if any, is
// stale and whose branch may be gone). A release commit also runs while
// the request is FAILED and retryable: a later pass stamps the release
// again and asks the step anew while the request stays FAILED (qits-3966:
// qlana-rr-49 waited on "The release commit step is planned." for hours,
// its retry's worktree never planned).
func worktreeRunnable(kind string, r store.ReleaseRequest) bool {
	switch kind {
	case apigen.ReleaseWorktreeKindRelease.String():
		return r.State == requests.Released || r.State == requests.Ready
	case apigen.ReleaseWorktreeKindReleaseCommit.String():
		return r.State == requests.Released || r.State == requests.Ready || r.State == requests.Failed && r.Retryable
	default:
		return slices.Contains(requests.GateStates, r.State)
	}
}

// planOne plans the steps of w's newest move.
func (s *Service) planOne(ctx context.Context, w store.ReleaseWorktree) error {
	q := s.queries()
	r, err := q.GetRequest(ctx, w.RequestID)
	if err != nil {
		return err
	}
	if !worktreeRunnable(w.Kind, r) {
		return nil
	}
	var steps []dsl.PlanStep
	if !SafeBranch(w.Branch) {
		err = fmt.Errorf("the branch %q holds characters a step does not take (letters, digits, '.', '_', '-' and '/'); its worktree is not checked out", w.Branch)
	} else if w.Kind == apigen.ReleaseWorktreeKindReleaseCommit.String() {
		// A release commit worktree runs its one step: no checkout, no
		// dependencies; the step works in the store alone (qits-3545).
		steps = s.releaseCommitSteps()
	} else {
		steps, err = s.stepsOf(ctx, r, *w.WantedSha, w.Kind)
		if err == nil && lentRelease(w) {
			steps, err = withReleaseMove(steps)
		}
		if err == nil && w.Kind == apigen.ReleaseWorktreeKindAutomation.String() {
			steps = filterAutomationBaseSteps(w.Name, steps)
			var extra []dsl.PlanStep
			extra, err = s.automationSteps(w.Name)
			steps = append(steps, extra...)
		}
	}
	fold, ferr := foldOf(ctx, q, w, r)
	if ferr != nil {
		return ferr
	}
	if errors.Is(err, errUnreachable) {
		w.Detail = ptr(clip("The steps are planned once the githost answers: " + err.Error()))
		if err := s.queries().SetWorktreeState(ctx, store.SetWorktreeStateParams{ID: w.ID, State: w.State, Detail: w.Detail, UpdatedAt: s.now()}); err != nil {
			return err
		}
		return nil
	}
	var source *string
	if err == nil {
		if src, serr := s.sourceOf(ctx, r, *w.WantedSha); serr == nil {
			source = &src
		}
	}
	kept, kerr := s.keptFromFold(ctx, r, w, steps)
	if kerr != nil {
		return kerr
	}
	return s.planned(ctx, w, fold, steps, kept, source, err)
}

// planned stores the steps of w's newest move, or its failure, in one
// transaction. keep says of each step why it is kept from the fold
// (keptFromFold), "" for one that runs.
func (s *Service) planned(ctx context.Context, w store.ReleaseWorktree, fold string, steps []dsl.PlanStep, keep []string, source *string, failure error) error {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := store.Open(tx)
	at := s.now()
	// A replan keeps what already succeeded at this commit, doing what it
	// does now: the service changed, not the work.
	replan := w.ReplannedFrom != nil && *w.ReplannedFrom == w.Generation-1
	// A lent release keeps only what the move before this one passed, and
	// nothing when the `move to the release commit` runs again: it removes
	// what the steps after it left (qits-4251).
	lent := lentRelease(w)
	kept := 0
	// builds: a build step of this move runs, so its report is made anew. One
	// of an earlier move may be of a build that failed (qits-5225).
	builds := false
	jobs, err := planJobs(ctx, q, w, fold, steps, at)
	if err != nil {
		return err
	}
	for i, step := range steps {
		run, err := q.InsertStepRun(ctx, store.InsertStepRunParams{
			RequestID: w.RequestID, WorktreeID: w.ID, Generation: w.Generation, Position: int32(i),
			Phase: string(step.Phase), Step: step.Name, Owner: string(step.Owner), Sha: *w.WantedSha,
			Digest: dsl.StepDigest(step), State: apigen.ReleaseStepStateQueued.String(), CreatedAt: at, SourceDigest: source,
		})
		if err != nil {
			return err
		}
		if err := q.SetStepJob(ctx, store.SetStepJobParams{ID: run.ID, JobID: &jobs[i]}); err != nil {
			return err
		}
		if keep[i] != "" {
			kept++
			if err := q.UpdateStepRun(ctx, store.UpdateStepRunParams{ID: run.ID, State: apigen.ReleaseStepStateSkipped.String(), Attempt: run.Attempt,
				Detail: &keep[i], FinishedAt: &at, UpdatedAt: at}); err != nil {
				return err
			}
			continue
		}
		if !replan || keyed(step) || builds && isReport(run) {
			// A keyed dependency step checks the worktree itself
			// (depsEnv, qits-3976): it is never kept unseen, but by a
			// release in its fold's worktree (keptFromFold, above).
			continue
		}
		since, err := s.heldSince(ctx, w.RequestID)
		if err != nil {
			return err
		}
		last, err := q.LastGoodStep(ctx, store.LastGoodStepParams{WorktreeID: w.ID, Phase: run.Phase, Step: run.Step, Digest: run.Digest, Since: since})
		if errors.Is(err, pgx.ErrNoRows) || err == nil && (last.Sha != run.Sha || lent && last.Generation != w.Generation-1) {
			replan = replan && !(lent && isReleaseMove(run))
			builds = builds || step.Phase == dsl.Build
			continue
		}
		if err != nil {
			return err
		}
		kept++
		if err := q.UpdateStepRun(ctx, store.UpdateStepRunParams{
			ID: run.ID, State: apigen.ReleaseStepStateSucceeded.String(), Attempt: run.Attempt, ExitCode: last.ExitCode, OomKilled: last.OomKilled,
			Detail:    ptr(fmt.Sprintf("Kept: it succeeded at this commit in move %d, doing what it does now; this service's plan changed, not the step.", last.Generation)),
			StartedAt: last.StartedAt, FinishedAt: last.FinishedAt, UpdatedAt: at,
		}); err != nil {
			return err
		}
	}
	if err := q.SetWorktreePlanned(ctx, store.SetWorktreePlannedParams{ID: w.ID, Planned: w.Generation}); err != nil {
		return err
	}
	w.State, w.Detail = InCheckout, nil
	if len(steps) == kept {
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
	s.changed()
	if w.State == Ready && kept > 0 {
		s.phasesEnded(w, w.Generation)
	}
	if w.State == Ready || w.State == Failed {
		if s.OnWorktreeSettled != nil {
			s.OnWorktreeSettled()
		}
		if w.Kind == apigen.ReleaseWorktreeKindRelease.String() || w.Kind == apigen.ReleaseWorktreeKindReleaseCommit.String() {
			s.releaseProgress()
		}
	}
	return nil
}

// stepsOf are the checkout and dependency steps of the plan r's files at
// sha compose, and the build steps too for the fold's worktree (build).
func (s *Service) stepsOf(ctx context.Context, r store.ReleaseRequest, sha, kind string) ([]dsl.PlanStep, error) {
	plan, err := s.planOf(ctx, r, sha)
	if err != nil {
		return nil, err
	}
	build := kind == apigen.ReleaseWorktreeKindFold.String()
	var steps []dsl.PlanStep
	for _, ph := range plan.Phases {
		// A release's worktree runs the publish phase in place of the
		// build: the fold's build already passed at this content.
		if ph.Phase == dsl.Checkout || ph.Phase == dsl.Dependencies || build && ph.Phase == dsl.Build || kind == apigen.ReleaseWorktreeKindRelease.String() && ph.Phase == dsl.Publish {
			for _, st := range ph.Steps {
				// Only the fold's build verifies the deployed pacts: no other
				// worktree mints a token for them.
				if !build && st.Owner == dsl.OwnerPlatform && st.Name == dsl.DeployedPactsStep {
					continue
				}
				// When a platform image builder is wired, archetype/repo buildkit publish
				// steps run as platform-owned IMAGE_BUILD leases (s.images) rather than
				// in-container buildctl scripts (qits-3379). Platform-owned buildkit
				// export steps (export sourcemaps, export daemon) still run here.
				if kind == apigen.ReleaseWorktreeKindRelease.String() && ph.Phase == dsl.Publish && st.Buildkit && st.Owner != dsl.OwnerPlatform && s.Builds != nil {
					continue
				}
				steps = append(steps, st)
			}
		}
	}
	return steps, nil
}

// cachedPlan is a commit's plan and the digest of the repository's files
// it was composed from.
type cachedPlan struct {
	plan   dsl.Plan
	source string
}

// planOf composes the plan of r's repository at sha from its release.yml
// and release-steps.yml there, and keeps it: a commit's plan never changes
// while this service runs.
func (s *Service) planOf(ctx context.Context, r store.ReleaseRequest, sha string) (dsl.Plan, error) {
	c, err := s.cached(ctx, r, sha)
	return c.plan, err
}

// sourceOf is the digest of the repository's release files at sha: what a
// repository can change of its plan. A step whose plan changed while this
// stayed the same changed because this service did.
func (s *Service) sourceOf(ctx context.Context, r store.ReleaseRequest, sha string) (string, error) {
	c, err := s.cached(ctx, r, sha)
	return c.source, err
}

func (s *Service) cached(ctx context.Context, r store.ReleaseRequest, sha string) (cachedPlan, error) {
	key := r.RepoID + "@" + sha
	s.mu.Lock()
	c, ok := s.plans[key]
	s.mu.Unlock()
	if ok {
		return c, nil
	}
	plan, source, err := s.compose(ctx, r, sha)
	if err != nil {
		return cachedPlan{}, err
	}
	c = cachedPlan{plan: plan, source: source}
	s.mu.Lock()
	if s.plans == nil || len(s.plans) >= 256 {
		s.plans = map[string]cachedPlan{}
	}
	s.plans[key] = c
	s.mu.Unlock()
	return c, nil
}

// compose reads and composes the plan at sha, and digests its sources.
func (s *Service) compose(ctx context.Context, r store.ReleaseRequest, sha string) (dsl.Plan, string, error) {
	release, err := s.file(ctx, r.RepoID, sha, dsl.ReleasePath)
	if err != nil {
		return dsl.Plan{}, "", err
	}
	overrides, err := s.file(ctx, r.RepoID, sha, dsl.OverridesPath)
	if err != nil {
		return dsl.Plan{}, "", err
	}
	if release == nil {
		return dsl.Plan{}, "", fmt.Errorf("%s is not in the repository at %s, so it names no archetype and no steps", dsl.ReleasePath, sha)
	}
	plan, err := archetypes.Plan(release, overrides, false)
	if err != nil {
		return dsl.Plan{}, "", err
	}
	subs, err := s.submodules(ctx, r, sha)
	if err != nil {
		return dsl.Plan{}, "", err
	}
	plan = dsl.WithSubmodules(plan, subs)
	provided, err := s.appImageProvided(ctx, r.RepoID, sha, release)
	if err != nil {
		return dsl.Plan{}, "", err
	}
	h := sha256.New()
	if provided {
		// A Dockerfile that comes or goes changes the plan as the release
		// files do.
		plan = dsl.WithAppImage(plan)
		h.Write([]byte("the platform makes the image\x00"))
	}
	h.Write(release)
	if overrides != nil {
		h.Write([]byte{0})
		h.Write(overrides)
	}
	return plan, hex.EncodeToString(h.Sum(nil)), nil
}

// appImageProvided says whether the platform makes the image of the app
// whose release.yml at sha is release (qits-5522): it declares one, and the
// repository has no Dockerfile. A release.yml it cannot read is no app's:
// whoever reads it next says what is wrong.
func (s *Service) appImageProvided(ctx context.Context, repoID, sha string, release []byte) (bool, error) {
	if ok, err := dsl.AppImageProvided(release); err != nil || !ok {
		return false, nil
	}
	for _, p := range dsl.AppDockerfiles {
		content, err := s.file(ctx, repoID, sha, p)
		if err != nil || content != nil {
			return false, err
		}
	}
	return true, nil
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
	s.changed()
	if w.State == Ready || w.State == Failed {
		if s.OnWorktreeSettled != nil {
			s.OnWorktreeSettled()
		}
		if w.Kind == apigen.ReleaseWorktreeKindRelease.String() || w.Kind == apigen.ReleaseWorktreeKindReleaseCommit.String() {
			s.releaseProgress()
		}
	}
	return nil
}

// replan plans the worktree's move again at the same commit: this
// service's own steps changed since it was planned. The new move keeps the
// steps that succeeded at this commit doing what they do now; the rest run
// (planned).
func (s *Service) replan(ctx context.Context, w *store.ReleaseWorktree, why string) error {
	q := s.queries()
	moved, err := q.MoveWorktree(ctx, store.MoveWorktreeParams{ID: w.ID, WantedSha: w.WantedSha, UpdatedAt: s.now()})
	if err != nil {
		return err
	}
	if err := q.SetWorktreeReplanned(ctx, store.SetWorktreeReplannedParams{ID: moved.ID, ReplannedFrom: &w.Generation}); err != nil {
		return err
	}
	*w = moved
	s.log().Info("a worktree is planned again: this service's steps changed since its plan", "request", w.RequestID, "worktree", w.Name, "why", why)
	if err := s.supersede(ctx, moved, false); err != nil {
		return err
	}
	s.Kick()
	return nil
}

// stalePlan says whether run's step left the plan of its commit because
// this service changed: the repository's release files there are what the
// step was planned from. A run planned before the digest was kept counts
// as stale too: a commit's files do not change.
func (s *Service) stalePlan(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun) (bool, error) {
	source, err := s.sourceOf(ctx, r, run.Sha)
	if err != nil {
		return false, err
	}
	return run.SourceDigest == nil || *run.SourceDigest == source, nil
}

// replanStale plans again the moves an older version of this service
// failed because a step was no longer in the plan.
func (s *Service) replanStale(ctx context.Context) error {
	q := s.queries()
	runs, err := q.ListStalePlanFailures(ctx)
	if err != nil {
		return err
	}
	var failed items
	for _, run := range runs {
		if err := s.replanOne(ctx, run); err != nil {
			if err := failed.add(ctx, fmt.Sprintf("the stale plan of step %d", run.ID), err); err != nil {
				return err
			}
		}
	}
	return failed.err()
}

// replanOne plans the move of run's worktree again when its plan is stale.
func (s *Service) replanOne(ctx context.Context, run store.ReleaseStepRun) error {
	q := s.queries()
	r, err := q.GetRequest(ctx, run.RequestID)
	if err != nil {
		return err
	}
	stale, err := s.stalePlan(ctx, r, run)
	if errors.Is(err, errUnreachable) {
		return nil
	}
	if err != nil || !stale {
		// Not ours: it stays failed (the tamper check).
		return nil
	}
	w, err := q.GetWorktree(ctx, run.WorktreeID)
	if err != nil {
		return err
	}
	if w.Generation != run.Generation {
		return nil
	}
	if err := s.replan(ctx, &w, text(run.Detail)); err != nil {
		return err
	}
	return nil
}

// maxGitmodulesBytes bounds a .gitmodules qits-release reads; a larger one
// gives a step that fails. maxSubmoduleEntries bounds the .gitmodules
// entries looked at in all levels: each costs a githost read.
const (
	maxGitmodulesBytes  = 64 << 10
	maxSubmoduleEntries = 2 * dsl.MaxSubmodules
)

// submodules are the plan's submodule steps (qits-3376): one for each
// path the .gitmodules at sha declares and the commit pins with a
// gitlink, then the submodules those declare at their pins, down to
// dsl.MaxSubmoduleDepth levels and dsl.MaxSubmodules steps. A submodule's
// name resolves among the project's repositories that are not archived,
// as the githost resolves it. A path git would skip (declared without a
// gitlink) has no step.
//
// A submodule the fold's .gitmodules names is checked out when it names a
// repository of the project (owner ruling 2026-12-09: a new submodule
// takes one release, not two). One that names no such repository has a
// step that fails and says why.
func (s *Service) submodules(ctx context.Context, r store.ReleaseRequest, sha string) ([]dsl.PlanStep, error) {
	type level struct {
		repoID, sha, prefix string
		depth               int
	}
	var out []dsl.PlanStep
	var repos map[string]githost.Repository
	names := map[string]bool{}
	add := func(step dsl.PlanStep) {
		for n := 2; names[step.Name]; n++ {
			step.Name = fmt.Sprintf("%s%s (%d)", dsl.SubmoduleStepPrefix, strings.TrimPrefix(step.Name, dsl.SubmoduleStepPrefix), n)
		}
		names[step.Name] = true
		out = append(out, step)
	}
	looked := 0
	queue := []level{{r.RepoID, sha, "", 1}}
	for len(queue) > 0 {
		at := queue[0]
		queue = queue[1:]
		where := strings.TrimSuffix(at.prefix, "/")
		content, err := s.file(ctx, at.repoID, at.sha, ".gitmodules")
		if err != nil {
			return nil, err
		}
		if len(content) > maxGitmodulesBytes {
			add(dsl.SubmoduleRefusal(where, fmt.Sprintf("the .gitmodules of %s is larger than %d KiB; its submodules are not checked out",
				orRoot(where), maxGitmodulesBytes>>10)))
			continue
		}
		manifest := githost.ParseGitmodules(string(content))
		if len(manifest) == 0 {
			continue
		}
		if repos == nil {
			if repos, err = s.liveRepositories(ctx, r); err != nil {
				return nil, err
			}
		}
		// A project wrapper repository (Archetype == "PROJECT", e.g. qits-qits)
		// declares every estate component in .gitmodules as estate pins; its
		// release checks inspect .gitmodules and gitlinks directly and never
		// materialize the estate's submodules.
		if at.depth == 1 {
			for _, row := range repos {
				if row.ID == r.RepoID && row.Archetype != nil && *row.Archetype == "PROJECT" {
					return nil, nil
				}
			}
		}
		for _, path := range slices.Sorted(maps.Keys(manifest)) {
			full := at.prefix + path
			looked++
			if looked > maxSubmoduleEntries || len(out) >= dsl.MaxSubmodules {
				add(dsl.SubmoduleRefusal(full, fmt.Sprintf("this commit declares more than %d submodules; the platform checks out at most %d", dsl.MaxSubmodules, dsl.MaxSubmodules)))
				return out, nil
			}
			pin, err := s.Githost.Submodule(ctx, at.repoID, at.sha, githost.EmptyTree, path)
			if err != nil {
				return nil, fmt.Errorf("%w: the submodule %s at %s: %v", errUnreachable, full, short(at.sha), err)
			}
			if pin.NewSha == nil {
				continue
			}
			name := manifest[path].Name()
			row, ok := repos[name]
			if !ok {
				add(dsl.SubmoduleRefusal(full, fmt.Sprintf("the submodule at %s names %s, which is not a repository of this project (or is archived)", full, name)))
				continue
			}
			add(dsl.SubmoduleStep(full, name, row.ID, *pin.NewSha))
			if at.depth < dsl.MaxSubmoduleDepth {
				queue = append(queue, level{row.ID, *pin.NewSha, full + "/", at.depth + 1})
			}
		}
	}
	return out, nil
}

func orRoot(path string) string {
	if path == "" {
		return "the repository"
	}
	return path
}

// liveRepositories are the project's repositories that are not archived,
// by name.
func (s *Service) liveRepositories(ctx context.Context, r store.ReleaseRequest) (map[string]githost.Repository, error) {
	rows, err := s.Githost.ProjectRepositories(ctx, r.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("%w: the project's repositories: %v", errUnreachable, err)
	}
	repos := map[string]githost.Repository{}
	for _, row := range rows {
		if row.Name != nil && !row.Archived {
			repos[*row.Name] = row
		}
	}
	return repos, nil
}

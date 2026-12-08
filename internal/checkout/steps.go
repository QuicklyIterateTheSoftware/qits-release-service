package checkout

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// storeChanged is the exit of the platform's checkout when it found the
// object store changed and put it back (internal/dsl/platform/checkout.sh).
// The step runs again, as one whose lease was lost.
const storeChanged = 3

// The reasons a lease is ended with.
const (
	// ReasonSuperseded ends a step whose worktree moved on, or whose request ended.
	ReasonSuperseded = "superseded: its worktree moved on or its request ended"
	// ReasonExited ends a lease whose step exited, once its verdict is read.
	ReasonExited = "the step exited; its verdict is read"
)

// steps follows every live step: a worktree runs one step at a time, in
// the order its plan gives, and different worktrees run at the same time.
func (s *Service) steps(ctx context.Context) error {
	live, err := s.queries().ListLiveSteps(ctx)
	if err != nil {
		return err
	}
	var batch []store.ReleaseStepRun
	for i, run := range live {
		batch = append(batch, run)
		if i == len(live)-1 || live[i+1].WorktreeID != run.WorktreeID {
			if err := s.advance(ctx, batch); err != nil {
				return err
			}
			batch = nil
		}
	}
	return nil
}

// advance follows one worktree's live steps, in run order, and starts its
// next one when none holds a lease.
func (s *Service) advance(ctx context.Context, runs []store.ReleaseStepRun) error {
	q := s.queries()
	w, err := q.GetWorktree(ctx, runs[0].WorktreeID)
	if err != nil {
		return err
	}
	r, err := q.GetRequest(ctx, w.RequestID)
	if err != nil {
		return err
	}
	v, err := q.GetVolume(ctx, w.RequestID)
	if err != nil {
		return err
	}
	busy := false
	for _, run := range runs {
		if run.State == StepQueued {
			continue
		}
		active, err := s.follow(ctx, r, v, &w, run)
		if err != nil {
			return err
		}
		busy = busy || active
	}
	for _, run := range runs {
		if busy || v.State != VolumeHeld || w.State == Left {
			break
		}
		if run.State != StepQueued {
			continue
		}
		if run.Generation < w.Generation {
			if err := s.finish(ctx, run, StepSuperseded, ReasonSuperseded); err != nil {
				return err
			}
			continue
		}
		if run, err = q.GetStepRun(ctx, run.ID); err != nil || run.State != StepQueued {
			if err != nil {
				return err
			}
			continue
		}
		if busy, err = s.start(ctx, r, v, &w, run); err != nil {
			return err
		}
	}
	return s.settle(ctx, w)
}

// start runs one queued step. A builtin is owed, an unchanged dependency
// step skipped, and either lets the next step start in the same pass; any
// other step asks for its lease. started says a lease was asked for.
func (s *Service) start(ctx context.Context, r store.ReleaseRequest, v store.ReleaseVolume, w *store.ReleaseWorktree, run store.ReleaseStepRun) (started bool, err error) {
	step, err := s.stepOf(ctx, r, run)
	if errors.Is(err, errUnreachable) {
		run.Detail = ptr(clip("Waiting for the githost to read the plan: " + err.Error()))
		return true, s.saveStep(ctx, run)
	}
	if err != nil {
		return false, s.fail(ctx, w, run, err.Error())
	}
	if step.Builtin != "" {
		return false, s.finish(ctx, run, StepOwed, owedDetail(step))
	}
	if skip, why, err := s.unchanged(ctx, r, *w, run, step); err != nil || skip {
		if err != nil {
			return false, err
		}
		return false, s.finish(ctx, run, StepSkipped, why)
	}
	return true, s.ask(ctx, r, v, w, run, step, fmt.Sprintf("step-%d-%d", run.ID, run.Attempt))
}

// ask asks qits-system for run's lease under ownerRef; it is asked again
// under the same ownerRef until an answer says where it stands, so a lease
// whose answer was lost is found, not made twice.
func (s *Service) ask(ctx context.Context, r store.ReleaseRequest, v store.ReleaseVolume, w *store.ReleaseWorktree,
	run store.ReleaseStepRun, step dsl.PlanStep, ownerRef string) error {
	l, err := s.lease(r, v, *w, run, step, ownerRef)
	if err != nil {
		return s.fail(ctx, w, run, err.Error())
	}
	if getsToken(step) {
		// A token of the step's own, never the service's bearer. One from an
		// earlier ask is deleted first; the sweep deletes it if that fails.
		if run.CredentialID != nil {
			s.Credentials.Delete(ctx, *run.CredentialID)
		}
		issued, err := s.Credentials.Commission(ctx, CredentialKind, v.WorkKey+"-"+ownerRef, map[string]string{"project": r.ProjectID}, []string{})
		if err != nil {
			run.State, run.Detail = StepQueued, ptr(clip("Waiting for the step's token from qits-idp: "+err.Error()))
			return s.saveStep(ctx, run)
		}
		run.CredentialID = &issued.TokenID
		if err := s.queries().SetStepCredential(ctx, store.SetStepCredentialParams{ID: run.ID, CredentialID: run.CredentialID}); err != nil {
			return err
		}
		l.Env["QITS_TOKEN"], l.Env["QITS_TOKEN_SUBJECT"] = issued.Token, issued.Subject
	}
	run.State, run.OwnerRef = StepStarting, &ownerRef
	if err := s.saveStep(ctx, run); err != nil {
		return err
	}
	got, err := s.System.StartStep(ctx, l)
	if system.Exists(err) {
		var found bool
		if got, found, err = s.System.FindStep(ctx, ownerRef); err == nil && !found {
			err = errors.New("qits-system holds a lease for " + ownerRef + " and lists none")
		}
	}
	switch {
	case err == nil:
		run.State, run.LeaseID, run.Detail = StepLeased, &got.ID, nil
		return s.saveStep(ctx, run)
	case system.Permanent(err):
		return s.fail(ctx, w, run, "qits-system refused the step's lease: "+err.Error())
	default:
		run.Detail = ptr(clip("qits-system did not answer the lease; it is asked again: " + err.Error()))
		return s.saveStep(ctx, run)
	}
}

// follow follows a step that holds or asks for a lease. active says it
// still does.
func (s *Service) follow(ctx context.Context, r store.ReleaseRequest, v store.ReleaseVolume, w *store.ReleaseWorktree, run store.ReleaseStepRun) (bool, error) {
	if run.State == StepEnding {
		return s.ending(ctx, run)
	}
	if run.LeaseID == nil {
		if run.Generation < w.Generation && run.Phase != string(dsl.Checkout) || w.State == Left {
			run.State = StepEnding
			return true, s.saveStep(ctx, run)
		}
		step, err := s.stepOf(ctx, r, run)
		if errors.Is(err, errUnreachable) {
			return true, nil
		}
		if err != nil {
			return false, s.fail(ctx, w, run, err.Error())
		}
		return true, s.ask(ctx, r, v, w, run, step, *run.OwnerRef)
	}
	l, found, err := s.System.Step(ctx, *run.LeaseID)
	if err != nil {
		s.log().Warn("a step's lease could not be read; it is read again", "lease", *run.LeaseID, "error", err)
		return true, nil
	}
	if !found {
		return s.lost(ctx, w, run, "qits-system holds its lease no more")
	}
	switch l.State {
	case system.Queued, system.Granted:
		if run.State != StepLeased {
			run.State = StepLeased
			return true, s.saveStep(ctx, run)
		}
		return true, nil
	case system.Running:
		if run.State != StepRunning {
			run.State, run.StartedAt, run.Detail = StepRunning, ptr(s.now()), nil
			return true, s.saveStep(ctx, run)
		}
		return true, nil
	case system.Exited:
		if l.ExitCode != nil {
			return s.verdict(ctx, w, run, l)
		}
	}
	why := "its lease is " + l.State + " without a verdict"
	if l.Detail != "" {
		why += ": " + l.Detail
	}
	return s.lost(ctx, w, run, why)
}

// ending follows a superseded step until its lease is gone.
func (s *Service) ending(ctx context.Context, run store.ReleaseStepRun) (bool, error) {
	if run.LeaseID == nil {
		if run.OwnerRef == nil {
			return false, s.finish(ctx, run, StepSuperseded, ReasonSuperseded)
		}
		l, found, err := s.System.FindStep(ctx, *run.OwnerRef)
		if err != nil {
			return true, nil
		}
		if !found {
			return false, s.finish(ctx, run, StepSuperseded, ReasonSuperseded)
		}
		run.LeaseID = &l.ID
		if err := s.saveStep(ctx, run); err != nil {
			return true, err
		}
	}
	l, found, err := s.System.Step(ctx, *run.LeaseID)
	if err != nil {
		return true, nil
	}
	switch {
	case !found || l.State == system.Ended || l.State == system.Exited || l.State == system.Failed:
		run.ExitCode = int32Of(l.ExitCode)
		return false, s.finish(ctx, run, StepSuperseded, ReasonSuperseded)
	case l.State != system.Ending:
		if err := s.System.EndStep(ctx, l.ID, ReasonSuperseded); err != nil {
			s.log().Warn("a superseded step's lease could not be ended yet", "lease", l.ID, "error", err)
		}
	}
	return true, nil
}

// verdict stores the exit of a step and ends its lease. A failed step of
// the worktree's newest move fails the worktree and skips the rest.
// requeued says the step runs again.
func (s *Service) verdict(ctx context.Context, w *store.ReleaseWorktree, run store.ReleaseStepRun, l system.Lease) (requeued bool, err error) {
	run.ExitCode, run.OomKilled = int32Of(l.ExitCode), &l.OOMKilled
	if run.StartedAt == nil {
		run.StartedAt = ptr(s.now())
	}
	defer func() {
		if err := s.System.EndStep(ctx, l.ID, ReasonExited); err != nil {
			s.log().Warn("an exited step's lease could not be ended; qits-system ends it in time", "lease", l.ID, "error", err)
		}
	}()
	if *l.ExitCode == 0 {
		if err := s.finish(ctx, run, StepSucceeded, ""); err != nil {
			return false, err
		}
		if run.Phase == string(dsl.Checkout) && run.Step == "checkout" && run.Owner == string(dsl.OwnerPlatform) {
			w.Sha = &run.Sha
			return false, s.queries().SetWorktreeSha(ctx, store.SetWorktreeShaParams{ID: w.ID, Sha: &run.Sha})
		}
		return false, nil
	}
	if *l.ExitCode == storeChanged && run.Phase == string(dsl.Checkout) && run.Step == "checkout" && run.Owner == string(dsl.OwnerPlatform) {
		return s.lost(ctx, w, run, "a step that ran repository code had changed the object store on the volume; the checkout put it back and stopped before git used it")
	}
	why := fmt.Sprintf("it exited with %d", *l.ExitCode)
	if l.OOMKilled {
		why += ": the kernel killed it for its memory"
	}
	page, err := s.System.LogPage(ctx, l.ID, "")
	if err != nil {
		why += "; its log cannot be read here (" + err.Error() + ")"
	} else if tail := lastLines(page.Text, 20); tail != "" {
		why += "; its log ends:\n" + tail
	}
	return false, s.fail(ctx, w, run, why)
}

// lost runs a step again whose lease ended without a verdict, at most
// MaxAttempts times in all; then the step fails with the reason. requeued
// says it runs again: its worktree starts nothing else before it, so the
// steps keep their order.
func (s *Service) lost(ctx context.Context, w *store.ReleaseWorktree, run store.ReleaseStepRun, why string) (requeued bool, err error) {
	if run.Attempt >= s.maxAttempts() {
		return false, s.fail(ctx, w, run, fmt.Sprintf("the runner lost the step %d times; the last time %s", run.Attempt, why))
	}
	run.Detail = ptr(clip(fmt.Sprintf("Attempt %d was lost (%s); it runs again.", run.Attempt, why)))
	run.State, run.Attempt, run.LeaseID, run.OwnerRef, run.StartedAt = StepQueued, run.Attempt+1, nil, nil, nil
	return true, s.saveStep(ctx, run)
}

// fail fails a step. When it belongs to the worktree's newest move, the
// worktree fails and the rest of that move is skipped.
func (s *Service) fail(ctx context.Context, w *store.ReleaseWorktree, run store.ReleaseStepRun, why string) error {
	if err := s.finish(ctx, run, StepFailed, why); err != nil {
		return err
	}
	if run.Generation != w.Generation || w.State == Left {
		return nil
	}
	skipped, err := s.queries().SkipQueued(ctx, store.SkipQueuedParams{
		WorktreeID: w.ID, Generation: w.Generation, Detail: clip("Skipped: " + run.Phase + "/" + run.Step + " failed."), At: s.now(),
	})
	if err != nil {
		return err
	}
	for _, sk := range skipped {
		s.stepChanged(ctx, sk)
	}
	w.State, w.Detail = Failed, ptr(clip(run.Phase+"/"+run.Step+" failed: "+why))
	return s.setWorktree(ctx, *w)
}

// finish ends a step in a final state.
func (s *Service) finish(ctx context.Context, run store.ReleaseStepRun, state, detail string) error {
	run.State, run.FinishedAt = state, ptr(s.now())
	run.Detail = nil
	if detail != "" {
		run.Detail = ptr(clip(detail))
	}
	return s.saveStep(ctx, run)
}

// saveStep stores a step run and announces it.
func (s *Service) saveStep(ctx context.Context, run store.ReleaseStepRun) error {
	run.UpdatedAt, run.Detail = s.now(), safe(run.Detail)
	if err := s.queries().UpdateStepRun(ctx, store.UpdateStepRunParams{
		ID: run.ID, State: run.State, OwnerRef: run.OwnerRef, LeaseID: run.LeaseID, Attempt: run.Attempt,
		ExitCode: run.ExitCode, OomKilled: run.OomKilled, Detail: run.Detail, StartedAt: run.StartedAt,
		FinishedAt: run.FinishedAt, UpdatedAt: run.UpdatedAt,
	}); err != nil {
		return err
	}
	s.stepChanged(ctx, run)
	return nil
}

// settle gives the worktree the state of its newest move: the phase of its
// next step, READY when every step is done, unchanged when it failed, left
// or waits for its plan.
func (s *Service) settle(ctx context.Context, w store.ReleaseWorktree) error {
	if w.State == Left || w.State == Failed || w.Planned < w.Generation {
		return nil
	}
	live, err := s.queries().ListLiveStepsOfWorktree(ctx, w.ID)
	if err != nil {
		return err
	}
	state := Ready
	for _, run := range live {
		if run.Generation == w.Generation {
			state = InDependencies
			if run.Phase == string(dsl.Checkout) {
				state = InCheckout
			}
			break
		}
	}
	if state == w.State {
		return nil
	}
	w.State, w.Detail = state, nil
	return s.setWorktree(ctx, w)
}

// unchanged says whether a dependency step can be skipped: it succeeded in
// this worktree doing what it does now, and no file its key names changed
// since that commit. A githost that cannot say runs the step.
func (s *Service) unchanged(ctx context.Context, r store.ReleaseRequest, w store.ReleaseWorktree, run store.ReleaseStepRun, step dsl.PlanStep) (bool, string, error) {
	if step.Phase != dsl.Dependencies || len(step.Key) == 0 {
		return false, "", nil
	}
	last, err := s.queries().LastGoodStep(ctx, store.LastGoodStepParams{WorktreeID: w.ID, Phase: run.Phase, Step: run.Step, Digest: run.Digest})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	if last.Sha == run.Sha {
		return true, "Skipped: it already fetched for this commit.", nil
	}
	changes, err := s.Githost.Changes(ctx, r.RepoID, run.Sha, last.Sha)
	if err != nil || changes.Truncated {
		return false, "", nil
	}
	paths := make([]string, 0, len(changes.Files))
	for _, f := range changes.Files {
		paths = append(paths, f.Path)
		if f.OldPath != nil {
			paths = append(paths, *f.OldPath)
		}
	}
	if dsl.KeyTouched(step.Key, paths) {
		return false, "", nil
	}
	return true, fmt.Sprintf("Skipped: no file of its key (%s) changed since %s, where it last fetched.", strings.Join(step.Key, ", "), short(last.Sha)), nil
}

// stepOf finds a run's step in the plan of its commit. A step that is no
// longer there, or does something else now, is an error.
func (s *Service) stepOf(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun) (dsl.PlanStep, error) {
	plan, err := s.planOf(ctx, r, run.Sha)
	if err != nil {
		return dsl.PlanStep{}, err
	}
	for _, ph := range plan.Phases {
		for _, step := range ph.Steps {
			if string(step.Phase) == run.Phase && step.Name == run.Step && dsl.StepDigest(step) == run.Digest {
				return step, nil
			}
		}
	}
	return dsl.PlanStep{}, fmt.Errorf("the plan at %s has no step %s/%s doing what it did when it was planned", short(run.Sha), run.Phase, run.Step)
}

// owedDetail says why a builtin did not run and what must run it.
func owedDetail(step dsl.PlanStep) string {
	if step.Builtin == dsl.BuiltinLockfileOrigins {
		return "Owed: qits-release checks the lockfile origins on the worktree's files, which it cannot read on the volume yet; " +
			"no build may start before it has passed (" + step.Feature + ")."
	}
	return "Owed: a builtin qits-release does itself; " + step.Feature + " brings it."
}

// bearer is anything shaped like a JWT or a commissioned qits-idp token: a
// log line or an error never carries one into a detail.
var bearer = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]*|qits_tok_[A-Za-z0-9_-]+`)

func redact(s string) string { return bearer.ReplaceAllString(s, "<redacted>") }

// lastLines is the last n lines of text.
func lastLines(text string, n int) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func int32Of(v *int) *int32 {
	if v == nil {
		return nil
	}
	n := int32(*v)
	return &n
}

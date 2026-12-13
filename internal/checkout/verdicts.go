package checkout

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// verdicts stores the build verdict of every fold commit from the steps of
// its fold worktree's newest move, ends the open verdicts of older folds,
// and has the gates read again. A verdict counts for its commit only.
func (s *Service) verdicts(ctx context.Context) error {
	q := s.queries()
	rows, err := q.ListFoldWorktrees(ctx)
	if err != nil {
		return err
	}
	var failed items
	for _, row := range rows {
		if err := s.foldVerdict(ctx, row); err != nil {
			if err := failed.add(ctx, fmt.Sprintf("the verdict of worktree %d", row.ReleaseWorktree.ID), err); err != nil {
				return err
			}
		}
	}
	if s.Gates != nil {
		if err := s.Gates.EvaluateAll(ctx); err != nil {
			return errors.Join(failed.err(), err)
		}
	}
	return failed.err()
}

// foldVerdict stores the build verdict of one fold worktree's move.
func (s *Service) foldVerdict(ctx context.Context, row store.ListFoldWorktreesRow) error {
	q := s.queries()
	w, r := row.ReleaseWorktree, row.ReleaseRequest
	steps, err := q.ListStepsOfMove(ctx, store.ListStepsOfMoveParams{WorktreeID: w.ID, Generation: w.Generation})
	if err != nil {
		return err
	}
	plan, err := s.stepsOf(ctx, r, *w.WantedSha, KindFold)
	if err != nil {
		// Without its plan nothing says which steps must pass.
		plan = nil
	}
	state, reason, stepID, detail := verdictOf(w, plan, err == nil, steps)
	cur, err := q.GetVerdict(ctx, store.GetVerdictParams{RequestID: r.ID, Sha: *w.WantedSha})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err == nil && cur.State == state && sameText(cur.Reason, reason) && sameText(cur.Detail, detail) {
		return nil
	}
	if _, err := q.UpsertVerdict(ctx, store.UpsertVerdictParams{RequestID: r.ID, Sha: *w.WantedSha, State: state, Reason: reason,
		StepRunID: stepID, Detail: detail, CreatedAt: s.now()}); err != nil {
		return err
	}
	if _, err := q.SupersedeVerdicts(ctx, store.SupersedeVerdictsParams{RequestID: r.ID, Sha: *w.WantedSha,
		Detail: "A newer fold came before a verdict.", At: s.now()}); err != nil {
		return err
	}
	return nil
}

// verdictOf reads the build verdict of a fold worktree's move. It fails
// closed: GREEN only when every step of the plan (planned, read) has a run
// of this move at the fold's commit that SUCCEEDED, or, for a dependency
// step, was SKIPPED because its key files did not change. Else: RED with
// the first failed step's reason; BLOCKED when every step that can run is
// done and one is OWED; RUNNING once a build step left the queue; WAITING
// before. A plan with no build step is GREEN once its checkout, lockfile
// origin check and dependency steps passed: Java's CI gate does not apply
// to a repository whose main declares no QA pipeline
// (CiBuildGate.java:60-66).
func verdictOf(w store.ReleaseWorktree, plan []dsl.PlanStep, planned bool, steps []store.ReleaseStepRun) (state string, reason *string, stepID *int64, detail *string) {
	for i, run := range steps {
		if run.State == StepFailed {
			why := FailStep
			if run.Failure != nil {
				why = *run.Failure
			}
			d := clip(run.Phase + "/" + run.Step + " failed: " + text(run.Detail))
			return requests.VerdictRed, &why, &steps[i].ID, &d
		}
	}
	if w.State == Failed {
		d := clip(text(w.Detail))
		return requests.VerdictRed, ptr(FailPlan), nil, &d
	}
	sha := text(w.WantedSha)
	passed, building := true, false
	var owed *store.ReleaseStepRun
	for _, step := range plan {
		i := slices.IndexFunc(steps, func(run store.ReleaseStepRun) bool {
			return run.Phase == string(step.Phase) && run.Step == step.Name
		})
		if i < 0 {
			passed = false
			continue
		}
		run := steps[i]
		switch {
		case run.Sha != sha:
			passed = false
		case run.State == StepSucceeded:
		case run.State == StepSkipped && (run.Phase == string(dsl.Dependencies) || isOriginCheck(run.Phase, run.Step) || (run.Phase == string(dsl.Build) && slices.Equal(step.CheckOutputs, []string{"cli-tapes"}))):
		case run.State == StepOwed:
			passed = false
			if owed == nil {
				owed = &steps[i]
			}
		default:
			passed = false
			if run.Phase == string(dsl.Build) && run.State != StepQueued && run.State != StepSkipped {
				building = true
			}
		}
	}
	switch {
	case planned && passed && len(plan) > 0:
		return requests.VerdictGreen, nil, nil, nil
	case owed != nil && w.State == Ready:
		why := StepOwed
		if owed.Failure != nil {
			why = *owed.Failure
		}
		d := clip(owed.Phase + "/" + owed.Step + ": " + text(owed.Detail))
		return requests.VerdictBlocked, &why, &owed.ID, &d
	case building:
		return requests.VerdictRunning, nil, nil, nil
	}
	return requests.VerdictWaiting, nil, nil, nil
}

func text(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// ErrNotRerunnable refuses a rerun of a fold whose build still runs or
// that has no fold worktree yet.
var ErrNotRerunnable = errors.New("the fold's build cannot be run again now")

// Rerun runs the build of the request's fold again (POST
// …/pipeline/QA/rerun): its fold worktree moves to the same commit once
// more. The checkout step only finds the worktree where it is, and every
// dependency step whose key did not change is skipped, so nothing is
// fetched or installed again; the build steps run anew.
func (s *Service) Rerun(ctx context.Context, requestID string) error {
	q := s.queries()
	r, err := q.GetRequest(ctx, requestID)
	if err != nil {
		return err
	}
	w, err := q.GetWorktreeByName(ctx, store.GetWorktreeByNameParams{RequestID: r.ID, Kind: KindFold, Name: r.FoldBranch})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (w.WantedSha == nil || r.MergedSha == nil || *w.WantedSha != *r.MergedSha) {
		return fmt.Errorf("%w: the fold is not checked out yet", ErrNotRerunnable)
	}
	if err != nil {
		return err
	}
	if w.State != Ready && w.State != Failed {
		return fmt.Errorf("%w: its fold worktree is %s", ErrNotRerunnable, w.State)
	}
	at := s.now()
	if err := q.RestartAttemptIfFinished(ctx, store.RestartAttemptIfFinishedParams{ID: r.ID, At: at}); err != nil {
		return err
	}
	moved, err := q.MoveWorktree(ctx, store.MoveWorktreeParams{ID: w.ID, WantedSha: w.WantedSha, UpdatedAt: at})
	if err != nil {
		return err
	}
	s.worktreeChanged(ctx, moved)
	s.Kick()
	return nil
}

// LogPage is one page of a step's log as the read API answers it.
type LogPage struct {
	StepRunID int64  `json:"stepRunId"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated"`
	Next      string `json:"next"`
	// Source is LEASE (read from qits-system now) or STORED (the tail kept
	// when the step failed, after its container went).
	Source string `json:"source"`
}

// ErrNoStep is a step run the request does not have.
var ErrNoStep = errors.New("the request has no such step run")

// ErrNoLogYet says the step has no log to read yet: it waits for its lease.
var ErrNoLogYet = errors.New("the step has no log yet")

// StepLog reads one page of a step run's log after the instant after: from
// qits-system while its lease has a container, else the tail stored when
// it failed. Every page is redacted here as well.
func (s *Service) StepLog(ctx context.Context, requestID string, stepRunID int64, after string) (LogPage, error) {
	run, err := s.queries().GetStepRun(ctx, stepRunID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && run.RequestID != requestID {
		return LogPage{}, ErrNoStep
	}
	if err != nil {
		return LogPage{}, err
	}
	stored := func() (LogPage, error) {
		if run.LogTail == nil || after != "" {
			return LogPage{StepRunID: run.ID, Source: "STORED"}, nil
		}
		return LogPage{StepRunID: run.ID, Text: *run.LogTail, Source: "STORED"}, nil
	}
	if run.LeaseID == nil {
		if run.State == StepQueued || run.State == StepStarting {
			return LogPage{}, ErrNoLogYet
		}
		return stored()
	}
	p, err := s.System.LogPage(ctx, *run.LeaseID, after)
	switch {
	case errors.Is(err, system.ErrNoLog) && (run.State == StepLeased || run.State == StepStarting):
		// Queued or granted at qits-system: no container yet. Not an error.
		return LogPage{}, ErrNoLogYet
	case errors.Is(err, system.ErrNoLog):
		return stored()
	case err != nil:
		return LogPage{}, err
	}
	return LogPage{StepRunID: run.ID, Text: redact(p.Text), Truncated: p.Truncated, Next: p.Next, Source: "LEASE"}, nil
}

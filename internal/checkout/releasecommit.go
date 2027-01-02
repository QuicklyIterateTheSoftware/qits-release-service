package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// The release commit's side of the standing checkout (qits-3545, the
// pipeline runner): a CUTTING release's commit is made in the request's
// object store by the one step of a worktree of its own,
// rel/<version>-commit, at the fold (automations.ReleaseCommitStep). Its
// token may push the fold branch alone. The service then checks the branch
// at the githost and cuts the tag (requests, commit).

// CommitRelease runs the release commit step of rel at its fold and says
// how it stands (requests.ReleaseCommitter): PhasePending while it is
// planned or runs, PhasePassed once it pushed (or found the release's own
// commit), PhaseFailed with the reason. A failed step leaves its
// worktree, so a later ask runs the step anew.
func (s *Service) CommitRelease(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) (requests.CommitOutcome, error) {
	pending := func(why string) (requests.CommitOutcome, error) {
		return requests.CommitOutcome{State: requests.PhasePending, Detail: clip(why)}, nil
	}
	if s.ToolsImage == "" {
		return requests.CommitOutcome{State: requests.PhaseFailed,
			Detail: "the release commit step cannot run: no image carries it (QITS_RELEASE_TOOLS_IMAGE is not set)"}, nil
	}
	if _, ok := release.TimeOf(rel.Version); !ok || !shaRule.MatchString(rel.FoldSha) {
		return requests.CommitOutcome{State: requests.PhaseFailed, Detail: clip(fmt.Sprintf("%q at %q is no release a step commits", rel.Version, rel.FoldSha))}, nil
	}
	w, err := s.worktree(ctx, r.ID, apigen.ReleaseWorktreeKindReleaseCommit.String(), rel.Version, dsl.ReleaseCommitWorktree(rel.Version), r.FoldBranch)
	if err != nil {
		return requests.CommitOutcome{}, err
	}
	if w.WantedSha == nil || *w.WantedSha != rel.FoldSha || w.State == Left {
		if err := s.move(ctx, w, rel.FoldSha); err != nil {
			return requests.CommitOutcome{}, err
		}
		s.Kick()
		return pending("The release commit step is planned at the fold " + short(rel.FoldSha) + ".")
	}
	if w.Planned < w.Generation {
		return pending("The release commit step is planned.")
	}
	runs, err := s.queries().ListStepsOfMove(ctx, store.ListStepsOfMoveParams{WorktreeID: w.ID, Generation: w.Generation})
	if err != nil {
		return requests.CommitOutcome{}, err
	}
	failed := func(why string) (requests.CommitOutcome, error) {
		if err := s.leave(ctx, w, "its release commit step failed"); err != nil {
			return requests.CommitOutcome{}, err
		}
		return requests.CommitOutcome{State: requests.PhaseFailed, Detail: clip(why)}, nil
	}
	for _, run := range runs {
		switch run.State {
		case apigen.ReleaseStepStateFailed.String(), apigen.ReleaseStepStateSuperseded.String(), apigen.ReleaseStepStateOwed.String():
			return failed(run.Phase + "/" + run.Step + " failed: " + failureExcerpt(run, 10))
		case apigen.ReleaseStepStateSucceeded.String(), apigen.ReleaseStepStateSkipped.String():
		default:
			return pending("The release commit step is " + strings.ToLower(run.State) + ".")
		}
	}
	return requests.CommitOutcome{State: requests.PhasePassed, Detail: "The release commit step pushed the release commit from the request's store."}, nil
}

// releaseCommitSteps is the step of a release commit worktree.
func (s *Service) releaseCommitSteps() []dsl.PlanStep {
	return []dsl.PlanStep{automations.ReleaseCommitStep(s.ToolsImage)}
}

// isReleaseCommit says whether step is the release commit step.
func isReleaseCommit(step dsl.PlanStep) bool {
	return step.Phase == dsl.Checkout && step.Owner == dsl.OwnerPlatform && step.Name == automations.ReleaseCommitStepName && step.Builtin == ""
}

// releaseCommitEnv is what the release commit step is told: the version,
// the request, the plan's edits, and where to fetch generated release-notes
// files, read from the release it commits.
func (s *Service) releaseCommitEnv(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun, step dsl.PlanStep) (map[string]string, error) {
	if !isReleaseCommit(step) {
		return nil, nil
	}
	w, err := s.queries().GetWorktree(ctx, run.WorktreeID)
	if err != nil {
		return nil, err
	}
	rel, err := s.queries().GetLatestRelease(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	var p release.Plan
	_ = json.Unmarshal(rel.Plan, &p)
	if w.Kind != apigen.ReleaseWorktreeKindReleaseCommit.String() || rel.Version != w.Name || rel.FoldSha != run.Sha || len(p.Edits) == 0 {
		return nil, fmt.Errorf("the release commit worktree %s is not the request's release %s at %s, with edits", w.Name, rel.Version, short(run.Sha))
	}
	edits, _ := json.Marshal(p.Edits)
	env := map[string]string{
		"QITS_VERSION":                rel.Version,
		automations.EnvReleaseEdits:   string(edits),
		automations.EnvReleaseRequest: r.QualifiedID,
	}
	if address := s.Platform.ReleaseCommitFilesURL(); address != "" {
		env[automations.EnvReleaseFilesURL] = address
	}
	return env, nil
}

// ErrNoReleaseCommitStep is a release-commit-files read from a caller that is
// not an active release commit step.
var ErrNoReleaseCommitStep = errors.New("no release commit step runs with this nonce")

// ReleaseCommitFiles returns the version and generated docs/release-notes/<version>/*
// files stored for the running release commit step identified by nonce (qits-6230).
func (s *Service) ReleaseCommitFiles(ctx context.Context, nonce string) (apigen.ReleaseCommitFilesDto, error) {
	if !tool.IsNonce(nonce) {
		return apigen.ReleaseCommitFilesDto{}, ErrNoReleaseCommitStep
	}
	q := s.queries()
	step, err := q.GetReleaseCommitStep(ctx, store.GetReleaseCommitStepParams{
		Nonce:        nonce,
		Phase:        string(dsl.Checkout),
		Step:         automations.ReleaseCommitStepName,
		Owner:        string(dsl.OwnerPlatform),
		WorktreeKind: apigen.ReleaseWorktreeKindReleaseCommit.String(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return apigen.ReleaseCommitFilesDto{}, ErrNoReleaseCommitStep
	}
	if err != nil {
		return apigen.ReleaseCommitFilesDto{}, err
	}
	rel, err := q.GetReleaseOfFold(ctx, store.GetReleaseOfFoldParams{RequestID: step.RequestID, FoldSha: step.Sha})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && rel.Version != step.Version) {
		return apigen.ReleaseCommitFilesDto{}, ErrNoReleaseCommitStep
	}
	if err != nil {
		return apigen.ReleaseCommitFilesDto{}, err
	}
	files := map[string]string{}
	if len(rel.GeneratedFiles) > 0 {
		if err := json.Unmarshal(rel.GeneratedFiles, &files); err != nil {
			return apigen.ReleaseCommitFilesDto{}, err
		}
	}
	return apigen.ReleaseCommitFilesDto{Version: rel.Version, Files: files}, nil
}

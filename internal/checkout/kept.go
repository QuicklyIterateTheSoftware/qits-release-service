package checkout

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"reflect"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// KeptNote starts the detail of a release's step its fold already ran.
const KeptNote = "Kept: prepared at fold "

// keptRun says whether run was kept from the release's fold.
func keptRun(run store.ReleaseStepRun) bool {
	return run.State == apigen.ReleaseStepStateSkipped.String() && strings.HasPrefix(text(run.Detail), KeptNote)
}

// keptOnRelease says whether a release in its fold's worktree may keep step
// from the fold: the submodules, the keyed dependency steps
// and the origin checks of what is committed. Not the migration check: only
// on a release (QITS_VERSION) does it compare the versions with main's,
// which the fold's run did not. Nor a dependency step without a key: nothing
// says what it left, and the move removes all but node_modules.
func keptOnRelease(step dsl.PlanStep) bool {
	return keyed(step) || dsl.IsSubmoduleStep(step) ||
		isOriginCheck(string(step.Phase), step.Name) && step.Name != migrationCheck
}

// keptFromFold answers, for each step of a release's move, why it is kept
// from its fold, "" for one that runs. Nothing is prepared again after an
// approval (qits-4251), under three conditions:
//   - the fold's worktree passed the step at the release's fold, doing what
//     it does now, since the volume was held: a volume held anew is empty;
//   - the release commit changes only the files the release's plan edits;
//   - none of them is a submodule pin, a go.mod or a lockfile, but the
//     version in the root package-lock.json (onlyVersions).
//
// THE EXCEPTION TO qits-3976. A keyed dependency step is otherwise never
// kept unseen: it runs and checks the worktree itself (depsEnv), as the
// store's record cannot see the volume. Here it is kept without that look,
// though the fold's build ran repository code in the directory since (owner
// decision 2026-12-21, qits-4251): a package that is gone fails the publish
// step, loudly, and publishes nothing wrong. It holds for a release in its
// fold's worktree and nowhere else.
//
// What cannot be read keeps nothing: the steps run.
func (s *Service) keptFromFold(ctx context.Context, r store.ReleaseRequest, w store.ReleaseWorktree, steps []dsl.PlanStep) ([]string, error) {
	kept := make([]string, len(steps))
	if !lentRelease(w) {
		return kept, nil
	}
	q := s.queries()
	rel, err := q.GetLatestRelease(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	since, err := s.heldSince(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	fold, err := q.GetFoldWorktree(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	if since == nil || rel.Version != w.Name || text(rel.ReleaseSha) != text(w.WantedSha) || fold.State != Lent || text(fold.WantedSha) != rel.FoldSha {
		return kept, nil
	}
	if since, err = s.lastNotPrepared(ctx, w, *since); err != nil {
		return nil, err
	}
	what, ok := s.onlyVersions(ctx, r, rel)
	if !ok {
		return kept, nil
	}
	runs, err := q.ListStepsOfMove(ctx, store.ListStepsOfMoveParams{WorktreeID: fold.ID, Generation: fold.Generation})
	if err != nil {
		return nil, err
	}
	for i, step := range steps {
		if !keptOnRelease(step) {
			continue
		}
		at := slices.IndexFunc(runs, func(run store.ReleaseStepRun) bool {
			return run.Phase == string(step.Phase) && run.Step == step.Name && run.Digest == dsl.StepDigest(step)
		})
		if at < 0 {
			continue
		}
		run := runs[at]
		done := run.UpdatedAt
		if run.FinishedAt != nil {
			done = *run.FinishedAt
		}
		// A SKIPPED step of a fold whose build is green was an origin check
		// or a CLI fetch another worktree of the request passed.
		if run.State != apigen.ReleaseStepStateSucceeded.String() && run.State != apigen.ReleaseStepStateSkipped.String() || done.Before(*since) {
			continue
		}
		in := ""
		if run.JobID != nil {
			in = fmt.Sprintf(" in job %d of this pipeline", *run.JobID)
		}
		kept[i] = clip(KeptNote + short(rel.FoldSha) + in + "; " + what + ".")
	}
	return kept, nil
}

// lastNotPrepared is since, or when a release's move of w's request last
// found the directory not as the fold's checkout left it (NotPreparedExit)
// if that is later: what the fold prepared before does not count.
func (s *Service) lastNotPrepared(ctx context.Context, w store.ReleaseWorktree, since time.Time) (*time.Time, error) {
	runs, err := s.queries().ListStepRuns(ctx, w.RequestID)
	if err != nil {
		return nil, err
	}
	for _, run := range runs {
		if notPrepared(run) && run.UpdatedAt.After(since) {
			since = run.UpdatedAt
		}
	}
	return &since, nil
}

// notPrepared says whether run is a release's move that ended with
// NotPreparedExit.
func notPrepared(run store.ReleaseStepRun) bool {
	return isReleaseMove(run) && run.ExitCode != nil && *run.ExitCode == dsl.NotPreparedExit
}

// onlyVersions says whether rel's commit changes nothing a prepared
// worktree depends on, and what it changes: only files its plan edits, none
// of them a pin of a dependency.
func (s *Service) onlyVersions(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) (what string, ok bool) {
	if text(rel.ReleaseSha) == rel.FoldSha {
		return "the release is tagged on the fold itself", true
	}
	paths, why := s.releaseChanges(ctx, r, rel)
	if why != "" {
		s.log().Info("a release prepares its worktree again", "request", r.QualifiedID, "version", rel.Version, "why", why)
		return "", false
	}
	return "the release commit changes only the version in " + strings.Join(paths, ", "), true
}

// releaseChanges are the files rel's commit changes since its fold, none when
// it is the fold. why is not "" when one is not a version its plan stamps, or
// when that is not known.
func (s *Service) releaseChanges(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) (paths []string, why string) {
	sha := text(rel.ReleaseSha)
	if sha == rel.FoldSha {
		return nil, ""
	}
	no := func(why string) ([]string, string) { return nil, why }
	changes, err := s.Githost.Changes(ctx, r.RepoID, sha, rel.FoldSha)
	if err != nil {
		return no("the release commit's changes could not be read: " + err.Error())
	}
	var p release.Plan
	if err := json.Unmarshal(rel.Plan, &p); err != nil || changes.Truncated {
		return no("the release commit's changes are not all known")
	}
	for _, f := range changes.Files {
		planned := slices.ContainsFunc(p.Edits, func(e release.Edit) bool { return e.Path == f.Path })
		switch {
		case !planned || f.OldPath != nil && *f.OldPath != f.Path:
			return no("the release commit changes " + f.Path + ", which its plan does not edit")
		case f.Path == "package-lock.json":
			if !s.sameButVersion(ctx, r.RepoID, sha, rel.FoldSha, f.Path) {
				return no("the release commit changes more of " + f.Path + " than its version")
			}
		case f.Gitlink() || slices.Contains(pinFiles, path.Base(f.Path)):
			return no("the release commit changes the dependencies " + f.Path + " pins")
		}
		paths = append(paths, f.Path)
	}
	return paths, ""
}

// pinFiles name what a repository depends on, by exact version.
var pinFiles = []string{"go.mod", "go.sum", "go.work", "go.work.sum", ".gitmodules", "package-lock.json", "npm-shrinkwrap.json",
	"pnpm-lock.yaml", "yarn.lock", "gradle.lockfile"}

// sameButVersion says whether the package-lock.json at a and at b differ in
// nothing but the root package's version, which the release's bump stamps.
func (s *Service) sameButVersion(ctx context.Context, repoID, a, b, file string) bool {
	read := func(sha string) map[string]any {
		content, err := s.file(ctx, repoID, sha, file)
		var doc map[string]any
		if err != nil || json.Unmarshal(content, &doc) != nil {
			return nil
		}
		delete(doc, "version")
		if packages, ok := doc["packages"].(map[string]any); ok {
			if root, ok := packages[""].(map[string]any); ok {
				delete(root, "version")
			}
		}
		return doc
	}
	at, was := read(a), read(b)
	return at != nil && was != nil && reflect.DeepEqual(at, was)
}

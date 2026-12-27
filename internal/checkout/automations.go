package checkout

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The automations' side of the standing checkout (feature qits-3378): a
// kind runs in its own worktree, auto/<kind>-<hash>, which moves only when
// the kind is owed a run (RunAutomation), never with every fold. Its steps are the
// fold's checkout and dependency steps, then the kind's run and its
// publish step (automations.Steps), in the automation phase.

// AutomationRules derive what a kind's publish step may commit.
// *automations.Service is one.
type AutomationRules interface {
	Rules(ctx context.Context, r store.ReleaseRequest, a store.ReleaseAutomation) (automations.Rules, error)
}

// RunAutomation moves the kind's worktree to sha, a new move even at the same sha,
// and answers its generation.
func (s *Service) RunAutomation(ctx context.Context, requestID, kind, sha string) (int64, error) {
	if !SafeKind(kind) || !shaRule.MatchString(sha) {
		return 0, fmt.Errorf("%q at %q is no automation run", kind, sha)
	}
	r, err := s.queries().GetRequest(ctx, requestID)
	if err != nil {
		return 0, err
	}
	if !slices.Contains(requests.GateStates, r.State) {
		return 0, fmt.Errorf("%s is %s; %w", r.QualifiedID, r.State, automations.ErrNoLandedFold)
	}
	w, err := s.worktree(ctx, r.ID, apigen.ReleaseWorktreeKindAutomation.String(), kind, dsl.AutomationWorktree(kind), r.FoldBranch)
	if err != nil {
		return 0, err
	}
	moved, err := s.queries().MoveWorktree(ctx, store.MoveWorktreeParams{ID: w.ID, WantedSha: &sha, UpdatedAt: s.now()})
	if err != nil {
		return 0, err
	}
	// qits-3982: this move is the run; a later one at its commit that nobody
	// asked for carries it on (Outcome).
	if err := s.queries().SetWorktreeAsked(ctx, store.SetWorktreeAskedParams{ID: moved.ID, AskedGeneration: &moved.Generation}); err != nil {
		return 0, err
	}
	moved.AskedGeneration = &moved.Generation
	s.worktreeChanged(ctx, moved)
	if err := s.supersede(ctx, moved, false); err != nil {
		return 0, err
	}
	s.Kick()
	return moved.Generation, nil
}

// Stop ends the live steps of the kind's worktree.
func (s *Service) Stop(ctx context.Context, requestID, kind string) error {
	w, err := s.queries().GetWorktreeByName(ctx, store.GetWorktreeByNameParams{RequestID: requestID, Kind: apigen.ReleaseWorktreeKindAutomation.String(), Name: kind})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.supersede(ctx, w, true)
}

// Outcome reads how the steps of one move of the kind's worktree ended.
func (s *Service) Outcome(ctx context.Context, requestID, kind string, generation int64) (automations.Outcome, error) {
	q := s.queries()
	r, err := q.GetRequest(ctx, requestID)
	if err != nil {
		return automations.Outcome{}, err
	}
	w, err := q.GetWorktreeByName(ctx, store.GetWorktreeByNameParams{RequestID: requestID, Kind: apigen.ReleaseWorktreeKindAutomation.String(), Name: kind})
	if err != nil {
		return automations.Outcome{}, err
	}
	if w.Generation != generation {
		if carriedOn(w, generation) {
			generation = w.Generation
		} else {
			return automations.Outcome{Done: true, Failure: &automations.Failure{Step: "the worktree", Excerpt: "it moved on to another run"}}, nil
		}
	}
	if w.Planned < generation {
		// A left worktree is never planned: the run would wait for ever
		// (qits-4020, qlana-rr-54). Asked again, it moves anew.
		if w.State == Left {
			return automations.Outcome{Done: true, Left: true}, nil
		}
		return automations.Outcome{}, nil
	}
	runs, err := q.ListStepsOfMove(ctx, store.ListStepsOfMoveParams{WorktreeID: w.ID, Generation: generation})
	if err != nil {
		return automations.Outcome{}, err
	}
	if w.State == Failed && len(runs) == 0 {
		return automations.Outcome{Done: true, Failure: &automations.Failure{Step: "the plan", Excerpt: text(w.Detail)}}, nil
	}
	var out automations.Outcome
	for _, run := range runs {
		switch run.State {
		case apigen.ReleaseStepStateFailed.String(), apigen.ReleaseStepStateSuperseded.String(), apigen.ReleaseStepStateOwed.String():
			f := &automations.Failure{Step: run.Phase + "/" + run.Step, Excerpt: lastLines(text(run.LogTail), 20)}
			if f.Excerpt == "" {
				f.Excerpt = text(run.Detail)
			}
			if run.ExitCode != nil {
				code := *run.ExitCode
				f.ExitCode = &code
			}
			if run.Failure != nil && *run.Failure == FailMemory {
				f.Reason = FailMemory
			}
			if run.State == apigen.ReleaseStepStateOwed.String() && run.Failure != nil && *run.Failure == FailBuildkit {
				// Owed a builder, not failed: the step never ran (qits-3750).
				f.Reason = automations.OwedBuildkit
			}
			if step, err := s.stepOf(ctx, r, run); err == nil {
				f.Image = step.Image
			}
			return automations.Outcome{Done: true, Failure: f}, nil
		case apigen.ReleaseStepStateSucceeded.String(), apigen.ReleaseStepStateSkipped.String():
			if run.Phase == string(dsl.Automation) && run.Owner == string(dsl.OwnerPlatform) {
				if _, publish := automations.KindOfStep(run.Step); publish {
					if sum, ok := automations.ParseSummary(text(run.LogTail)); ok {
						out.Summary = &sum
					}
				}
			}
		default:
			return automations.Outcome{}, nil
		}
	}
	out.Done = true
	return out, nil
}

// carriedOn says whether the newest move of w carries on the run asked at
// generation: every move since was at the same commit and asked by no one
// (qits-3982). A replan moves a worktree again when this service's steps
// changed, and a request moved to another node (moveAnew, qits-3962 and
// qits-3964) moves every worktree again, any number of times. Read as the
// end of the run, each failed its automation and rejected the request
// (qdeps-rr-33, qtogs-rr-19 and qstts-rr-18 on 2026-12-16), though the next
// move ran it to success. A run asked since (RunAutomation) ends it.
func carriedOn(w store.ReleaseWorktree, generation int64) bool {
	if w.Generation < generation {
		return false
	}
	if w.AskedGeneration != nil {
		return *w.AskedGeneration == generation
	}
	// A run asked before asked_generation was kept: one replan.
	return w.ReplannedFrom != nil && *w.ReplannedFrom == w.Generation-1 && generation == *w.ReplannedFrom
}

// CheckedOutputs are the output kinds the fold's build checks.
func (s *Service) CheckedOutputs(ctx context.Context, r store.ReleaseRequest, sha string) ([]string, error) {
	plan, err := s.planOf(ctx, r, sha)
	if err != nil {
		return nil, err
	}
	var kinds []string
	for _, ph := range plan.Phases {
		for _, st := range ph.Steps {
			kinds = append(kinds, st.CheckOutputs...)
		}
	}
	return kinds, nil
}

// filterAutomationBaseSteps omits the repository's dependencies phase for
// Bump automations (dependency-bump, estate-pins) and the kinds with no run
// step (memory-limit, qits-3831): they only edit manifests, lockfiles,
// gitlinks or a deployment file's memory: line and never run repository
// builds or tests. Running
// the repository's dependencies step beforehand tries to resolve the OLD
// un-bumped pins, deadlocking whenever a pinned version was GC'd from the
// registry (qits-3833).
//
// It omits the origin checks too: the bump installs nothing, and the fold
// checks the commit that ships. One after the other they took longer than most
// bumps.
func filterAutomationBaseSteps(kind string, steps []dsl.PlanStep) []dsl.PlanStep {
	k, ok := automations.KindOf(kind)
	if !ok || !k.Bump && (k.Script != "" || k.TapesKit) {
		return steps
	}
	out := make([]dsl.PlanStep, 0, len(steps))
	for _, st := range steps {
		if st.Phase == dsl.Dependencies || isOriginCheck(string(st.Phase), st.Name) {
			continue
		}
		out = append(out, st)
	}
	return out
}

// automationSteps are the steps an automation worktree runs past its
// checkout and dependency steps.
func (s *Service) automationSteps(kind string) ([]dsl.PlanStep, error) {
	if s.AutomationSteps != nil {
		if steps, ok := s.AutomationSteps(kind); ok {
			return steps, nil
		}
	}
	k, ok := automations.KindOf(kind)
	if !ok {
		return nil, fmt.Errorf("%q is no automation kind", kind)
	}
	if s.ToolsImage == "" {
		return nil, fmt.Errorf("the automation %s cannot run: no image carries its publish step (QITS_RELEASE_TOOLS_IMAGE is not set)", kind)
	}
	return automations.Steps(k, s.ToolsImage), nil
}

// automationEnv is what a kind's publish step is told: the rules and its
// branch. A run step is told nothing more than any step, but for a kind
// whose run the service plans (the dependency bump: Rules.Run).
func (s *Service) automationEnv(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun, step dsl.PlanStep) (map[string]string, error) {
	kind, publish := automations.KindOfStep(step.Name)
	k, _ := automations.KindOf(kind)
	if step.Phase != dsl.Automation || !publish && !k.RunEnv {
		return nil, nil
	}
	if s.Automations == nil {
		return nil, errors.New("no automation service derives what the publish step may commit")
	}
	rows, err := s.queries().ListAutomationsAt(ctx, store.ListAutomationsAtParams{RequestID: r.ID, Sha: run.Sha})
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(rows, func(a store.ReleaseAutomation) bool { return a.Kind == kind })
	if i < 0 {
		return nil, fmt.Errorf("no %s automation is owed at %s", kind, short(run.Sha))
	}
	rules, err := s.Automations.Rules(ctx, r, rows[i])
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errUnreachable, err)
	}
	if !publish {
		return rules.Run, nil
	}
	env := rules.Env()
	env[automations.EnvRef] = autoRef(r, kind)
	return env, nil
}

// autoRef is the kind's own branch of the request, as a ref.
func autoRef(r store.ReleaseRequest, kind string) string {
	return "refs/heads/" + requests.AutomationBranch(r, kind)
}

// gitRefsOf are the refs a step's token may push: the publish step's own
// branch, the fold branch for the release commit step (qits-3545), and
// nothing for any other step.
func gitRefsOf(r store.ReleaseRequest, step dsl.PlanStep) []string {
	if kind, publish := automations.KindOfStep(step.Name); step.Phase == dsl.Automation && publish {
		return []string{autoRef(r, kind)}
	}
	if isReleaseCommit(step) {
		return []string{"refs/heads/" + r.FoldBranch}
	}
	return []string{}
}

// freshOutputs reports the automation kinds already FRESH at (requestID, sha).
// When a check-outputs kind is already FRESH at the fold's commit, its
// automation has already verified or produced the fold's output, so QA's
// build step skips regenerating it and the check <kind> step is skipped.
func (s *Service) freshOutputs(ctx context.Context, requestID, sha string) (map[string]bool, error) {
	rows, err := s.queries().ListAutomationsAt(ctx, store.ListAutomationsAtParams{RequestID: requestID, Sha: sha})
	if err != nil {
		return nil, err
	}
	fresh := make(map[string]bool, len(rows))
	for _, a := range rows {
		if a.State == automations.Fresh {
			fresh[a.Kind] = true
		}
	}
	return fresh, nil
}

// withOutputs is a build step that declares check-outputs: as it runs:
// after its own script, each kind's script, verbatim (Java qits-1179), in
// a shell of its own, with the larger of the two memories, skipping kinds
// already FRESH at the fold's commit. The check <kind> step after it
// compares the output with the fold's.
func (s *Service) withOutputs(step dsl.PlanStep, fresh map[string]bool) dsl.PlanStep {
	if step.Phase != dsl.Build || step.Builtin != "" || len(step.CheckOutputs) == 0 {
		return step
	}
	var b strings.Builder
	b.WriteString(step.Script)
	for _, name := range step.CheckOutputs {
		if fresh[name] {
			continue
		}
		k, ok := s.kindOf(name)
		if !ok || k.Script == "" {
			continue
		}
		file := "/tmp/qits-check-" + k.Name + ".sh"
		fmt.Fprintf(&b, "\n# qits-release: check-outputs %s regenerates it (the automation's script, verbatim).\n", k.Name)
		fmt.Fprintf(&b, "cat > %s <<'QITS_CHECK_OUTPUTS_EOF'\n%s\nQITS_CHECK_OUTPUTS_EOF\nbash %s\n", file, strings.TrimRight(k.Script, "\n"), file)
		step.MemoryMB, step.LimitMB = max(step.MemoryMB, k.MemoryMB), max(step.LimitMB, k.MemoryMB)
		step.TimeoutSeconds = max(step.TimeoutSeconds, k.TimeoutSeconds)
	}
	step.Script = b.String()
	return step
}

// checkEnv is what a check <kind> step is told: its kind, and what the
// fold holds under the kind's paths, read from every page of the githost's
// listing. The references set and its PNGs' digests, when the fold has them,
// travel in variables of their own, never in the manifest, whose grammar the
// lagging release-tools binary reads (qits-4158).
func (s *Service) checkEnv(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun, step dsl.PlanStep) (map[string]string, error) {
	if step.Builtin != dsl.BuiltinCheckOutputs {
		return nil, nil
	}
	k, ok := automations.KindOf(step.Kind)
	if !ok || !k.CheckedByQA {
		return nil, fmt.Errorf("%q is no output QA checks", step.Kind)
	}
	all, err := githost.AllChanges(ctx, s.Githost, r.RepoID, run.Sha, githost.EmptyTree)
	if err != nil {
		return nil, fmt.Errorf("%w: the fold's files: %v", errUnreachable, err)
	}
	var in automations.CheckInput
	if all.Truncated {
		tree, ok := s.Githost.(treeGithost)
		if !ok {
			return nil, errors.New("the githost listed only part of the fold's files; the outputs cannot be checked")
		}
		paths, err := tree.Tree(ctx, r.RepoID, run.Sha)
		if err != nil {
			return nil, fmt.Errorf("%w: the fold's tree: %v", errUnreachable, err)
		}
		in, err = automations.ManifestFromTree(k, all, paths, func(p string) (automations.TreeFile, error) {
			return foldFile(ctx, tree, r.RepoID, run.Sha, p)
		})
		if err != nil {
			return nil, err
		}
	} else {
		in, err = automations.Manifest(k, all)
		if err != nil {
			return nil, err
		}
	}
	env := map[string]string{automations.EnvCheckKind: k.Name, automations.EnvCheckManifest: in.Manifest}
	if in.References != "" {
		env[automations.EnvCheckReferences] = in.References
	}
	if in.Digests != "" {
		env[automations.EnvCheckDigests] = in.Digests
	}
	return env, nil
}

// treeGithost is what the output check reads of a fold whose changes
// listing the githost cut short: its whole tree, and each file it must read
// by its bytes (raw, so binary ones too) and its mode (from its patch
// against the empty tree). *githost.Client is one.
type treeGithost interface {
	Tree(ctx context.Context, repoID, rev string) ([]string, error)
	Raw(ctx context.Context, repoID, rev, path string) ([]byte, error)
	Diff(ctx context.Context, repoID, commit, base, path string) (githost.FileDiff, error)
}

// foldFile is one file of the fold at sha, as the output check hashes it.
func foldFile(ctx context.Context, g treeGithost, repoID, sha, p string) (automations.TreeFile, error) {
	content, err := g.Raw(ctx, repoID, sha, p)
	if err != nil {
		return automations.TreeFile{}, fmt.Errorf("%w: %v", errUnreachable, err)
	}
	d, err := g.Diff(ctx, repoID, sha, githost.EmptyTree, p)
	if err != nil {
		return automations.TreeFile{}, fmt.Errorf("%w: %v", errUnreachable, err)
	}
	mode, err := automations.AddedMode(d)
	if err != nil {
		return automations.TreeFile{}, err
	}
	return automations.TreeFile{Mode: mode, Content: content}, nil
}

// kindOf is a kind as it runs: AutomationSteps' run step, when set, in
// place of the catalogue's script.
func (s *Service) kindOf(name string) (automations.Kind, bool) {
	k, ok := automations.KindOf(name)
	if s.AutomationSteps != nil {
		if steps, set := s.AutomationSteps(name); set && len(steps) > 0 {
			k.Script, k.MemoryMB = steps[0].Script, steps[0].MemoryMB
		}
	}
	return k, ok
}

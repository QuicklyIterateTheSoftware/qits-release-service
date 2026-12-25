package checkout

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/consistency"
	"qits.wohlben.eu/qits-release-service/internal/deployedpacts"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/parity"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// toolEnv is what a builtin that runs in a container is told beyond a
// step's environment. The pact parity check gets its counterpart: another
// repository's pacts, read here through the githost and handed over as
// JSON (parity.Encode), because the step has no token to read them. A read
// that could not be made is errUnreachable: the step waits.
func (s *Service) toolEnv(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun, step dsl.PlanStep) (map[string]string, error) {
	if step.Owner == dsl.OwnerPlatform && step.Phase == dsl.Dependencies && step.Name == dsl.DeployedPactsStep {
		release, err := s.file(ctx, r.RepoID, run.Sha, dsl.ReleasePath)
		if err != nil {
			return nil, err
		}
		facts, err := dsl.ReadRelease(release)
		if err != nil || facts.Provider == "" {
			return nil, nil
		}
		env := map[string]string{"QITS_PACT_PROVIDER": facts.Provider}
		if len(facts.FormerProviders) > 0 {
			// The script checks each name against its pattern.
			env["QITS_PACT_FORMER_PROVIDERS"] = strings.Join(facts.FormerProviders, " ")
		}
		return env, nil
	}
	if step.Builtin != dsl.BuiltinPactParity {
		return nil, nil
	}
	release, err := s.file(ctx, r.RepoID, run.Sha, dsl.ReleasePath)
	if err != nil {
		return nil, err
	}
	gated, err := parity.ReadContracts(release)
	if err != nil {
		// The step reads the same file and fails on it, saying why.
		return nil, nil
	}
	side, err := parity.Counterpart(ctx, paritySource{s}, r.ProjectID, gated)
	if err != nil {
		return nil, fmt.Errorf("%w: the pact parity check's counterpart: %v", errUnreachable, err)
	}
	if side == nil {
		return nil, nil
	}
	encoded, err := parity.Encode(*side)
	if err != nil {
		return nil, err
	}
	return map[string]string{parity.EnvCounterpart: encoded}, nil
}

// deployedPactsEnv tells a fold's declared build steps whether this platform
// once had a deployed consumer's pact for the repository (qits-4846). Until
// then go-service's tests leave an empty list be. It is told either way, so
// no image a step names can claim it. The fetch of the same fold ended before
// (keepDeployedPacts), so the build that first sees a pact is told true.
func (s *Service) deployedPactsEnv(ctx context.Context, r store.ReleaseRequest, _ store.ReleaseStepRun, step dsl.PlanStep) (map[string]string, error) {
	if step.Phase != dsl.Build || step.Owner == dsl.OwnerPlatform {
		return nil, nil
	}
	had, err := s.queries().HadDeployedPacts(ctx, r.RepoID)
	if err != nil {
		return nil, err
	}
	return map[string]string{dsl.HadDeployedPactsEnv: strconv.FormatBool(had)}, nil
}

// keepDeployedPacts records that this platform has a deployed consumer's pact
// for r's repository, when the fetch of them says so in log, its whole log,
// whatever it exited with, and on run which pacts it fetched (qits-5294).
// told says the fetch said how many there are. Only its own lines count
// (tool.BoundLines): it runs before the repository's code and in the preparer,
// where that never runs.
func (s *Service) keepDeployedPacts(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun, log string) (told bool, err error) {
	own := tool.BoundLines(log, text(run.Nonce))
	// Written for every attempt: one that did not say which pacts it got
	// leaves the set unknown, not an earlier attempt's.
	var set *string
	if d := deployedpacts.ParseSet(own); d != "" {
		set = &d
	}
	if err := s.queries().SetStepDeployedPacts(ctx, store.SetStepDeployedPactsParams{ID: run.ID, DeployedPacts: set}); err != nil {
		return false, err
	}
	n, told := deployedpacts.ParseCount(own)
	if n == 0 {
		return told, nil
	}
	return true, s.queries().AddDeployedPacts(ctx, store.AddDeployedPactsParams{RepoID: r.RepoID, SeenAt: s.now()})
}

// HostClaims is qits-deployments' host check of a deployments.yml
// (POST /deployments/api/host-claims/check, qits-4001).
type HostClaims interface {
	// CheckHostClaims answers why a deployment of declaration, the
	// deployments.yml of repository in project ("" when it is not told),
	// would be refused, in the deploy's words; none when it would deploy.
	// An error: it was not checked.
	CheckHostClaims(ctx context.Context, repository, project, declaration string) ([]string, error)
}

// hostRefusal is why the fold's deployments.yml would be refused at deploy
// for its host or its grammar (qits-4001), or "" when it would deploy or
// the fold carries none. The consistency check fails on it before any
// build, so a host another application holds stops the release request in
// QA, not its deploy after the release. qits-deployments not answering is
// errUnreachable: the step waits, it never passes unchecked.
func (s *Service) hostRefusal(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun, step dsl.PlanStep) (string, error) {
	if s.HostClaims == nil || step.Owner != dsl.OwnerPlatform || step.Builtin != dsl.BuiltinConsistency {
		return "", nil
	}
	declaration, err := s.file(ctx, r.RepoID, run.Sha, consistency.DeploymentsPath)
	if err != nil || declaration == nil {
		return "", err
	}
	project := r.ProjectID
	if slug := text(r.ProjectSlug); slug != "" {
		project = slug // as the release event names it
	}
	problems, err := s.hostProblems(ctx, text(r.RepoName), project, string(declaration))
	if err != nil {
		return "", fmt.Errorf("%w: qits-deployments' host check: %v", errUnreachable, err)
	}
	if len(problems) == 0 {
		return "", nil
	}
	return consistency.DeploymentsPath + " would be refused at deploy: " + strings.Join(problems, "; "), nil
}

// hostProblems asks the host check for a deployment in project. The project
// can only let a host pass that another project holds too, never refuse one
// (qits-4995): a refusal stands only when the check without the project
// refuses as well. A deployer that has not read of a new project yet refuses
// the project itself, and the check without it decides then.
func (s *Service) hostProblems(ctx context.Context, repository, project, declaration string) ([]string, error) {
	problems, err := s.HostClaims.CheckHostClaims(ctx, repository, project, declaration)
	if err != nil || len(problems) == 0 || project == "" {
		return problems, err
	}
	without, err := s.HostClaims.CheckHostClaims(ctx, repository, "", declaration)
	if err != nil {
		return nil, err
	}
	both := slices.DeleteFunc(problems, func(p string) bool { return !slices.Contains(without, p) })
	if len(both) > 0 {
		return both, nil
	}
	return without, nil
}

// paritySource reads the counterpart through the githost, and its open
// release requests from this service's own.
type paritySource struct{ s *Service }

func (p paritySource) File(ctx context.Context, repoID, rev, path string) ([]byte, error) {
	content, err := p.s.Githost.File(ctx, repoID, rev, path)
	if errors.Is(err, githost.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return []byte(content), nil
}

func (p paritySource) Repository(ctx context.Context, project, name string) (string, error) {
	rows, err := p.s.Githost.ProjectRepositories(ctx, project)
	if err != nil {
		return "", err
	}
	for _, row := range rows {
		if row.Name != nil && *row.Name == name && !row.Archived {
			return row.ID, nil
		}
	}
	return "", nil
}

func (p paritySource) Tags(ctx context.Context, repoID string) ([]string, error) {
	return p.s.Githost.Tags(ctx, repoID)
}

func (p paritySource) OpenFolds(ctx context.Context, repoID string) ([]parity.Fold, error) {
	rows, err := p.s.queries().ListRequestsInStates(ctx, store.ListRequestsInStatesParams{RepoID: repoID, States: requests.OpenStates})
	if err != nil {
		return nil, err
	}
	var folds []parity.Fold
	for _, r := range rows {
		if r.MergedSha != nil {
			folds = append(folds, parity.Fold{Label: r.QualifiedID, Sha: *r.MergedSha})
		}
	}
	return folds, nil
}

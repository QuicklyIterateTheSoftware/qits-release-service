package checkout

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/parity"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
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

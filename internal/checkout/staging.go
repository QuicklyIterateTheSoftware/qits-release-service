package checkout

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/publish"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The version DeclareWithRepo is told for a fold, which has none yet: it is in
// nothing the check says.
const (
	noVersion   = "2026.101.1"
	noGoVersion = "v0.20260101.1"
)

// stageFails is what a missing file means for the release.
const stageFails = `the release would get its version and then fail at "` + dsl.StageArtifactsStep + `"`

// stagingRefusal is why a release of the fold would fail after its version is
// cut (qits-5801): release.yml declares an artifact this service does not
// publish, or one whose file or SBOM is not in the repository and that no step
// of the release makes. "" when each is there. The consistency check fails on it
// before any build, as on hostRefusal. It runs nothing: a step says what it
// makes (makes: in a recipe, writes: in release-steps.yml), and is taken at its
// word. A githost that does not answer is errUnreachable: the step waits.
func (s *Service) stagingRefusal(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun, step dsl.PlanStep) (string, error) {
	if s.Releases == nil || step.Owner != dsl.OwnerPlatform || step.Builtin != dsl.BuiltinConsistency {
		return "", nil
	}
	// ask comes here again on every pass until the lease is there; what a
	// commit holds never changes.
	key := r.RepoID + "@" + run.Sha
	s.mu.Lock()
	why, known := s.staging[key]
	s.mu.Unlock()
	if known {
		return why, nil
	}
	why, err := s.readStaging(ctx, r, run.Sha)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	if s.staging == nil || len(s.staging) >= 256 {
		s.staging = map[string]string{}
	}
	s.staging[key] = why
	s.mu.Unlock()
	return why, nil
}

// readStaging is stagingRefusal of the commit sha.
func (s *Service) readStaging(ctx context.Context, r store.ReleaseRequest, sha string) (string, error) {
	release, err := s.file(ctx, r.RepoID, sha, dsl.ReleasePath)
	if err != nil || release == nil {
		return "", err // without a release.yml the step fails itself, saying so
	}
	plan, err := s.planOf(ctx, r, sha)
	if errors.Is(err, errUnreachable) {
		return "", err
	} else if err != nil {
		return err.Error(), nil // no plan, no release: this service changed since the fold was planned
	}
	tree, err := s.Releases.Tree(ctx, r.RepoID, sha)
	if err != nil {
		return "", fmt.Errorf("%w: the file tree at %s: %v", errUnreachable, short(sha), err)
	}
	return stagingProblem(plan, s.runsAtRelease, release, tree, text(r.RepoName), s.Platform.goModulePrefix(),
		func(path string) ([]byte, error) { return s.file(ctx, r.RepoID, sha, path) })
}

// runsAtRelease says whether a release runs the publish step st in its
// worktree. When a platform image builder is wired, the buildkit publish steps
// of the archetype and the repository are left out: the platform builds their
// images as IMAGE_BUILD leases (s.images, qits-3379). Its own buildkit exports
// (export sourcemaps, export daemon) run.
func (s *Service) runsAtRelease(st dsl.PlanStep) bool {
	return !st.Buildkit || st.Owner == dsl.OwnerPlatform || s.Builds == nil
}

// stagingProblem is stagingRefusal of a repository whose files at the commit
// are tree. runs is runsAtRelease; read gives one file, nil for none.
func stagingProblem(plan dsl.Plan, runs func(dsl.PlanStep) bool, release []byte, tree []string, repo, goModulePrefix string, read func(path string) ([]byte, error)) (string, error) {
	const early = "The release would get its version and then fail: "
	m, blocked, err := publish.DeclareWithRepo(release, tree, repo, noVersion, noGoVersion, goModulePrefix)
	if err != nil {
		return early + err.Error(), nil
	}
	for _, b := range blocked {
		if b.Type != "docker" || b.Reason != publish.ImageBlocked {
			return fmt.Sprintf("%srelease.yml's %s artifact %s: %s", early, b.Type, b.Name, b.Reason), nil
		}
	}
	files := map[string]bool{}
	for _, p := range tree {
		for ; p != "." && !files[p]; p = path.Dir(p) {
			files[p] = true
		}
	}
	var steps []dsl.PlanStep
	for _, ph := range plan.Phases {
		if ph.Phase == dsl.Publish {
			steps = ph.Steps
		}
	}
	var missing []lacking
	for _, a := range m.Artifacts {
		for _, n := range publish.Needs(a, dsl.VersionMark) {
			made := slices.ContainsFunc(steps, func(st dsl.PlanStep) bool { return runs(st) && leaves(st, a, n) })
			if !files[n.Path] && !made {
				missing = append(missing, lacking{a, n})
			}
		}
	}
	if len(missing) > 0 {
		// The tree leaves submodules out, and a release has their files.
		content, err := read(".gitmodules")
		if err != nil {
			return "", err
		}
		for sub := range githost.ParseGitmodules(string(content)) {
			missing = slices.DeleteFunc(missing, func(l lacking) bool { return within(l.need.Path, sub) })
		}
	}
	if len(missing) > 0 {
		return missing[0].message(plan.Archetype, steps, runs, missing[1:]), nil
	}
	for _, a := range m.Artifacts {
		if a.Type != publish.TypeGo || a.ContractKind != "" {
			continue
		}
		p := path.Join(a.Path, "go.mod")
		content, err := read(p)
		if err != nil {
			return "", err
		}
		if module := publish.ModulePath(content); module != a.Module {
			return fmt.Sprintf("%srelease.yml's go artifact %s is published as %s, and %s names the module %q.", early, a.Name, a.Module, p, module), nil
		}
	}
	return "", nil
}

// within says whether p is dir or below it.
func within(p, dir string) bool { return p == dir || strings.HasPrefix(p, dir+"/") }

// leaves says whether st says that it leaves the file n of a. A directory it
// names is there with everything in it: one export of the image's binary target
// may hold several daemons, each in a directory of its own.
func leaves(st dsl.PlanStep, a publish.Artifact, n publish.Need) bool {
	return makes(st.Makes, a, n) || slices.ContainsFunc(st.Writes, func(w string) bool {
		return within(n.Path, w) || n.Dir && within(w, n.Path)
	})
}

// makes says whether made holds the file n of a.
func makes(made []dsl.Makes, a publish.Artifact, n publish.Need) bool {
	return slices.ContainsFunc(made, func(m dsl.Makes) bool {
		switch {
		case m.Type != a.Type:
			return false
		case n.Sbom:
			return m.SbomPath(a.Path, a.Sbom) == n.Path
		case a.Type == publish.TypeGo:
			return false // its files are the tag's
		}
		return m.File == dsl.MakesDeclared || m.File != "" && within(n.Path, m.File)
	})
}

// lacking is a file a release would miss.
type lacking struct {
	artifact publish.Artifact
	need     publish.Need
}

func (l lacking) name() string { return l.artifact.Type + " artifact " + l.artifact.Name }

// message says what is missing, why, and what to add. Only the first file is
// told in full: a step's detail is short, and the others are named.
func (l lacking) message(archetype string, steps []dsl.PlanStep, runs func(dsl.PlanStep) bool, more []lacking) string {
	var b strings.Builder
	if l.need.Sbom {
		fmt.Fprintf(&b, "release.yml's %s declares sbom: %s, and no step of the release writes that file: %s. ", l.name(), l.need.Path, stageFails)
	} else {
		fmt.Fprintf(&b, "release.yml's %s needs %s, and no step of the release makes that file: %s. ", l.name(), l.need.Path, stageFails)
	}
	fmt.Fprintf(&b, "%s Write it in a publish step of %s and say so there: writes: [%s].", l.why(archetype, steps, runs), dsl.OverridesPath, l.need.Path)
	if len(more) > 0 {
		var names []string
		for _, x := range more {
			names = append(names, x.need.Path+" of the "+x.name())
		}
		b.WriteString(" Missing too: " + strings.Join(names, ", ") + ".")
	}
	return b.String()
}

// why is why no step makes the file, though one may look as if it did.
func (l lacking) why(archetype string, steps []dsl.PlanStep, runs func(dsl.PlanStep) bool) string {
	for _, st := range steps {
		if !runs(st) && leaves(st, l.artifact, l.need) {
			return fmt.Sprintf("The step %q writes it, but it has buildkit: true, and a release does not run such a step: the platform builds the images itself.", st.Name)
		}
	}
	for _, st := range steps {
		if makes(st.Replaced, l.artifact, l.need) {
			return fmt.Sprintf("The step %q of %s replaces the recipe's step of that name, which writes it.", st.Name, dsl.OverridesPath)
		}
	}
	for _, st := range steps {
		for _, m := range st.Makes {
			at := m.File
			if l.need.Sbom {
				at = m.SbomPath(l.artifact.Path, l.artifact.Sbom)
			}
			if m.Type == l.artifact.Type && at != "" && runs(st) {
				return fmt.Sprintf("The step %q writes %s instead.", st.Name, at)
			}
		}
	}
	if archetype == "" {
		return "release.yml names no archetype:, so only the repository's own steps make files."
	}
	return fmt.Sprintf("The %s recipe has no step for %s artifacts.", archetype, l.artifact.Type)
}

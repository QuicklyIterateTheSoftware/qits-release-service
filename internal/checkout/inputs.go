package checkout

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/reports"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// Every value that reaches a step's script is checked here against a strict
// pattern, and goes to the script through the environment, never into its
// text. The platform's checkout script checks them again before git sees
// them (internal/dsl/platform/checkout.sh).
var (
	branchRule  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,254}$`)
	shaRule     = regexp.MustCompile(`^[0-9a-f]{40}$`)
	nameRule    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	hostRule    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)
	kindRule    = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)
	pathRule    = regexp.MustCompile(`^/workspace/(fold|(src|auto|rel)/[A-Za-z0-9_-][A-Za-z0-9._-]{0,99})$`)
	workKeyRule = regexp.MustCompile(`^rel-[a-z0-9][a-z0-9-]{0,95}$`)
	versionRule = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	uuidRule    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// SafeBranch says whether a branch may reach a step: letters, digits, '.',
// '_', '-' and '/', no "..", "//", "/." or ".lock" segment end, not ending
// in '/' or '.'. A branch git takes but this refuses (ticket/$x) still
// folds; only its own worktree is not checked out.
func SafeBranch(b string) bool {
	return branchRule.MatchString(b) && !strings.Contains(b, "..") && !strings.Contains(b, "//") &&
		!strings.Contains(b, "/.") && !strings.HasSuffix(b, "/") && !strings.HasSuffix(b, ".") &&
		!strings.HasSuffix(b, ".lock") && !strings.Contains(b, ".lock/")
}

// SafeKind says whether an automation kind may name a worktree.
func SafeKind(k string) bool { return kindRule.MatchString(k) }

// Platform is what a step's environment derives from.
type Platform struct {
	// Domain is QITS_DOMAIN: the registry is registry.qits.<Domain>.
	Domain string
	// GoModulePrefix is what the platform's Go modules start with;
	// qits.<Domain> when empty (qits-4823).
	GoModulePrefix string
	// GithostURL is the githost's public origin, as a step reaches it; a
	// repository is <GithostURL>/git/<project>/<name>. NewPlatform derives
	// it from Domain.
	GithostURL string
}

// NewPlatform is the platform of domain: its githost is
// https://githost.qits.<domain>.
func NewPlatform(domain string) Platform {
	return Platform{Domain: domain, GithostURL: "https://githost.qits." + domain}
}

// ReportURL is where the report step of a build uploads its report: this
// service's own address, https://release.qits.<domain>, as a step reaches it
// (host: release of .config/qits/deployments.yml); "" without a domain.
func (p Platform) ReportURL() string {
	if p.Domain == "" {
		return ""
	}
	return "https://release.qits." + p.Domain + reports.Path
}

// Check says what is wrong with the platform's settings, or nil.
func (p Platform) Check() error {
	if !hostRule.MatchString(p.Domain) {
		return fmt.Errorf("QITS_DOMAIN %q is not a domain name; a step's addresses derive from it", p.Domain)
	}
	u, err := url.Parse(p.GithostURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || strings.Trim(u.Path, "/") != "" {
		return fmt.Errorf("the githost's address %q is no https origin, and a step's git sends its token over https only", p.GithostURL)
	}
	return nil
}

// goModulePrefix is the prefix of the platform's own Go modules.
func (p Platform) goModulePrefix() string {
	if p.GoModulePrefix != "" {
		return p.GoModulePrefix
	}
	return "qits." + p.Domain
}

// tellModulePrefix tells a command's environment the module prefix, only where
// it differs: without it a script derives it from the domain. It names the
// domain of the sources, so also the registry their package-locks name,
// registry.<prefix> (qits-4826).
func (p Platform) tellModulePrefix(env map[string]string) {
	if prefix := p.goModulePrefix(); prefix != "qits."+p.Domain {
		env[dsl.GoModulePrefixEnv] = prefix
	}
}

// goNoSumDB is GONOSUMDB: the modules the public checksum database is never
// asked for. The platform's own domain stays among them beside another module
// prefix, so no private name leaves the platform.
func (p Platform) goNoSumDB() string {
	if own := "qits." + p.Domain; p.goModulePrefix() != own {
		return p.goModulePrefix() + "," + own
	}
	return p.goModulePrefix()
}

// Image is where a step's image is pulled from: the registry of the
// platform before the DSL's qits/build-images/<image>.
func (p Platform) Image(image string) string { return "registry.qits." + p.Domain + "/" + image }

// RepositoryURL is the git address of a repository.
func (p Platform) RepositoryURL(project, name string) (string, error) {
	if !nameRule.MatchString(project) || !nameRule.MatchString(name) {
		return "", fmt.Errorf("the repository %s/%s has a name a git address cannot carry safely", project, name)
	}
	return strings.TrimRight(p.GithostURL, "/") + "/git/" + project + "/" + name, nil
}

// Registries are the read addresses of the platform's registries. Each
// needs a bearer, and a step has none: on a target whose node mirror routes
// them, internal/nodehome's runner puts the node's addresses (which add the
// node's bearer) in place of a lease spec's own (qits-3377). So they go in
// a container's spec, never in a command's environment, which would
// override the node's (pipeline.try).
func (p Platform) Registries() map[string]string {
	registry := "https://registry.qits." + p.Domain
	return map[string]string{
		"QITS_MAVEN_REPOSITORY_URL": registry + "/artifacts/maven/maven",
		"QITS_MAVEN_GOOGLE_URL":     registry + "/artifacts/maven/google",
		"QITS_MAVEN_CENTRAL_URL":    registry + "/artifacts/maven/central",
		"QITS_NPM_REGISTRY_URL":     registry + "/artifacts/npm/npm/",
		"QITS_NPM_PROXY_URL":        registry + "/artifacts/npm/npmjs/",
		"GOPROXY":                   registry + "/artifacts/go/go," + registry + "/artifacts/go/golang,off",
		"GONOSUMDB":                 p.goNoSumDB(),
	}
}

// CredentialKind is the idp context kind of the token of a step that
// pushes a ref, reads or publishes to the registry: its role is
// qits:ci-run, and it pushes only the git refs it is commissioned with.
// A step that only fetches from the githost gets ReadCredentialKind.
const CredentialKind = "ci-run"

// ReadCredentialKind is the idp context kind of a fetch-only step's token
// (qits-3509): its one role is qits:git:read, qits-idp takes exactly the
// project and repository claims and no git refs, and the githost lets it
// run info/refs and upload-pack on that one repository and refuses every
// push. It lives at most ReadCredentialMaxLife.
const ReadCredentialKind = "repo-read"

// ReadCredentialMaxLife is the longest expiresIn qits-idp takes for a
// repo-read token.
const ReadCredentialMaxLife = 2 * time.Hour

// fetchOnly says whether a step's token is only ever used to fetch from
// the githost: the platform's checkout and a submodule step. Each gets a
// repo-read token of its one repository, never a ci-run one.
func fetchOnly(s dsl.PlanStep) bool {
	return s.Owner == dsl.OwnerPlatform && s.Builtin == "" &&
		(dsl.IsCheckout(string(s.Phase), s.Name, string(s.Owner)) || dsl.IsSubmoduleStep(s) && s.Repository != "")
}

// credentialKindOf is the idp context kind of a step's token.
func credentialKindOf(s dsl.PlanStep) string {
	if fetchOnly(s) {
		return ReadCredentialKind
	}
	return CredentialKind
}

// getsToken says whether a step gets a token of its own (of the kind
// credentialKindOf names): the platform's checkout and submodule steps,
// whose git reaches the githost, and the platform's
// fetch of the deployed pacts (the registry reads
// them only with a bearer). Each uses it outside the volume and drops it
// before it touches the volume (internal/dsl/platform/checkout.sh,
// deployed-pacts.sh), and the release's publish artifacts step, which
// reads the volume only through a child with no token and sends only the
// copies that child checked (internal/publish). Every other step, the
// repository's own steps included, gets none.
func getsToken(s dsl.PlanStep) bool {
	if s.Owner != dsl.OwnerPlatform || s.Builtin != "" {
		return false
	}
	_, publish := automations.KindOfStep(s.Name)
	return dsl.IsCheckout(string(s.Phase), s.Name, string(s.Owner)) ||
		s.Phase == dsl.Dependencies && s.Name == dsl.DeployedPactsStep ||
		s.Phase == dsl.Automation && publish ||
		s.Phase == dsl.Publish && s.Name == dsl.PublishArtifactsStep ||
		isReleaseCommit(s) ||
		dsl.IsSubmoduleStep(s) && s.Repository != ""
}

// tokenRepository is the repository a step's token is bound to: a
// submodule step's own, else the request's.
func tokenRepository(r store.ReleaseRequest, s dsl.PlanStep) string {
	if s.Repository != "" {
		return s.Repository
	}
	return r.RepoID
}

// imageBuildOf returns the structured IMAGE_BUILD spec for a buildkit step
// that runs as a platform-owned IMAGE_BUILD lease (qits-3379, qits-3750), or
// false when the step is not a recognized platform image build.
func (s *Service) imageBuildOf(repoName string, w store.ReleaseWorktree, step dsl.PlanStep) (*system.ImageBuild, bool) {
	if !step.Buildkit || !(step.Phase == dsl.Build ||
		(step.Phase == dsl.Automation && step.Owner == dsl.OwnerPlatform) ||
		(step.Phase == dsl.Publish && step.Owner == dsl.OwnerPlatform)) {
		return nil, false
	}
	relWorktree := strings.TrimPrefix(w.Path, dsl.VolumeRoot+"/")
	if relWorktree == w.Path {
		relWorktree = ""
	}
	args := map[string]string{}
	if s.Platform.Domain != "" {
		args["QITS_DOMAIN"] = s.Platform.Domain
	}
	switch step.Name {
	case "build image":
		if repoName == "qits-build-images-oci" {
			if s.Platform.Domain != "" {
				args["CI_SLOT_IMAGE"] = "registry.qits." + s.Platform.Domain + "/qits/build-images/ci-slot:latest"
			}
			return &system.ImageBuild{
				Worktree:      relWorktree,
				Context:       ".",
				DockerfileDir: ".",
				Dockerfile:    "release-tools.Dockerfile",
				Target:        "check",
				BuildArgs:     args,
			}, true
		}
		if s.Platform.Domain != "" {
			args["GONOSUMDB"] = s.Platform.goNoSumDB()
		}
		return &system.ImageBuild{
			Worktree:   relWorktree,
			Context:    ".",
			Dockerfile: "Dockerfile",
			BuildArgs:  args,
		}, true
	case "build daemon", dsl.ExportDaemonStep:
		// No BUILDER_IMAGE (qits-3883): the Dockerfile's own inline musl
		// toolchain stage is the builder; the layer cache makes it cheap.
		return &system.ImageBuild{
			Worktree:      relWorktree,
			Context:       ".",
			DockerfileDir: "docker",
			Dockerfile:    "Dockerfile",
			Target:        "binary",
			OutputDir:     "out",
			BuildArgs:     args,
		}, true
	case dsl.ExportDaemonSbomStep:
		// No BUILDER_IMAGE (qits-3883): the Dockerfile's own inline musl
		// toolchain stage is the builder; the layer cache makes it cheap.
		// The SBOM lands where release.yml's daemon sbom: declares it,
		// which is where staging reads it (qits-3879); "out" for a plan
		// that names no directory.
		outputDir := step.OutputDir
		if outputDir == "" {
			outputDir = "out"
		}
		return &system.ImageBuild{
			Worktree:      relWorktree,
			Context:       ".",
			DockerfileDir: "docker",
			Dockerfile:    "Dockerfile",
			Target:        "sbom",
			OutputDir:     outputDir,
			BuildArgs:     args,
		}, true
	case dsl.ExportSourcemapsStep:
		return &system.ImageBuild{
			Worktree:   relWorktree,
			Context:    ".",
			Dockerfile: "Dockerfile",
			Target:     "sourcemaps",
			OutputDir:  ".qits-sourcemaps",
			BuildArgs:  args,
		}, true
	case automations.BuildStep("cli-tapes"):
		// No BUILDER_IMAGE (qits-3883): the Dockerfile's own inline musl
		// toolchain stage is the builder; the layer cache makes it cheap.
		return &system.ImageBuild{
			Worktree:      relWorktree,
			Context:       ".",
			DockerfileDir: "docker",
			Dockerfile:    "Dockerfile",
			Target:        "tapes-kit",
			OutputDir:     ".qits-tapes-kit",
			BuildArgs:     args,
		}, true
	default:
		return nil, false
	}
}

// resolveQAImageBuild resolves the Dockerfile and build args for a QA "build
// image" step (qits-3026). For go-service repositories, it supplies the shared
// embedded Dockerfile when build.dockerfile is unset and either go-service
// build options are declared or no transitional docker/Dockerfile exists in
// the checkout; otherwise it builds the declared or transitional Dockerfile on
// disk. Build args from release.yml's build: map are merged into ib.BuildArgs.
func (s *Service) resolveQAImageBuild(ctx context.Context, r store.ReleaseRequest, sha string, ib *system.ImageBuild) error {
	if ib == nil || text(r.RepoName) == "qits-build-images-oci" {
		return nil
	}
	yml, err := s.file(ctx, r.RepoID, sha, dsl.ReleasePath)
	if err != nil || yml == nil {
		return err
	}
	facts, err := dsl.ReadRelease(yml)
	if err != nil {
		return err
	}
	if facts.Archetype != dsl.GoServiceArchetype {
		return nil
	}
	decls, err := dsl.ReadImages(yml)
	if err != nil {
		return err
	}
	var b *dsl.ImageBuildDecl
	if len(decls) == 1 {
		b = decls[0].Build
	}
	if b != nil {
		if extra := b.BuildArgs(s.Platform.Domain, ""); len(extra) > 0 {
			if ib.BuildArgs == nil {
				ib.BuildArgs = map[string]string{}
			}
			maps.Copy(ib.BuildArgs, extra)
		}
		if b.Target != "" {
			ib.Target = b.Target
		}
		if b.Dockerfile != "" {
			ib.DockerfileDir = path.Dir(b.Dockerfile)
			ib.Dockerfile = path.Base(b.Dockerfile)
			ib.DockerfileContent = nil
			return nil
		}
		if b.HasGoServiceOptions() {
			ib.DockerfileDir = ""
			ib.Dockerfile = "Dockerfile"
			ib.DockerfileContent = dsl.GoServiceDockerfile
			return nil
		}
	}
	// Transitional fallback (qits-3026 Phase 1-3): use docker/Dockerfile if
	// present in the checkout, otherwise the shared embedded Dockerfile.
	disk, err := s.file(ctx, r.RepoID, sha, "docker/Dockerfile")
	if err != nil {
		return err
	}
	if disk != nil {
		ib.DockerfileDir = "docker"
		ib.Dockerfile = "Dockerfile"
		ib.DockerfileContent = nil
		return nil
	}
	ib.DockerfileDir = ""
	ib.Dockerfile = "Dockerfile"
	ib.DockerfileContent = dsl.GoServiceDockerfile
	return nil
}

// lease builds the lease of one step run: the rendered script and its
// environment, each value checked. ownerRef names the attempt, place where
// it runs (places.of).
func (s *Service) lease(r store.ReleaseRequest, v store.ReleaseVolume, w store.ReleaseWorktree,
	run store.ReleaseStepRun, step dsl.PlanStep, ownerRef, place string) (system.StepLease, error) {
	project := r.ProjectID
	if r.ProjectSlug != nil && *r.ProjectSlug != "" {
		project = *r.ProjectSlug
	}
	name := ""
	if r.RepoName != nil {
		name = *r.RepoName
	}
	repoURL, err := s.Platform.RepositoryURL(project, name)
	if err != nil {
		return system.StepLease{}, err
	}
	switch {
	case !SafeBranch(w.Branch):
		return system.StepLease{}, fmt.Errorf("the branch %q holds characters a step does not take; its worktree is not checked out", w.Branch)
	case !shaRule.MatchString(run.Sha):
		return system.StepLease{}, fmt.Errorf("%q is not a commit id", run.Sha)
	case !pathRule.MatchString(w.Path):
		return system.StepLease{}, fmt.Errorf("%q is not a worktree of the volume", w.Path)
	case !workKeyRule.MatchString(v.WorkKey):
		return system.StepLease{}, fmt.Errorf("%q is not a release work key", v.WorkKey)
	case !strings.HasPrefix(step.Image, dsl.ImagePrefix):
		return system.StepLease{}, fmt.Errorf("the image %q is not under %s", step.Image, dsl.ImagePrefix)
	}
	if ib, ok := s.imageBuildOf(name, w, step); ok {
		return system.StepLease{
			OwnerRef: ownerRef, WorkKey: v.WorkKey, ProjectID: r.ProjectID, Image: s.Platform.Image(step.Image),
			User: step.User, Env: map[string]string{}, MemoryMB: step.MemoryMB,
			Place: place, TargetID: text(v.TargetID), TimeoutSeconds: step.TimeoutSeconds,
			ImageBuild: ib, Builds: name,
		}, nil
	}
	env := s.Platform.Registries()
	env["QITS_RELEASE_STEP"] = dsl.Render(step)
	// A RELEASE lease mounts the volume at the layout's root; the pipeline
	// moves both onto the root its target names (pipeline.try).
	env[dsl.RootEnv] = dsl.VolumeRoot
	env["QITS_WORKTREE"] = w.Path
	env["QITS_DOMAIN"] = s.Platform.Domain
	s.Platform.tellModulePrefix(env)
	env["QITS_CI_REPO_NAME"] = name
	// With the name, the project's UUID says where the node git mirror's
	// objects of the repository are, which the checkout borrows (qits-3545).
	if uuidRule.MatchString(r.ProjectID) {
		env["QITS_CI_PROJECT_ID"] = r.ProjectID
	}
	env["QITS_CI_REPOSITORY_URL"] = repoURL
	env["QITS_CI_BRANCH"] = w.Branch
	env["QITS_CI_SHA"] = run.Sha
	if s.GitUnconfined && step.Phase == dsl.Checkout && step.Owner == dsl.OwnerPlatform {
		env[dsl.ConfineGitEnv] = "false"
	}
	return system.StepLease{
		OwnerRef: ownerRef, WorkKey: v.WorkKey, ProjectID: r.ProjectID, Repository: name, Image: s.Platform.Image(step.Image),
		// A build step asks the memory it declares, in MB of the release
		// pool; internal/nodehome queues the lease until that much is free.
		// Checkout and dependency steps declare none: a lease of 0 MB runs
		// at once, with internal/nodehome's fixed limit.
		User: step.User, Env: env, MemoryMB: step.MemoryMB,
		Place: place, TargetID: text(v.TargetID), TimeoutSeconds: step.TimeoutSeconds,
	}, nil
}

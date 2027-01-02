package checkout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/apkversion"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/publish"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// The release's side of the standing checkout (feature qits-3379): the
// publish phase runs in the fold's worktree, lent to the release
// (lend.go, qits-4251) and moved in place to the release commit (the fold
// branch's head, which the tag names). Its steps are the plan's checkout
// and dependency phases, of which it keeps what the fold prepared
// (kept.go), then the publish phase: the archetype's steps, with
// no token, then stage artifacts (no token) and publish artifacts (a token
// of its own). Where the release builds images from the worktree
// (SystemImageBuilds), they are built after stage artifacts and before
// publish artifacts, which stays queued until every one is BUILT and never
// runs once one FAILED (qits-3884): a failed image leaves nothing of the
// version published. Of what the fold built nothing is left but the
// installed packages. The fold's build could write the worktree, its .git
// and its submodules' too: before git runs there the platform's checkout
// puts each back to what it wrote (platform/checkout.sh, submodule.sh), and
// it runs there only once the step dropped its token. The store
// (/workspace/git) is read-only to the request's container.

// ReleaseReads are the githost reads of the publish phase.
// *githost.Client is one.
type ReleaseReads interface {
	Tree(ctx context.Context, repoID, rev string) ([]string, error)
	TagList(ctx context.Context, repoID string) ([]githost.Tag, error)
}

// rawGithost is a Githost that reads raw bytes (so binary files inside a Go
// module's testdata bind cleanly). *githost.Client is one.
type rawGithost interface {
	Raw(ctx context.Context, repoID, rev, path string) ([]byte, error)
}

// Publish runs the publish phase of a tagged release and says how it
// stands (requests.PublishPhase). Before anything runs, the tag must stand
// at the release commit, and every artifact the tag's release.yml declares
// must be one this phase publishes; else the release is BLOCKED with the
// reason, or FAILED.
func (s *Service) Publish(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease, _ release.Plan) (requests.PublishOutcome, error) {
	pending := func(why string) (requests.PublishOutcome, error) {
		return requests.PublishOutcome{State: requests.PhasePending, Detail: clip(why)}, nil
	}
	failed := func(why string) (requests.PublishOutcome, error) {
		return requests.PublishOutcome{State: requests.PhaseFailed, Detail: clip(why)}, nil
	}
	if rel.ReleaseSha == nil || rel.GoVersion == nil || s.Releases == nil || !versionRule.MatchString(rel.Version) {
		return failed("the release has no release commit to publish, or this service reads no tags")
	}
	sha := *rel.ReleaseSha
	tags, err := s.Releases.TagList(ctx, r.RepoID)
	if err != nil {
		return pending("The githost did not list the tags: " + err.Error())
	}
	if i := slices.IndexFunc(tags, func(t githost.Tag) bool { return t.Name == rel.Tag }); i < 0 || tags[i].CommitSha != sha {
		return failed("the tag " + rel.Tag + " does not stand at the release commit " + short(sha) + "; nothing is published")
	}
	m, blocked, tree, err := s.manifest(ctx, r, rel)
	if errors.Is(err, errUnreachable) {
		return pending("The githost did not answer what the tag declares: " + err.Error())
	}
	if err != nil {
		return failed(err.Error())
	}
	// Docker images go to the build lease (imagebuilds.go); everything else
	// blocked (contracts, daemon binaries, docs, link/include) stays blocked.
	images := s.imageNames(ctx, r, sha, blocked)
	var other []publish.Blocked
	for _, b := range blocked {
		if !(b.Type == "docker" && b.Reason == publish.ImageBlocked) {
			other = append(other, b)
		}
	}
	if len(other) > 0 {
		// Something no build lease can lift blocks the phase: say all of it.
		for _, name := range images {
			if !slices.ContainsFunc(blocked, func(b publish.Blocked) bool { return b.Name == name && b.Reason == publish.ImageBlocked }) {
				blocked = append(blocked, publish.Blocked{Type: "step", Name: name, Reason: publish.ImageBlocked})
			}
		}
	} else {
		blocked = nil
	}
	if len(blocked) > 0 {
		var parts []string
		for _, b := range blocked {
			parts = append(parts, strings.TrimSpace(b.Type+" "+b.Name)+": "+b.Reason)
		}
		return requests.PublishOutcome{State: requests.PhaseBlocked, Detail: clip("Nothing is published. " + strings.Join(parts, "; "))}, nil
	}
	dockerfileDir := dockerfileDirOf(tree)
	// When the builder needs the release worktree checked out on the volume
	// (SystemImageBuilds), run the release worktree's steps up to publish
	// artifacts first, then build/push the image(s), and only then publish
	// artifacts (qits-3884: imageHold keeps it queued until then).
	if len(images) > 0 && s.imageBuildsNeedWorktree() {
		w, err := s.releaseWorktree(ctx, r, rel)
		if errors.Is(err, errFoldBusy) {
			return pending("The release waits for the fold's worktree.")
		}
		if err != nil {
			return requests.PublishOutcome{}, err
		}
		if err := s.move(ctx, w, sha); err != nil {
			return requests.PublishOutcome{}, err
		}
		if w.WantedSha == nil || *w.WantedSha != sha {
			s.Kick()
			return pending("The release's worktree is checked out at " + short(sha) + ".")
		}
		before, err := s.stepsOutcome(ctx, w, m, true)
		if err != nil || before.State != requests.PhasePassed {
			return before, err
		}
		if ok, err := s.movedInPlace(ctx, &w); err != nil {
			return requests.PublishOutcome{}, err
		} else if !ok {
			return pending("The release's worktree is planned again: its fold's directory was not moved to " + short(sha) + ".")
		}
		built, state, why, err := s.images(ctx, r, rel, w.Generation, dockerfileDir, images)
		if err != nil {
			return requests.PublishOutcome{}, err
		}
		switch state {
		case ImageUnavailable:
			return requests.PublishOutcome{State: requests.PhaseBlocked, Detail: clip("Nothing is published. " + why)}, nil
		case ImageFailed:
			return failed(why)
		case ImageBuilding:
			return pending(why)
		}
		out, err := s.publishOutcomeWith(ctx, w, m)
		if err != nil || out.State != requests.PhasePassed {
			if err == nil && out.State == requests.PhasePending {
				s.Kick() // the images are built: publish artifacts may start
			}
			return out, err
		}
		out.Published = append(out.Published, built...)
		if len(m.Artifacts) == 0 {
			out.Detail = clip("Published the image(s) " + strings.Join(images, ", ") + ".")
		} else {
			out.Detail = clip(out.Detail + "; image(s) " + strings.Join(images, ", "))
		}
		return out, nil
	}
	var built []publish.Published
	if len(images) > 0 {
		var state, why string
		if built, state, why, err = s.images(ctx, r, rel, 0, dockerfileDir, images); err != nil {
			return requests.PublishOutcome{}, err
		}
		switch state {
		case ImageUnavailable:
			return requests.PublishOutcome{State: requests.PhaseBlocked, Detail: clip("Nothing is published. " + why)}, nil
		case ImageFailed:
			return failed(why)
		case ImageBuilding:
			return pending(why)
		}
	}
	if len(m.Artifacts) == 0 {
		if len(built) > 0 {
			return requests.PublishOutcome{State: requests.PhasePassed, Detail: clip("Published the image(s) " + strings.Join(images, ", ") + "."), Published: built}, nil
		}
		return requests.PublishOutcome{State: requests.PhasePassed, Detail: "Nothing to publish: the tag's release.yml declares no artifact."}, nil
	}
	w, err := s.releaseWorktree(ctx, r, rel)
	if errors.Is(err, errFoldBusy) {
		return pending("The release waits for the fold's worktree.")
	}
	if err != nil {
		return requests.PublishOutcome{}, err
	}
	if err := s.move(ctx, w, sha); err != nil {
		return requests.PublishOutcome{}, err
	}
	if w.WantedSha == nil || *w.WantedSha != sha {
		s.Kick()
		return pending("The release's worktree is checked out at " + short(sha) + ".")
	}
	out, err := s.publishOutcomeWith(ctx, w, m)
	out.Published = append(out.Published, built...)
	return out, err
}

// imageHold is the publish artifacts step's wait for the release's images
// (qits-3884): where they are built from the release worktree, run is held
// while one is not BUILT at run's generation, so a failed image leaves
// nothing of the version published. It answers ImageBuilt (or "") when run
// may start, ImageFailed when it must never run, else ImageBuilding; why says
// why. It reads only what the builder recorded, so a restart decides the same.
func (s *Service) imageHold(ctx context.Context, r store.ReleaseRequest, w store.ReleaseWorktree, run store.ReleaseStepRun) (state, why string, err error) {
	if w.Kind != apigen.ReleaseWorktreeKindRelease.String() || !isPublishArtifacts(run) || s.Releases == nil || !s.imageBuildsNeedWorktree() {
		return "", "", nil
	}
	rel, err := s.queries().GetLatestRelease(ctx, r.ID)
	if err != nil {
		return "", "", err
	}
	if rel.Version != w.Name || text(rel.ReleaseSha) != run.Sha {
		return "", "", nil // releaseEnv refuses the step, saying so
	}
	// Declared only: the wait reads no file the manifest binds (qits-4216).
	_, blocked, tree, err := s.declared(ctx, r, rel)
	if err != nil {
		return "", "", err
	}
	images := s.imageNames(ctx, r, run.Sha, blocked)
	if len(images) == 0 {
		return "", "", nil
	}
	return s.imagesStored(ctx, r, rel, run.Generation, dockerfileDirOf(tree), images)
}

// imageNames are the images a release builds: release.yml's docker
// artifacts, or, when it declares none, the publish steps that build one.
func (s *Service) imageNames(ctx context.Context, r store.ReleaseRequest, sha string, blocked []publish.Blocked) []string {
	var images []string
	for _, b := range blocked {
		if b.Type == "docker" && b.Reason == publish.ImageBlocked {
			images = append(images, b.Name)
		}
	}
	if len(images) == 0 {
		images = append(images, s.imageSteps(ctx, r, sha)...)
	}
	return images
}

// imageSboms are the SBOMs of the images a release builds (qits-3934), for
// the publish step to submit: each from its Dockerfile at the release
// commit, as the githost serves it, and the build args its build gets. An
// image whose SBOM cannot be made is logged and left out: its SBOM is no
// reason to stop the release. A githost that does not answer is an error
// (errUnreachable), so the step waits for it rather than lose the SBOM.
func (s *Service) imageSboms(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease, blocked []publish.Blocked, tree []string) ([]publish.ImageSbom, error) {
	sha := text(rel.ReleaseSha)
	names := s.imageNames(ctx, r, sha, blocked)
	if len(names) == 0 {
		return nil, nil
	}
	return s.imageSbomsOf(ctx, r.RepoID, sha, rel.Version, names, dockerfileDirOf(tree), true, false)
}

// imageSbomsOf are the SBOMs of the images names at version, from the
// Dockerfiles at sha. bare lets an image that exports its SBOM stand in
// with BareImageSbom when its Dockerfile's cannot be made; without it such
// an image is left out. legacy plans an image without a build: map by
// legacyImageSpec, as a version released before build: maps built it;
// without it such an image is plain, as this release builds it.
func (s *Service) imageSbomsOf(ctx context.Context, repoID, sha, version string, names []string, dockerfileDir string, bare, legacy bool) ([]publish.ImageSbom, error) {
	yml, err := s.file(ctx, repoID, sha, dsl.ReleasePath)
	if err != nil {
		return nil, err
	}
	facts, _ := dsl.ReadRelease(yml)
	decls, err := imageDeclsIn(yml)
	if err != nil {
		return nil, nil // the image build fails the release on it, saying so
	}
	plans, why := s.imagePlans(names, decls, version, dockerfileDir, legacy)
	if why != "" {
		return nil, nil // the image build fails the release on it, saying so
	}
	if facts.Archetype == dsl.GoServiceArchetype {
		if !legacy {
			applyGoServiceDockerfile(decls, plans)
		} else if err := s.applyLegacyGoServiceDockerfile(ctx, repoID, sha, decls, plans); err != nil {
			return nil, err
		}
	}
	appProvided := false
	if !legacy && facts.Archetype == dsl.AppArchetype {
		appProvided, _ = dsl.AppImageProvided(yml)
	}
	var out []publish.ImageSbom
	for _, pl := range plans {
		name, ib := pl.ib.Name, pl.ib
		p := path.Join(ib.DockerfileDir, ib.Dockerfile)
		content := ib.DockerfileContent
		if content == nil && appProvided {
			content = dsl.AppDockerfile
		}
		if content == nil {
			content, err = s.raw(ctx, repoID, sha, p)
			if err != nil {
				return nil, err
			}
		}
		if content == nil && legacy && ib.DockerfileDir == "" && ib.Dockerfile == "Dockerfile" {
			// Earlier versions of an app (before qits-5522) may have had their
			// own Dockerfile in docker/, else they used the platform's.
			if content, err = s.legacyAppDockerfile(ctx, repoID, sha, yml); err != nil {
				return nil, err
			}
		}
		if content == nil {
			s.log().Warn("an image's SBOM is not made: its Dockerfile is not at the release commit", "image", name, "dockerfile", p, "version", version)
			continue
		}
		doc, err := publish.DockerfileSbom(name, version, content, imageBuildArgs(s.Platform, ib.BuildArgs))
		if err != nil && pl.sbomPath != "" && bare {
			// The exported file is the SBOM; the stand-in only keeps the
			// manifest one an older publish step takes.
			doc, err = publish.BareImageSbom(name, version)
		}
		if err != nil {
			s.log().Warn("an image's SBOM is not made", "image", name, "dockerfile", p, "version", version, "error", err)
			continue
		}
		// An image that exports its SBOM (sbom-target, qits-3883) names the
		// file the export wrote in the release worktree: the publish step
		// submits it, and the Dockerfile's document when it is not there.
		out = append(out, publish.ImageSbom{Name: name, Sbom: doc, Path: pl.sbomPath})
	}
	return out, nil
}

// legacyAppDockerfile is the Dockerfile an earlier app release was built from
// at sha when none exists at root: its own docker/Dockerfile (pre-qits-5522),
// else the platform's dsl.AppDockerfile.
func (s *Service) legacyAppDockerfile(ctx context.Context, repoID, sha string, yml []byte) ([]byte, error) {
	ok, err := dsl.AppImageProvided(yml)
	if err != nil || !ok {
		return nil, nil
	}
	if disk, err := s.raw(ctx, repoID, sha, "docker/Dockerfile"); err != nil || disk != nil {
		return disk, err
	}
	return dsl.AppDockerfile, nil
}

// imageSteps names the publish steps that build an image. Platform-owned
// BuildKit exports (export daemon, export daemon sbom, export sourcemaps) run
// in the release worktree (runsAtRelease) and push no image; the daemon
// archetype's publish daemon exports a daemon binary rather than an image
// (qits-6065).
func (s *Service) imageSteps(ctx context.Context, r store.ReleaseRequest, sha string) []string {
	plan, err := s.planOf(ctx, r, sha)
	if err != nil {
		return nil
	}
	var names []string
	for _, ph := range plan.Phases {
		for _, st := range ph.Steps {
			if ph.Phase == dsl.Publish && st.Buildkit && st.Owner != dsl.OwnerPlatform &&
				!(st.Owner == dsl.OwnerArchetype && st.Name == "publish daemon") {
				names = append(names, st.Name)
			}
		}
	}
	return names
}

// publishOutcomeWith reads how the steps of the release worktree's move
// stand, for the release manifest m: a publish artifacts summary is
// required when m declares an artifact.
func (s *Service) publishOutcomeWith(ctx context.Context, w store.ReleaseWorktree, m publish.Manifest) (requests.PublishOutcome, error) {
	return s.stepsOutcome(ctx, w, m, false)
}

// isPublishArtifacts says whether run is the platform's publish artifacts
// step, the one that holds a token and publishes.
func isPublishArtifacts(run store.ReleaseStepRun) bool {
	return run.Phase == string(dsl.Publish) && run.Step == dsl.PublishArtifactsStep && run.Owner == string(dsl.OwnerPlatform)
}

// stepsOutcome is publishOutcomeWith, or, when beforePublish, how the steps
// before publish artifacts stand: PASSED once every one of them passed, which
// is when a release's images are built (qits-3884).
func (s *Service) stepsOutcome(ctx context.Context, w store.ReleaseWorktree, m publish.Manifest, beforePublish bool) (requests.PublishOutcome, error) {
	needSummary := len(m.Artifacts) > 0
	w, err := s.queries().GetWorktree(ctx, w.ID)
	if err != nil {
		return requests.PublishOutcome{}, err
	}
	if w.Planned < w.Generation {
		return requests.PublishOutcome{State: requests.PhasePending, Detail: "The publish phase's steps are planned."}, nil
	}
	runs, err := s.queries().ListStepsOfMove(ctx, store.ListStepsOfMoveParams{WorktreeID: w.ID, Generation: w.Generation})
	if err != nil {
		return requests.PublishOutcome{}, err
	}
	if w.State == Failed && len(runs) == 0 {
		return requests.PublishOutcome{State: requests.PhaseFailed, Detail: clip("The publish phase could not be planned: " + text(w.Detail))}, nil
	}
	var summary *publish.Summary
	unread := ""
	for _, run := range runs {
		if beforePublish && isPublishArtifacts(run) {
			break
		}
		what := run.Phase + "/" + run.Step
		switch run.State {
		case apigen.ReleaseStepStateFailed.String(), apigen.ReleaseStepStateSuperseded.String():
			return requests.PublishOutcome{State: requests.PhaseFailed, Detail: clip(what + " failed: " + failureExcerpt(run, 10))}, nil
		case apigen.ReleaseStepStateOwed.String():
			return requests.PublishOutcome{State: requests.PhaseBlocked, Detail: clip(what + ": " + text(run.Detail))}, nil
		case apigen.ReleaseStepStateSucceeded.String(), apigen.ReleaseStepStateSkipped.String():
			if isPublishArtifacts(run) {
				if sum, ok := publish.ParseSummary(text(run.LogTail)); ok {
					summary = &sum
				} else if d := text(run.Detail); strings.HasPrefix(d, LogUnreadNote) {
					unread = d
				}
			}
		default:
			return requests.PublishOutcome{State: requests.PhasePending, Detail: clip(what + " is " + strings.ToLower(run.State) + ".")}, nil
		}
	}
	if beforePublish {
		return requests.PublishOutcome{State: requests.PhasePassed, Detail: "The steps before publish artifacts passed."}, nil
	}
	if summary == nil {
		if !needSummary {
			return requests.PublishOutcome{State: requests.PhasePassed, Detail: "The release worktree is ready."}, nil
		}
		if unread != "" {
			// Settled by a service from before qits-5285, on its exit code.
			return requests.PublishOutcome{State: requests.PhaseFailed, Detail: clip("The publish step exited 0 and its log could not be read, and nothing says what it published; run the publish phase again. " + unread)}, nil
		}
		return requests.PublishOutcome{State: requests.PhaseFailed, Detail: "The publish step printed no summary of what it published."}, nil
	}
	var parts []string
	for _, p := range summary.Artifacts {
		part := p.Type + " " + p.Name + " " + p.Version + ": " + p.Outcome
		if p.Since != "" {
			part += " since " + p.Since
		}
		parts = append(parts, part)
	}
	return requests.PublishOutcome{State: requests.PhasePassed, Detail: clip("Published. " + strings.Join(parts, "; ")), Published: summary.Artifacts}, nil
}

// dockerfileDirOf reports the directory holding the release's Dockerfile in
// tree: "docker" when docker/Dockerfile is present and root Dockerfile is not,
// otherwise "".
func dockerfileDirOf(tree []string) string {
	hasRoot, hasDocker := false, false
	for _, p := range tree {
		switch p {
		case "Dockerfile":
			hasRoot = true
		case "docker/Dockerfile":
			hasDocker = true
		}
	}
	if !hasRoot && hasDocker {
		return "docker"
	}
	return ""
}

// manifest is what the release publishes, decided from the release
// commit's release.yml and tree as the githost serves them: never from the
// volume. Bound once per release commit and kept (cachedManifest): every
// file it binds is the commit's, which never changes.
func (s *Service) manifest(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) (publish.Manifest, []publish.Blocked, []string, error) {
	key := manifestKey(r, rel)
	s.mu.Lock()
	c, ok := s.manifests[key]
	s.mu.Unlock()
	if ok {
		return c.copy()
	}
	m, blocked, tree, err := s.declared(ctx, r, rel)
	if err != nil {
		return m, blocked, tree, err
	}
	if !onlyImagesBlocked(blocked) {
		return m, blocked, tree, nil
	}
	sha := text(rel.ReleaseSha)
	err = publish.Bind(&m, func(p string) ([]byte, error) {
		b, err := s.raw(ctx, r.RepoID, sha, p)
		if err != nil {
			return nil, fmt.Errorf("%w: %s at %s: %v", errUnreachable, p, short(sha), err)
		}
		return b, nil
	}, s.pomSource(ctx))
	m.CommitSha = sha
	m.Repository = text(r.RepoName)
	if err != nil || sha == "" {
		return m, blocked, tree, err
	}
	c = cachedManifest{m: m, blocked: blocked, tree: tree}
	s.mu.Lock()
	if s.manifests == nil || len(s.manifests) >= 64 {
		s.manifests = map[string]cachedManifest{}
	}
	s.manifests[key] = c
	s.mu.Unlock()
	return c.copy()
}

// cachedManifest is a release commit's bound manifest (manifest). Only a
// manifest bound without error is kept; its readers never change it.
type cachedManifest struct {
	m       publish.Manifest
	blocked []publish.Blocked
	tree    []string
}

// copy is c as manifest answers it: its slices the caller's own.
func (c cachedManifest) copy() (publish.Manifest, []publish.Blocked, []string, error) {
	m := c.m
	m.Artifacts = slices.Clone(c.m.Artifacts)
	return m, slices.Clone(c.blocked), slices.Clone(c.tree), nil
}

// manifestKey names everything a bound manifest is made from: the release
// commit, and what is told of it beside its files.
func manifestKey(r store.ReleaseRequest, rel store.ReleaseRelease) string {
	return strings.Join([]string{r.RepoID, text(rel.ReleaseSha), rel.Version, text(rel.GoVersion), text(r.RepoName), text(r.ProjectSlug)}, "\x00")
}

// onlyImagesBlocked says whether nothing but images blocks the release, so
// its manifest is bound.
func onlyImagesBlocked(blocked []publish.Blocked) bool {
	return !slices.ContainsFunc(blocked, func(b publish.Blocked) bool {
		return !(b.Type == "docker" && b.Reason == publish.ImageBlocked)
	})
}

// declared is manifest as release.yml declares it, unbound: two githost
// reads (release.yml and the tree), where binding reads every file the
// manifest names. For what needs only the declaration, such as the
// publish step's wait for its images (qits-4216), which runs every pass.
func (s *Service) declared(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) (publish.Manifest, []publish.Blocked, []string, error) {
	sha := text(rel.ReleaseSha)
	content, err := s.file(ctx, r.RepoID, sha, dsl.ReleasePath)
	if err != nil {
		return publish.Manifest{}, nil, nil, err
	}
	tree, err := s.Releases.Tree(ctx, r.RepoID, sha)
	if err != nil {
		return publish.Manifest{}, nil, nil, fmt.Errorf("%w: the tree at %s: %v", errUnreachable, short(sha), err)
	}
	m, blocked, err := publish.DeclareWithRepo(content, tree, text(r.RepoName), rel.Version, text(rel.GoVersion), s.Platform.goModulePrefix())
	m.ProjectSlug = strings.TrimSpace(text(r.ProjectSlug))
	return m, blocked, tree, err
}

// pomSource reads the BOMs a Maven module imports through s.Poms; nil when
// no Poms is set, so a module that needs one is refused (qits-3888). A
// repository that does not answer is errUnreachable: the read is tried
// again, never taken for an answer.
func (s *Service) pomSource(ctx context.Context) publish.PomSource {
	if s.Poms == nil {
		return nil
	}
	return func(group, artifact, version string) ([]byte, error) {
		b, err := s.Poms.Pom(ctx, group, artifact, version)
		if err != nil {
			return nil, fmt.Errorf("%w: the pom of %s:%s:%s: %v", errUnreachable, group, artifact, version, err)
		}
		return b, nil
	}
}

// raw reads one file's exact bytes at a commit (binary or text); nil when it
// is not there. Falls back to text File when Githost has no Raw method.
func (s *Service) raw(ctx context.Context, repoID, sha, path string) ([]byte, error) {
	if g, ok := s.Githost.(rawGithost); ok {
		b, err := g.Raw(ctx, repoID, sha, path)
		if errors.Is(err, githost.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %s at %s: %v", errUnreachable, path, sha, err)
		}
		return b, nil
	}
	return s.file(ctx, repoID, sha, path)
}

// noPackageArtifacts reports whether a release worktree's tag declares no
// package artifacts (maven, npm, go) and builds no image with an SBOM to
// submit (qits-3934), so stage/publish artifacts can be skipped.
func (s *Service) noPackageArtifacts(ctx context.Context, r store.ReleaseRequest, w store.ReleaseWorktree, run store.ReleaseStepRun) (bool, error) {
	if w.Kind != apigen.ReleaseWorktreeKindRelease.String() || s.Releases == nil {
		return false, nil
	}
	rel, err := s.queries().GetLatestRelease(ctx, r.ID)
	if err != nil {
		return false, err
	}
	if rel.Version != w.Name || text(rel.ReleaseSha) != run.Sha {
		return false, nil
	}
	m, err := s.releaseManifest(ctx, r, rel)
	if err != nil {
		return false, err
	}
	return len(m.Artifacts) == 0 && len(m.Images) == 0, nil
}

// BootstrapRepository builds release-tools, the image the platform's stage
// and publish steps run in, which carries this service's binary as it was
// at the qits-release version the image pins.
const BootstrapRepository = "qits-build-images-oci"

// bootstrapRelease says whether a release worktree is an image-only
// release of BootstrapRepository: no package artifact, no contract docs,
// only images, whose SBOMs are all its stage and publish steps carry.
//
// Those two steps run in the release-tools image this very release is
// about to replace. When qits-release changes the stage/publish protocol
// (qits-3934's empty staged record was the case), the steps run the old
// binary, which cannot speak it, and fail; the release fails before its
// image build, so the release-tools that would speak it is never built:
// a deadlock (025808b). So for such a release a failure of either step is
// no reason to stop it (failSoftly): the SBOMs are submitted whenever the
// binary can, and the images are built either way (qits-3941).
func (s *Service) bootstrapRelease(ctx context.Context, r store.ReleaseRequest, w store.ReleaseWorktree, run store.ReleaseStepRun) (bool, error) {
	if w.Kind != apigen.ReleaseWorktreeKindRelease.String() || s.Releases == nil || text(r.RepoName) != BootstrapRepository {
		return false, nil
	}
	rel, err := s.queries().GetLatestRelease(ctx, r.ID)
	if err != nil {
		return false, err
	}
	if rel.Version != w.Name || text(rel.ReleaseSha) != run.Sha {
		return false, nil
	}
	m, _, _, err := s.manifest(ctx, r, rel)
	if err != nil {
		return false, err
	}
	return len(m.Artifacts) == 0 && m.ContractDocs == nil, nil
}

// releaseManifest is the manifest the platform's stage and publish steps
// are told: what the tag publishes, and the SBOMs of the images it builds.
func (s *Service) releaseManifest(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) (publish.Manifest, error) {
	m, _, err := s.releaseManifestOf(ctx, r, rel, false)
	return m, err
}

// releaseManifestOf is releaseManifest, and with earlier (the publish
// step's) also the SBOMs of its images at the repository's earlier
// versions (qits-3949) and its release tags (qits-4831). dropped is the
// manifest without the SBOMs, for when the whole is more than a step is told.
func (s *Service) releaseManifestOf(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease, earlier bool) (m, dropped publish.Manifest, err error) {
	m, blocked, tree, err := s.manifest(ctx, r, rel)
	if err != nil {
		return m, m, err
	}
	if earlier {
		if m.Tags, err = s.releaseTags(ctx, r, rel); err != nil {
			return m, m, err
		}
	}
	m.Images, err = s.imageSboms(ctx, r, rel, blocked, tree)
	if err != nil || !earlier || len(m.Images) == 0 {
		return m, m, err
	}
	dropped = m
	names := s.imageNames(ctx, r, text(rel.ReleaseSha), blocked)
	m.EarlierImages = s.earlierImageSboms(ctx, r, rel, names, dockerfileDirOf(tree))
	return m, dropped, nil
}

// releaseTags are the repository's release tags as the githost lists them,
// read as the publish step is asked for and not before: a clone or a mirror
// may keep a tag that was collected (qits-4831). A list that cannot be read,
// or that lacks this release's own tag and so is not whole, is
// errUnreachable: the step waits, and no missing tag is taken for a
// collected one, nor for a standing one.
func (s *Service) releaseTags(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) ([]string, error) {
	list, err := s.Releases.TagList(ctx, r.RepoID)
	if err != nil {
		return nil, fmt.Errorf("%w: the release tags: %v", errUnreachable, err)
	}
	var tags []string
	for _, t := range list {
		if _, err := release.GoVersion(t.Name); err == nil {
			tags = append(tags, t.Name)
		}
	}
	if !slices.Contains(tags, rel.Version) {
		return nil, fmt.Errorf("%w: the release tags do not list %s", errUnreachable, rel.Version)
	}
	return tags, nil
}

// earlierImageBudget bounds the reads that make the earlier versions'
// SBOMs of one publish step's manifest. A variable so tests can shrink it.
var earlierImageBudget = 30 * time.Second

// earlierRelease is one earlier released version and the commit it tagged.
type earlierRelease struct{ version, sha string }

// earlierImageSboms are the SBOMs of the images names at the repository's
// newest publish.ImageBackfillVersions versions released before rel
// (qits-3949), for the publish step to submit where the store holds none.
// Nothing here fails the release: what cannot be read or made is logged
// and left out.
func (s *Service) earlierImageSboms(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease, names []string, dockerfileDir string) []publish.EarlierImageSbom {
	rows, err := s.queries().ListEarlierPublishedReleases(ctx, store.ListEarlierPublishedReleasesParams{
		RepoID: r.RepoID, Version: rel.Version, MaxRows: int32(2 * publish.ImageBackfillVersions),
	})
	if err != nil {
		s.log().Warn("the earlier releases are not read; their images' SBOMs are not backfilled", "request", r.ID, "version", rel.Version, "error", err)
		return nil
	}
	var earlier []earlierRelease
	for _, row := range rows {
		if row.ReleaseSha != nil && *row.ReleaseSha != "" && publish.ReleasedBefore(row.Version, rel.Version) {
			earlier = append(earlier, earlierRelease{row.Version, *row.ReleaseSha})
		}
	}
	return s.earlierImageSbomsOf(ctx, r.RepoID, earlier, names, dockerfileDir)
}

// earlierImageSbomsOf makes the SBOMs of the images names at each of
// earlier (newest first; the first publish.ImageBackfillVersions of them),
// each from the Dockerfile at its commit and the build args its build got
// there: its release.yml's build: map, or, for an image that declares none
// there, the spec legacyImageSpec says it was built with before build:
// maps (qits-3883), which nothing builds by any more. A githost that stops answering, or the budget, ends it with
// what is made.
func (s *Service) earlierImageSbomsOf(ctx context.Context, repoID string, earlier []earlierRelease, names []string, dockerfileDir string) []publish.EarlierImageSbom {
	if len(earlier) > publish.ImageBackfillVersions {
		earlier = earlier[:publish.ImageBackfillVersions]
	}
	ctx, cancel := context.WithTimeout(ctx, earlierImageBudget)
	defer cancel()
	var out []publish.EarlierImageSbom
	for _, e := range earlier {
		docs, err := s.imageSbomsOf(ctx, repoID, e.sha, e.version, names, dockerfileDir, false, true)
		if err != nil {
			s.log().Warn("the earlier versions' image SBOMs are made only in part; the rest are left for the next release", "version", e.version, "made", len(out), "error", err)
			break
		}
		for _, d := range docs {
			out = append(out, publish.EarlierImageSbom{Name: d.Name, Version: e.version, Sbom: d.Sbom})
		}
	}
	return out
}

// releaseEnv is what a step of a release worktree is told beyond any
// step's: QITS_VERSION, and the manifest for the platform's two publish
// steps.
func (s *Service) releaseEnv(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun, step dsl.PlanStep) (map[string]string, error) {
	w, err := s.queries().GetWorktree(ctx, run.WorktreeID)
	if err != nil || w.Kind != apigen.ReleaseWorktreeKindRelease.String() {
		return nil, err
	}
	rel, err := s.queries().GetLatestRelease(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	if rel.Version != w.Name || text(rel.ReleaseSha) != run.Sha {
		return nil, fmt.Errorf("the release worktree %s is not the request's release %s at %s", w.Name, rel.Version, short(run.Sha))
	}
	env := map[string]string{"QITS_VERSION": rel.Version}
	if step.Name == dsl.ReleaseMoveStepName && dsl.IsCheckout(string(step.Phase), step.Name, string(step.Owner)) {
		runs, err := s.queries().ListStepsOfMove(ctx, store.ListStepsOfMoveParams{WorktreeID: w.ID, Generation: run.Generation})
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(runs, func(o store.ReleaseStepRun) bool {
			return strings.HasPrefix(o.Step, dsl.SubmoduleStepPrefix) && o.Phase == run.Phase && keptRun(o)
		}) {
			env[dsl.SubmodulesKeptEnv] = "1"
		}
	}
	if step.Name == dsl.AppBundleStep && step.Owner == dsl.OwnerPlatform {
		// The fold's app is the release's when nothing but the version (and
		// generated docs/release-notes/<version>/* unless angular.json or
		// package.json references release-notes) changed since (qits-5522,
		// qits-6230). What cannot be read says no: the step builds the app itself.
		if files, why := s.releaseChanges(ctx, r, rel); why == "" && s.appCanReuseFold(ctx, r, rel, files) {
			env[dsl.AppFoldEnv] = rel.FoldSha
		}
	}
	// The release's Android versionCode (qits-4186): the android-app
	// archetype stamps the APK with it and publish-artifacts sends the store
	// the same number. A version that names no time inside the range has
	// none, and no step that needs it can run.
	if code, err := apkversion.FromCalver(rel.Version); err == nil {
		env[apkversion.Env] = strconv.FormatInt(code, 10)
	}
	if step.Builtin == dsl.BuiltinPublishArtifacts {
		staged, err := s.stagedOf(ctx, w, run)
		if err != nil {
			return nil, err
		}
		env[publish.EnvStaged] = staged
		earlier, err := s.earlierPublishes(ctx, w, run)
		if err != nil {
			return nil, err
		}
		if !earlier.Empty() {
			raw, _ := json.Marshal(earlier)
			env[publish.EnvEarlier] = string(raw)
		}
	}
	if step.Builtin == dsl.BuiltinStageArtifacts || step.Builtin == dsl.BuiltinPublishArtifacts {
		if lentRelease(w) {
			// The tools image's binary lags this service and takes no
			// worktree but rel/<version> (publish.volumeOf): the release's
			// move made that name a link to the fold's directory.
			env["QITS_WORKTREE"] = dsl.ReleaseWorktree(rel.Version)
		}
		m, dropped, err := s.releaseManifestOf(ctx, r, rel, step.Builtin == dsl.BuiltinPublishArtifacts)
		if err != nil {
			return nil, err
		}
		if err := publish.WriteManifestEnv(env, m); err != nil {
			if len(m.EarlierImages) == 0 {
				return nil, err
			}
			// The backfill is no reason to stop the release: it is left.
			s.log().Warn("the earlier versions' image SBOMs do not fit the manifest; they are left", "version", rel.Version, "count", len(m.EarlierImages), "error", err)
			if err := publish.WriteManifestEnv(env, dropped); err != nil {
				return nil, err
			}
		}
	}
	return env, nil
}

// appCanReuseFold reports whether AppBundleStep may reuse the fold's built app
// bundle (QITS_APP_FOLD) when the release commit changed files: allowed when
// changes consist only of dsl.AppVersionFiles plus docs/release-notes/<version>/*,
// unless angular.json or package.json references "release-notes" (in which case
// the release build must rebuild so the new release notes are bundled, qits-6230).
func (s *Service) appCanReuseFold(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease, files []string) bool {
	hasReleaseNotes := false
	for _, f := range files {
		if slices.Contains(dsl.AppVersionFiles, f) {
			continue
		}
		if release.IsReleaseNotesFile(rel.Version, f) {
			hasReleaseNotes = true
			continue
		}
		return false
	}
	if !hasReleaseNotes {
		return true
	}
	sha := text(rel.ReleaseSha)
	if sha == "" {
		return false
	}
	for _, cfg := range []string{"angular.json", "package.json"} {
		content, err := s.file(ctx, r.RepoID, sha, cfg)
		if err != nil {
			return false
		}
		if bytes.Contains(content, []byte("release-notes")) {
			return false
		}
	}
	return true
}

// Republish runs a release's publish phase again from its start: its
// worktree is left, so the next Publish moves it anew and every step runs
// again (requests.Republisher).
func (s *Service) Republish(ctx context.Context, requestID, version string) error {
	w, err := s.queries().GetWorktreeByName(ctx, store.GetWorktreeByNameParams{RequestID: requestID, Kind: apigen.ReleaseWorktreeKindRelease.String(), Name: version})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.leave(ctx, w, "its publish phase runs again")
}

// PublishAgain is Republish for a release whose publish passed and whose
// artifacts qits-artifacts does not hold (requests.ArtifactPublisher): its
// next move is one a publish was asked for, so its publish step runs too
// (published). What it built is made from the tag again.
func (s *Service) PublishAgain(ctx context.Context, requestID, version string) error {
	w, err := s.queries().GetWorktreeByName(ctx, store.GetWorktreeByNameParams{RequestID: requestID, Kind: apigen.ReleaseWorktreeKindRelease.String(), Name: version})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	next := w.Generation + 1
	if err := s.queries().SetWorktreeAsked(ctx, store.SetWorktreeAskedParams{ID: w.ID, AskedGeneration: &next}); err != nil {
		return err
	}
	return s.leave(ctx, w, "its artifacts are published again")
}

// earlierPublishes is what the earlier runs of this release's publish
// step left on record: the same request and release worktree, so the same
// version. A run that exited 0 completed the publish (its log may still
// have gone unread, when the runner dropped before it was read); a run
// that failed after uploads has their StoredPrefix lines in its log tail.
func (s *Service) earlierPublishes(ctx context.Context, w store.ReleaseWorktree, run store.ReleaseStepRun) (publish.Earlier, error) {
	var e publish.Earlier
	runs, err := s.queries().ListEarlierStepRuns(ctx, store.ListEarlierStepRunsParams{
		WorktreeID: w.ID, Phase: string(dsl.Publish), Step: dsl.PublishArtifactsStep, Owner: string(dsl.OwnerPlatform), ID: run.ID,
	})
	if err != nil {
		return e, err
	}
	for _, st := range runs {
		if st.RequestID != run.RequestID || st.Sha != run.Sha {
			continue
		}
		if st.ExitCode != nil && *st.ExitCode == 0 {
			e.Completed = true
		}
		if st.LogTail != nil && st.Nonce != nil {
			e.Stored = append(e.Stored, publish.ParseStored(tool.BoundLines(*st.LogTail, *st.Nonce))...)
		}
	}
	return e, nil
}

// stagedOf is what the stage step of run's move wrote, as recorded when it
// ended.
func (s *Service) stagedOf(ctx context.Context, w store.ReleaseWorktree, run store.ReleaseStepRun) (string, error) {
	runs, err := s.queries().ListStepsOfMove(ctx, store.ListStepsOfMoveParams{WorktreeID: w.ID, Generation: run.Generation})
	if err != nil {
		return "", err
	}
	for _, st := range runs {
		if st.Step == dsl.StageArtifactsStep && st.Phase == string(dsl.Publish) && st.Owner == string(dsl.OwnerPlatform) && st.State == apigen.ReleaseStepStateSucceeded.String() {
			if staged, ok := publish.ParseStaged(text(st.LogTail)); ok {
				raw, _ := json.Marshal(staged)
				return string(raw), nil
			}
		}
	}
	return "", errors.New("no record of what the stage step wrote")
}

// started are the states of a step that holds, or may hold, a lease.
var started = []string{apigen.ReleaseStepStateStarting.String(), apigen.ReleaseStepStateLeased.String(), apigen.ReleaseStepStateRunning.String(), apigen.ReleaseStepStateEnding.String()}

// SignWaitNote is the detail of a sign step that waits for the other
// worktrees' steps to end (qits-4187).
const SignWaitNote = "Waits for the steps of the other worktrees: the APK is signed with no other step of the request running, so none can change it while it is signed."

// volumeWindow says why run waits, "" when it may start. A release's
// files are written by its stage step and read by its publish step on the
// request's volume; between the two no other step of the request runs, so
// none can change them: the stage step waits until no step of another
// worktree holds a lease, and every step of another worktree waits from
// the stage step's start to the publish step's end. The sign step
// (qits-4187) waits likewise, and every step of another worktree waits
// while it runs: it runs in the preparer (qits-4249), where the key is,
// and no repository code may change the APK it reads and writes back.
func (s *Service) volumeWindow(ctx context.Context, r store.ReleaseRequest, w store.ReleaseWorktree, run store.ReleaseStepRun) (string, error) {
	all, err := s.queries().ListWorktrees(ctx, r.ID)
	if err != nil {
		return "", err
	}
	platformPublish := w.Kind == apigen.ReleaseWorktreeKindRelease.String() && run.Phase == string(dsl.Publish) && run.Owner == string(dsl.OwnerPlatform)
	stage := platformPublish && run.Step == dsl.StageArtifactsStep
	// qits-4187: the sign step holds the platform's key in the request's
	// container, so it starts only when no other step of the request runs.
	sign := platformPublish && run.Step == dsl.SignApkStep
	for _, o := range all {
		if o.ID == w.ID || o.State == Left {
			continue
		}
		if stage || sign {
			live, err := s.queries().ListLiveStepsOfWorktree(ctx, o.ID)
			if err != nil {
				return "", err
			}
			for _, l := range live {
				if slices.Contains(started, l.State) {
					if sign {
						return SignWaitNote, nil
					}
					return "Waits for the steps of the other worktrees: the release's files are staged and published with no other step on the volume.", nil
				}
			}
			continue
		}
		if o.Kind != apigen.ReleaseWorktreeKindRelease.String() {
			continue
		}
		runs, err := s.queries().ListStepsOfMove(ctx, store.ListStepsOfMoveParams{WorktreeID: o.ID, Generation: o.Generation})
		if err != nil {
			return "", err
		}
		staging, publishing := false, false
		for _, st := range runs {
			if st.Phase != string(dsl.Publish) || st.Owner != string(dsl.OwnerPlatform) {
				continue
			}
			if st.Step == dsl.SignApkStep && slices.Contains(started, st.State) {
				return "Waits for the release " + o.Name + " to sign its APK: no other step of the request runs while it is signed.", nil
			}
			switch st.Step {
			case dsl.StageArtifactsStep:
				staging = st.State == apigen.ReleaseStepStateSucceeded.String() || slices.Contains(started, st.State)
			case dsl.PublishArtifactsStep:
				publishing = st.State == apigen.ReleaseStepStateQueued.String() || slices.Contains(started, st.State)
			}
		}
		if staging && publishing {
			return "Waits for the release " + o.Name + " to publish: no other step runs on the volume while its files are staged.", nil
		}
	}
	return "", nil
}

package checkout

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/idptokens"
	"qits.wohlben.eu/qits-release-service/internal/publish"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-system-golib/leases"
)

// The image builds of a release (feature qits-3379; docs/release-dsl.md,
// "Image builds"). An image is not built by a repository step: a step runs the
// repository's code and must hold no push credential. The platform builds it
// in a platform-owned IMAGE_BUILD lease of qits-system, with BuildKit outside
// every step container, and passes push auth only to the runner's private
// DOCKER_CONFIG (never as a --secret to Dockerfile RUN steps).

// ImageBuild is one image to build: what this service asks of the build
// lease.
type ImageBuild struct {
	// RequestID and Version name the release; WorkKey is the request's
	// volume key, whose memory the build counts against.
	RequestID, WorkKey, Version string
	// Generation is the release worktree's move generation; a Republish bumps
	// it so a retried image build gets a fresh lease.
	Generation int64
	// Tag is the tag pushed; empty means Version. A moving tag such as
	// "latest" is part of the build's key, so a later release of the same
	// request pushes it again (qits-3882).
	Tag string
	// ProjectID and Repository name the githost repository; Sha the release
	// commit.
	ProjectID, Repository, Sha string
	// Worktree is the release worktree's path relative to the volume root
	// (e.g. "rel/2026.1211.1").
	Worktree string
	// Name is the image (release.yml's docker name, or the step that
	// builds it); DockerfileDir, Dockerfile, and Target locate the build
	// target in the tree.
	Name, DockerfileDir, Dockerfile, Target string
	// BuildArgs are extra Dockerfile build args beyond QITS_DOMAIN and GONOSUMDB.
	BuildArgs map[string]string
	// MemoryMB is what the build asks of the release memory; TimeoutSeconds
	// bounds the build lease.
	MemoryMB       int
	TimeoutSeconds int
}

// The states of an image build.
const (
	ImageUnavailable = "UNAVAILABLE"
	ImageBuilding    = "BUILDING"
	ImageBuilt       = "BUILT"
	ImageFailed      = "FAILED"
)

// ImageState is how one image build stands, and why.
type ImageState struct {
	State, Detail, Digest string
}

// ImageBuilds runs the image builds of releases. Build is asked again on
// every pass with the same ImageBuild and answers how it stands; it is
// idempotent per (RequestID, Version, Generation, Name).
type ImageBuilds interface {
	Build(ctx context.Context, b ImageBuild) (ImageState, error)
}

// worktreeImageBuilds is an optional capability of an ImageBuilds whose
// leases build from the request's checked-out release worktree on the volume.
// Such a release's publish artifacts step waits for its images (qits-3884),
// and Stored is how it reads them without starting or following a lease.
type worktreeImageBuilds interface {
	NeedsWorktree() bool
	// Stored answers the outcome recorded for b (BUILT or FAILED), or an
	// empty State while none is: it never starts or follows a lease.
	Stored(ctx context.Context, b ImageBuild) (ImageState, error)
}

// NoImageBuilds is the builder when no SystemImageBuilds is configured:
// every image is unavailable, with the reason.
type NoImageBuilds struct{}

// Build answers unavailable.
func (NoImageBuilds) Build(context.Context, ImageBuild) (ImageState, error) {
	return ImageState{State: ImageUnavailable, Detail: publish.ImageBlocked}, nil
}

// SystemImageBuilds runs a release's image builds as platform-owned
// IMAGE_BUILD leases in qits-system (qits-3379).
type SystemImageBuilds struct {
	System      system.System
	Credentials Credentials
	Platform    Platform
	Log         *slog.Logger
	// Image is the buildctl client image (under qits/build-images/); defaults
	// to dsl.DefaultImage when empty.
	Image string
	// Pin, when set, resolves Image to a pinned digest for the request.
	Pin func(ctx context.Context, requestID, image string) (string, error)
	// DB keeps each image build's lease, push token and outcome
	// (qits-3882): a restart follows the lease or answers the outcome
	// instead of building a pushed image again. Nil keeps them in memory.
	DB *db.Pool

	mu   sync.Mutex
	runs map[string]*imageRun
}

type imageRun struct {
	leaseID      string
	credentialID string
	state        ImageState
}

// NeedsWorktree reports that SystemImageBuilds builds from the request's
// release worktree on the work volume, so checkout and pre-image publish steps
// run before the IMAGE_BUILD lease starts.
func (*SystemImageBuilds) NeedsWorktree() bool { return true }

// Stored answers b's recorded outcome, BUILT or FAILED, from memory or the
// database, and an empty State while there is none (qits-3884). It starts and
// follows nothing: Build does.
func (sb *SystemImageBuilds) Stored(ctx context.Context, b ImageBuild) (ImageState, error) {
	ownerRef := imageBuildOwnerRef(b)
	sb.mu.Lock()
	run := sb.runs[ownerRef]
	sb.mu.Unlock()
	if run != nil && (run.state.State == ImageBuilt || run.state.State == ImageFailed) {
		return run.state, nil
	}
	if sb.DB == nil {
		return ImageState{}, nil
	}
	row, err := store.Open(sb.DB).GetImageBuild(ctx, ownerRef)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ImageState{}, nil
	case err != nil:
		return ImageState{}, err
	case row.State == ImageBuilt || row.State == ImageFailed:
		return ImageState{State: row.State, Detail: row.Detail, Digest: row.Digest}, nil
	}
	return ImageState{}, nil
}

// imageBuildOwnerRef is a deterministic, qits-system-safe owner ref for one
// image of one release generation.
func imageBuildOwnerRef(b ImageBuild) string {
	key := fmt.Sprintf("%s\x00%s\x00%d\x00%s", b.RequestID, b.Version, b.Generation, b.Name)
	if b.Tag != "" && b.Tag != b.Version {
		key += "\x00" + b.Tag // qits-3882; versioned builds keep their key
	}
	h := sha256.Sum256([]byte(key))
	return "img-" + hex.EncodeToString(h[:8])
}

// imageBuildTokenLife bounds a commissioned image-push token.
const imageBuildTokenLife = 2 * time.Hour

// Build advances one release image build via an IMAGE_BUILD lease in
// qits-system.
func (sb *SystemImageBuilds) Build(ctx context.Context, b ImageBuild) (ImageState, error) {
	if sb.System == nil || sb.Credentials == nil || sb.Platform.Domain == "" {
		return ImageState{State: ImageUnavailable, Detail: "image builds are not configured on this service"}, nil
	}
	if b.WorkKey == "" || b.Worktree == "" || b.Name == "" || b.Version == "" {
		return ImageState{State: ImageFailed, Detail: "incomplete image build specification"}, nil
	}
	ownerRef := imageBuildOwnerRef(b)
	sb.mu.Lock()
	if sb.runs == nil {
		sb.runs = map[string]*imageRun{}
	}
	run := sb.runs[ownerRef]
	if run != nil && (run.state.State == ImageBuilt || run.state.State == ImageFailed) {
		st := run.state
		sb.mu.Unlock()
		return st, nil
	}
	var leaseID, credID string
	if run != nil {
		leaseID, credID = run.leaseID, run.credentialID
	}
	sb.mu.Unlock()

	// The stored build is the authority (qits-3882): the memory is empty
	// after a restart.
	if sb.DB != nil {
		row, err := store.Open(sb.DB).GetImageBuild(ctx, ownerRef)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return ImageState{}, err
		case row.State == ImageBuilt || row.State == ImageFailed:
			st := ImageState{State: row.State, Detail: row.Detail, Digest: row.Digest}
			sb.recordTerminal(ownerRef, st)
			return st, nil
		case row.LeaseID != nil:
			leaseID, credID = *row.LeaseID, ""
			if row.CredentialID != nil {
				credID = *row.CredentialID
			}
		}
	}

	var l system.Lease
	var found bool
	var err error
	if leaseID != "" {
		l, found, err = sb.System.Step(ctx, leaseID)
		if err != nil {
			return ImageState{}, err
		}
		// A lease ended elsewhere answers no outcome: find or start another.
		found = found && l.State != system.Ended
	}
	if !found {
		l, found, err = sb.System.FindStep(ctx, ownerRef)
		if err != nil {
			return ImageState{}, err
		}
		if found && l.ID != leaseID {
			if err := sb.storeLease(ctx, b, ownerRef, l.ID, ""); err != nil {
				return ImageState{}, err
			}
		}
	}
	if found {
		return sb.followLease(ctx, b, ownerRef, credID, l)
	}
	if credID != "" {
		// The lease that held it is gone.
		sb.Credentials.Delete(ctx, credID)
	}
	return sb.startLease(ctx, ownerRef, b)
}

func (sb *SystemImageBuilds) followLease(ctx context.Context, b ImageBuild, ownerRef, credID string, l system.Lease) (ImageState, error) {
	switch l.State {
	case system.Queued, system.Granted, system.Running, system.Ending:
		sb.mu.Lock()
		if sb.runs[ownerRef] == nil {
			sb.runs[ownerRef] = &imageRun{leaseID: l.ID, credentialID: credID}
		} else {
			sb.runs[ownerRef].leaseID = l.ID
		}
		sb.mu.Unlock()
		return ImageState{State: ImageBuilding, Detail: "lease " + l.ID + " is " + strings.ToLower(l.State)}, nil
	case system.Exited:
		var detail string
		ok := l.ExitCode != nil && *l.ExitCode == 0
		if !ok {
			code := -1
			if l.ExitCode != nil {
				code = *l.ExitCode
			}
			detail = fmt.Sprintf("image build lease %s exited with %d", l.ID, code)
			if l.OOMKilled {
				detail += " (OOM killed)"
			}
			if page, perr := sb.System.LogPage(ctx, l.ID, ""); perr == nil && page.Text != "" {
				if tail := lastLines(logTail(page.Text), 10); tail != "" {
					detail += ": " + tail
				}
			}
		}
		st := ImageState{State: ImageFailed, Detail: clip(detail)}
		if ok {
			st = ImageState{State: ImageBuilt, Digest: l.Digest}
		}
		// Stored before the lease ends (qits-3882): an ended lease is no
		// longer found.
		if err := sb.finish(ctx, b, ownerRef, l.ID, st); err != nil {
			return ImageState{}, err
		}
		sb.cleanup(ctx, l.ID, ReasonExited, credID)
		sb.recordTerminal(ownerRef, st)
		return st, nil
	case system.Failed:
		detail := l.Detail
		if detail == "" {
			detail = "image build lease " + l.ID + " failed"
		}
		st := ImageState{State: ImageFailed, Detail: clip(detail)}
		if err := sb.finish(ctx, b, ownerRef, l.ID, st); err != nil {
			return ImageState{}, err
		}
		sb.cleanup(ctx, l.ID, ReasonFailed, credID)
		sb.recordTerminal(ownerRef, st)
		return st, nil
	default:
		return ImageState{State: ImageBuilding, Detail: "lease " + l.ID + " is " + strings.ToLower(l.State)}, nil
	}
}

func (sb *SystemImageBuilds) startLease(ctx context.Context, ownerRef string, b ImageBuild) (ImageState, error) {
	img := sb.Image
	if img == "" {
		img = dsl.DefaultImage
	}
	if sb.Pin != nil {
		pinned, err := sb.Pin(ctx, b.RequestID, img)
		if err != nil {
			return ImageState{}, err
		}
		img = pinned
	}
	img = sb.Platform.Image(img)

	claims := map[string]string{"project": b.ProjectID, "repository": b.Repository}
	life := min(imageBuildTokenLife, idptokens.MaxExpiresIn)
	// ContextID uses "img-" (not "rel-") so Service.revoke's step-token sweep
	// does not revoke an active image-build push token while it is building.
	issued, err := sb.Credentials.Commission(ctx, CredentialKind, ownerRef, claims, nil, life)
	if err != nil {
		return ImageState{}, err
	}
	host := "registry.qits." + sb.Platform.Domain
	authJSON, _ := json.Marshal(map[string]any{
		"auths": map[string]any{
			host: map[string]string{
				"auth": base64.StdEncoding.EncodeToString([]byte("token:" + issued.Token)),
			},
		},
	})
	dockerfile := b.Dockerfile
	if dockerfile == "" {
		dockerfile = "Dockerfile"
	}
	mem := b.MemoryMB
	if mem <= 0 {
		mem = DefaultImageBuildMB
	}
	timeout := b.TimeoutSeconds
	if timeout <= 0 {
		timeout = 3600
	}
	tag := b.Tag
	if tag == "" {
		tag = b.Version
	}
	ref := host + "/" + b.Name + ":" + tag
	args := imageBuildArgs(sb.Platform.Domain, b.BuildArgs)
	ib := &leases.ImageBuild{
		Worktree:      b.Worktree,
		Context:       ".",
		DockerfileDir: b.DockerfileDir,
		Dockerfile:    dockerfile,
		Target:        b.Target,
		Image:         ref,
		Push:          true,
		BuildArgs:     args,
	}
	got, err := sb.System.StartStep(ctx, system.StepLease{
		OwnerRef:       ownerRef,
		WorkKey:        b.WorkKey,
		ProjectID:      b.ProjectID,
		Image:          img,
		User:           dsl.DefaultUser,
		Env:            map[string]string{"QITS_IMAGE_BUILD_REGISTRY_AUTH": string(authJSON)},
		MemoryMB:       mem,
		TimeoutSeconds: timeout,
		ImageBuild:     ib,
	})
	if system.Exists(err) {
		sb.Credentials.Delete(ctx, issued.TokenID)
		foundLease, found, ferr := sb.System.FindStep(ctx, ownerRef)
		if ferr != nil {
			return ImageState{}, ferr
		}
		if found {
			if err := sb.storeLease(ctx, b, ownerRef, foundLease.ID, ""); err != nil {
				return ImageState{}, err
			}
			return sb.followLease(ctx, b, ownerRef, "", foundLease)
		}
		return ImageState{}, err
	}
	if system.Permanent(err) {
		sb.Credentials.Delete(ctx, issued.TokenID)
		st := ImageState{State: ImageFailed, Detail: clip("qits-system refused the image build lease: " + err.Error())}
		if err := sb.finish(ctx, b, ownerRef, "", st); err != nil {
			return ImageState{}, err
		}
		sb.recordTerminal(ownerRef, st)
		return st, nil
	}
	if err != nil {
		sb.Credentials.Delete(ctx, issued.TokenID)
		return ImageState{}, err
	}
	sb.mu.Lock()
	sb.runs[ownerRef] = &imageRun{leaseID: got.ID, credentialID: issued.TokenID}
	sb.mu.Unlock()
	if err := sb.storeLease(ctx, b, ownerRef, got.ID, issued.TokenID); err != nil {
		return ImageState{}, err
	}
	return ImageState{State: ImageBuilding, Detail: "lease " + got.ID + " started"}, nil
}

// imageBuildArgs are the Dockerfile build args of an image build: the
// QITS_DOMAIN and GONOSUMDB every build gets, and the image's own.
func imageBuildArgs(domain string, extra map[string]string) map[string]string {
	args := map[string]string{
		"QITS_DOMAIN": domain,
		"GONOSUMDB":   "qits." + domain,
	}
	for k, v := range extra {
		args[k] = v
	}
	return args
}

func (sb *SystemImageBuilds) cleanup(ctx context.Context, leaseID, reason, credID string) {
	if err := sb.System.EndStep(ctx, leaseID, reason); err != nil && sb.Log != nil {
		sb.Log.Warn("an image build lease could not be ended", "lease", leaseID, "error", err)
	}
	if credID != "" {
		sb.Credentials.Delete(ctx, credID)
	}
}

// storeLease records the lease of a BUILDING image build, and its push
// token unless credID is "" (qits-3882).
func (sb *SystemImageBuilds) storeLease(ctx context.Context, b ImageBuild, ownerRef, leaseID, credID string) error {
	if sb.DB == nil {
		return nil
	}
	p := store.UpsertImageBuildLeaseParams{
		OwnerRef: ownerRef, RequestID: b.RequestID, Version: b.Version, Generation: b.Generation, Name: b.Name,
		LeaseID: &leaseID,
	}
	if credID != "" {
		p.CredentialID = &credID
	}
	return store.Open(sb.DB).UpsertImageBuildLease(ctx, p)
}

// finish records an image build's outcome (qits-3882); a stored outcome
// stays.
func (sb *SystemImageBuilds) finish(ctx context.Context, b ImageBuild, ownerRef, leaseID string, st ImageState) error {
	if sb.DB == nil {
		return nil
	}
	p := store.FinishImageBuildParams{
		OwnerRef: ownerRef, RequestID: b.RequestID, Version: b.Version, Generation: b.Generation, Name: b.Name,
		State: st.State, Detail: st.Detail, Digest: st.Digest,
	}
	if leaseID != "" {
		p.LeaseID = &leaseID
	}
	return store.Open(sb.DB).FinishImageBuild(ctx, p)
}

func (sb *SystemImageBuilds) recordTerminal(ownerRef string, st ImageState) {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if sb.runs == nil {
		sb.runs = map[string]*imageRun{}
	}
	sb.runs[ownerRef] = &imageRun{state: st}
}

func (s *Service) imageBuilds() ImageBuilds {
	if s.Builds == nil {
		return NoImageBuilds{}
	}
	return s.Builds
}

func (s *Service) imageBuildsNeedWorktree() bool {
	wb, ok := s.Builds.(worktreeImageBuilds)
	return ok && wb.NeedsWorktree()
}

// images asks for the release's image builds. It answers the images
// built, and the reason the phase waits or is blocked ("" when every
// image is built).
func (s *Service) images(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease, generation int64, dockerfileDir string, names []string) (built []publish.Published, state, why string, err error) {
	v, err := s.queries().GetVolume(ctx, r.ID)
	key := ""
	if err == nil {
		key = v.WorkKey
	}
	memory := s.imageMemoryMB(ctx, r, text(rel.ReleaseSha))
	asks, why := s.imageAsks(r, rel, generation, dockerfileDir, names)
	if why != "" {
		return nil, ImageFailed, why, nil
	}
	for _, ib := range asks {
		ib.WorkKey, ib.MemoryMB = key, max(ib.MemoryMB, memory)
		st, err := s.imageBuilds().Build(ctx, ib)
		if err != nil {
			return nil, "", "", err
		}
		if st.State != ImageBuilt {
			state, why := imageWait(ib, st)
			return nil, state, why, nil
		}
		if ib.Tag == "" {
			built = append(built, publish.Published{Type: "docker", Name: ib.Name, Version: rel.Version, Outcome: publish.OutcomePublished})
		}
	}
	return built, "", "", nil
}

// imagesStored says how the release's image builds stand from what the
// worktree builder recorded, starting and following nothing (qits-3884):
// ImageBuilt once every one is, ImageFailed with the reason once one failed,
// else ImageBuilding. Its answers survive a restart where the builder keeps
// them in the database (SystemImageBuilds).
func (s *Service) imagesStored(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease, generation int64, dockerfileDir string, names []string) (state, why string, err error) {
	wb, ok := s.Builds.(worktreeImageBuilds)
	if !ok {
		return ImageBuilding, "the image builder records no outcome", nil
	}
	asks, why := s.imageAsks(r, rel, generation, dockerfileDir, names)
	if why != "" {
		return ImageFailed, why, nil
	}
	for _, ib := range asks {
		st, err := wb.Stored(ctx, ib)
		if err != nil {
			return "", "", err
		}
		switch st.State {
		case ImageBuilt:
		case ImageFailed:
			state, why := imageWait(ib, st)
			return state, why, nil
		default:
			state, why := imageWait(ib, ImageState{State: ImageBuilding, Detail: "not built yet"})
			return state, why, nil
		}
	}
	return ImageBuilt, "", nil
}

// imageAsks are the image builds of the release's images, in the order they
// are built: each image at its version, followed by its latest tag where it
// is also pushed as latest. MemoryMB and WorkKey are left to images, as
// neither is part of a build's key. why says what is wrong when the images
// cannot be built at all.
func (s *Service) imageAsks(r store.ReleaseRequest, rel store.ReleaseRelease, generation int64, dockerfileDir string, names []string) ([]ImageBuild, string) {
	relWorktree := strings.TrimPrefix(dsl.ReleaseWorktree(rel.Version), dsl.VolumeRoot+"/")
	names, daemon, why := projectAgentLast(names)
	if why != "" {
		return nil, why
	}
	var asks []ImageBuild
	for _, name := range names {
		ib, alsoLatest := s.imageSpec(name, daemon, rel.Version, dockerfileDir)
		ib.RequestID, ib.Generation = r.ID, generation
		ib.ProjectID, ib.Repository, ib.Sha = r.ProjectID, r.RepoID, text(rel.ReleaseSha)
		ib.Worktree = relWorktree
		asks = append(asks, ib)
		if alsoLatest {
			latest := ib
			latest.Tag = "latest"
			asks = append(asks, latest)
		}
	}
	return asks, ""
}

// imageWait is the state and reason of an image build ib that is not BUILT.
func imageWait(ib ImageBuild, st ImageState) (state, why string) {
	name := ib.Name
	if ib.Tag != "" {
		name += ":" + ib.Tag
	}
	switch st.State {
	case ImageBuilding:
		return ImageBuilding, "the image " + name + " is building: " + st.Detail
	case ImageFailed:
		return ImageFailed, "the image " + name + " failed: " + st.Detail
	default:
		return ImageUnavailable, "image " + name + ": " + st.Detail
	}
}

// imageSpec is where the image name of a release at version is built from:
// its Dockerfile, target, build args and the lease's size (the rest of an
// ImageBuild is the request's), and whether it is also pushed as latest.
// daemon is the image qits/project-agent layers (projectAgentLast).
func (s *Service) imageSpec(name, daemon, version, dockerfileDir string) (ib ImageBuild, alsoLatest bool) {
	ib = ImageBuild{Version: version, Name: name, DockerfileDir: dockerfileDir, Dockerfile: "Dockerfile", TimeoutSeconds: 3600}
	switch {
	case name == "qits/qits-platform-access-mcp-service":
		ib.Target = "service"
		ib.TimeoutSeconds = 5400
		ib.MemoryMB = max(ib.MemoryMB, NativeImageBuildMB)
		if s.Platform.Domain != "" {
			ib.BuildArgs = map[string]string{
				"BUILDER_IMAGE": "registry.qits." + s.Platform.Domain + "/qits/graalvmce-musl-builder:jdk-25",
			}
		}
	case name == "qits/qits-system-runner" || name == "qits/qits-mirror-node":
		ib.TimeoutSeconds = 5400
		ib.MemoryMB = max(ib.MemoryMB, NativeImageBuildMB)
		if s.Platform.Domain != "" {
			ib.BuildArgs = map[string]string{
				"BUILDER_IMAGE": "registry.qits." + s.Platform.Domain + "/qits/graalvmce-musl-builder:jdk-25",
			}
		}
	case name == "qits/build-images/release-tools":
		alsoLatest = true
		ib.DockerfileDir = "."
		ib.Dockerfile = "release-tools.Dockerfile"
		if s.Platform.Domain != "" {
			ib.BuildArgs = map[string]string{
				"CI_SLOT_IMAGE": "registry.qits." + s.Platform.Domain + "/qits/build-images/ci-slot:" + version,
			}
		}
	case name == projectAgentImage:
		// qits-projects-daemon's agent image (qits-3756): workspace-base
		// with the daemon image this release just pushed layered on. The
		// base and its pin are the Dockerfile's own (ARG BASE, qualified
		// with the QITS_DOMAIN every build gets); the daemon is the
		// repository's other docker artifact at this version, which
		// projectAgentLast has the loop build and push first.
		ib.DockerfileDir = "docker"
		ib.Dockerfile = "Dockerfile.projects"
		// The ~3.4 GB toolchain base is pulled and a layer pushed on top.
		ib.TimeoutSeconds = 5400
		if s.Platform.Domain != "" {
			ib.BuildArgs = map[string]string{
				"DAEMON_IMAGE": "registry.qits." + s.Platform.Domain + "/" + daemon + ":" + version,
			}
		}
	case strings.HasPrefix(name, "qits/build-images/"):
		alsoLatest = true
		dir := strings.TrimPrefix(name, "qits/build-images/")
		ib.DockerfileDir = dir
		ib.Dockerfile = "Dockerfile"
		if dir == "ci-slot" {
			ib.Target = "ci-slot"
		}
	}
	return ib, alsoLatest
}

// DefaultImageBuildMB is what a release image build asks of qits-system when
// nothing larger is declared: the MB qits-system holds it to, against the
// target's release memory and its shared buildkitd (qits-3886).
const DefaultImageBuildMB = 4000

// NativeImageBuildMB is what a GraalVM native-image build asks (qits-3886):
// native-image runs with -Xmx4g beside maven, all in the shared buildkitd,
// so 4000 let two of them into an 8 GiB builder, which the kernel then
// killed. 6000 keeps them one at a time there, and fits a 6000 MB pool.
const NativeImageBuildMB = 6000

// imageMemoryMB is what the release's image builds ask (qits-3886): the
// largest memory the plan's build phase declares for a buildkit step (the
// archetype's "build image" or "build daemon" verifies the same Dockerfile,
// and a repository's release.yml memory: overrides it), never below
// DefaultImageBuildMB. A plan that cannot be read asks the default.
func (s *Service) imageMemoryMB(ctx context.Context, r store.ReleaseRequest, sha string) int {
	mb := DefaultImageBuildMB
	if sha == "" {
		return mb
	}
	plan, err := s.planOf(ctx, r, sha)
	if err != nil {
		return mb
	}
	for _, ph := range plan.Phases {
		if ph.Phase != dsl.Build {
			continue
		}
		for _, st := range ph.Steps {
			if st.Buildkit && st.MemoryMB > mb {
				mb = st.MemoryMB
			}
		}
	}
	return mb
}

// projectAgentImage is the second docker artifact of qits-projects-daemon: a
// project agent container, docker/Dockerfile.projects, which layers the
// daemon image of the same release onto qits/workspace-base (qits-3756).
const projectAgentImage = "qits/project-agent"

// projectAgentLast orders names so that qits/project-agent is asked for last,
// and answers the daemon image it layers: the release's one other docker
// artifact. images asks for one image at a time and returns while one is not
// BUILT, and BUILT means its lease exited 0 after pushing, so the agent's
// build starts only once the daemon image it pulls is in the registry. why
// says what is wrong when the agent image has no single daemon to layer.
func projectAgentLast(names []string) (ordered []string, daemon, why string) {
	if !slices.Contains(names, projectAgentImage) {
		return names, "", ""
	}
	var others []string
	for _, n := range names {
		if n != projectAgentImage {
			others = append(others, n)
		}
	}
	if len(others) != 1 {
		return nil, "", fmt.Sprintf("the image %s layers its repository's daemon image, and release.yml declares %d other docker artifact(s) beside it, not one", projectAgentImage, len(others))
	}
	return append(others, projectAgentImage), others[0], ""
}

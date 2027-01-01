package checkout

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/holdings"
	"qits.wohlben.eu/qits-release-service/internal/idptokens"
	"qits.wohlben.eu/qits-release-service/internal/publish"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// The image builds of a release (feature qits-3379; docs/release-dsl.md,
// "Image builds"). An image is not built by a repository step: a step runs the
// repository's code and must hold no push credential. The platform builds it
// in the request's own container with no credential (qits-3959, qits-4259:
// ownbuilds.go), and the target's preparer pushes what it exported with the
// build's push token (imagepush.go). Where the container has no builder
// and its node none, the build fails.

// ImageBuild is one image to build: what this service asks of the build
// lease. A build is one of three kinds: the push of the image (the default),
// a check of it (Check set: Target built, nothing pushed), or the export of
// a stage into the release worktree (OutputDir set, nothing pushed).
type ImageBuild struct {
	// RequestID and Version name the release; WorkKey is the request's
	// volume key, whose memory the build counts against.
	RequestID, WorkKey, Version string
	// Generation is the release worktree's move generation; a Republish bumps
	// it so a retried image build gets a fresh lease.
	Generation int64
	// ProjectID and Repository name the githost repository; Sha the release
	// commit.
	ProjectID, Repository, Sha string
	// Worktree is the release worktree's path relative to the volume root
	// ("fold", or "rel/2026.1211.1").
	Worktree string
	// GitURL, when set, is the repository's git address: the build takes
	// its context from the git host at Sha, not from Worktree, so its
	// volume does not pin it and it runs on any release target with room
	// (qits-3952). RepoName names the repository in ProjectID. Not part of
	// the build's key.
	GitURL, RepoName string
	// Name is the image (release.yml's docker name, or the step that
	// builds it); DockerfileDir, Dockerfile, and Target locate the build
	// target in the tree. DockerfileContent, when non-empty, supplies the
	// platform Dockerfile directly without reading one from the worktree
	// (qits-3026).
	Name, DockerfileDir, Dockerfile, Target string
	DockerfileContent                       []byte
	// Check names the check target of a check build (qits-3883): Target is
	// built without a push, and nothing is exported.
	Check string
	// OutputDir is where an export build writes Target's files, relative to
	// the release worktree (qits-3883); nothing is pushed.
	OutputDir string
	// BuildArgs are extra Dockerfile build args beyond QITS_DOMAIN and GONOSUMDB.
	BuildArgs map[string]string
	// Tags are further full image refs the push build pushes beside
	// <name>:<version>, from the same build (qits-3883: :latest).
	Tags []string
	// CacheFrom is the image ref whose inline layer cache the build imports;
	// CacheInline exports the push build's cache inline in its image.
	CacheFrom   string
	CacheInline bool
	// KeepTimestamps is build: rewrite-timestamp: false (qits-5243): the push
	// build exports its layers with the file times they have. A check and an
	// export make no image, so neither has it. Not part of the build's key:
	// release.yml at the release commit says it, so it is the same on every
	// ask of one build.
	KeepTimestamps bool
	// MemoryMB is what the build asks of the release memory; TimeoutSeconds
	// bounds the build lease.
	MemoryMB       int
	TimeoutSeconds int
	// DeclaredMB, when above MemoryMB, is what the build declares where
	// MemoryMB is a figure it learned (qits-3958): an own build that runs
	// out of memory under that runs once more at it, and the shared builder
	// is asked for it. Not part of the build's key.
	DeclaredMB int
}

// The spec variables of an image build from git (qits-3952), as the runner
// reads them: the address, the commit and the token that reads it.
const (
	GitURLEnv   = "QITS_IMAGE_BUILD_GIT_URL"
	GitShaEnv   = "QITS_IMAGE_BUILD_GIT_SHA"
	GitTokenEnv = "QITS_IMAGE_BUILD_GIT_TOKEN"
)

// fromGit says whether b takes its context from the git host (qits-3952):
// it names the address and the repository, and its commit is a commit id.
// An export never does: it writes into the worktree.
func (b ImageBuild) fromGit() bool {
	return b.GitURL != "" && b.RepoName != "" && b.OutputDir == "" && shaRule.MatchString(b.Sha)
}

// pushes says whether b is the push of its image, not a check or an export.
func (b ImageBuild) pushes() bool { return b.Check == "" && b.OutputDir == "" }

// exports says whether b is the export of its image's sbom-target.
func (b ImageBuild) exports() bool { return b.Check == "" && b.OutputDir != "" }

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

// SystemImageBuilds runs a release's image builds (qits-3379).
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
	// Holdings says whether the registry holds an image before it is
	// recorded BUILT (qits-5285). Nil never answers, so no image is.
	Holdings Holdings
	// Now is the clock; time.Now when nil.
	Now func() time.Time

	mu   sync.Mutex
	runs map[string]*imageRun
}

func (sb *SystemImageBuilds) now() time.Time {
	if sb.Now != nil {
		return sb.Now()
	}
	return time.Now().UTC()
}

type imageRun struct {
	leaseID      string
	credentialID string
	state        ImageState
	// kept is the command whose log was kept (keepLog).
	kept string
	// waitSince is when the command, which exited 0, was first not decided
	// (waits).
	waitSince time.Time
}

// ownLogPatience is how long after a release image's own build exited 0 its
// log is read again. Without the log the image's digest and layout are not
// known, so it cannot be pushed: past it the build fails (qits-5285). The
// build takes no secret, so its log is readable once its runner is back.
const ownLogPatience = 15 * time.Minute

// waits says whether l, which exited 0 and cannot be decided, is looked at
// again in a later pass: within patience of its end, or of the first look
// where its end is not known.
func (sb *SystemImageBuilds) waits(ownerRef, credID string, l system.Lease, patience time.Duration) bool {
	now := sb.now()
	sb.mu.Lock()
	defer sb.mu.Unlock()
	run := sb.runs[ownerRef]
	if run == nil || run.leaseID != l.ID {
		run = &imageRun{leaseID: l.ID, credentialID: credID}
		sb.runs[ownerRef] = run
	}
	if run.waitSince.IsZero() {
		run.waitSince = now
		// Its own end, so a restart starts no new wait.
		if l.EndedAt != nil && l.EndedAt.Before(now) {
			run.waitSince = *l.EndedAt
		}
	}
	return now.Sub(run.waitSince) < patience
}

// heldImage asks the registry for b's image, which l, a command that exited
// 0, says it pushed. wait says it is not decided and asked again; else why
// is "" when the registry holds the image at digest, and why it does not
// count as pushed otherwise.
func (sb *SystemImageBuilds) heldImage(ctx context.Context, ownerRef, credID string, b ImageBuild, l system.Lease) (digest, why string, wait bool) {
	held, digest, err := holdingsOf(sb.Holdings).Holds(ctx, holdings.Item{Type: holdings.TypeImage, Name: b.Name, Version: b.Version})
	image := b.Name + ":" + b.Version
	switch {
	case err != nil:
		if sb.waits(ownerRef, credID, l, holdingsPatience) {
			return "", fmt.Sprintf("%s exited 0, and the registry is asked again whether it holds the image %s: %v", l.ID, image, err), true
		}
		return "", fmt.Sprintf("%s exited 0, and for %s the registry did not say whether it holds the image %s; run the publish phase again: %v", l.ID, holdingsPatience, image, err), false
	case !held:
		return "", l.ID + " exited 0, and the registry holds no image " + image, false
	case imagePushRefRule.MatchString(l.ID) && digest != l.Digest:
		// The push compared its own digest before it exited 0.
		return "", fmt.Sprintf("%s exited 0 for %s, and the registry holds the image %s at %s", l.ID, l.Digest, image, digest), false
	}
	return digest, "", false
}

// ownBuild says whether the command id is a release image's build in its
// request's container, which pushes nothing itself.
func (sb *SystemImageBuilds) ownBuild(id string) bool {
	m, ok := sb.System.(imageMeasurer)
	return ok && m.Measures(id)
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
		if st, ok, err := sb.builtBefore(ctx, b, ownerRef); err != nil || ok {
			return st, err
		}
		return ImageState{}, nil
	case err != nil:
		return ImageState{}, err
	case row.State == ImageBuilt || row.State == ImageFailed:
		return ImageState{State: row.State, Detail: row.Detail, Digest: row.Digest}, nil
	}
	return ImageState{}, nil
}

// builtBefore answers b BUILT when an earlier move of its release worktree
// built and pushed it (qits-3962): the request moved to another volume, and
// the image is in the registry, so it is not pushed twice. An export build
// writes onto the volume, so it builds again. The answer is recorded under
// b's own owner ref.
func (sb *SystemImageBuilds) builtBefore(ctx context.Context, b ImageBuild, ownerRef string) (ImageState, bool, error) {
	if sb.DB == nil || b.OutputDir != "" {
		return ImageState{}, false, nil
	}
	q := store.Open(sb.DB)
	for g := b.Generation - 1; g >= 0; g-- {
		earlier := b
		earlier.Generation = g
		row, err := q.GetImageBuild(ctx, imageBuildOwnerRef(earlier))
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return ImageState{}, false, err
		}
		if row.State != ImageBuilt {
			continue
		}
		if b.pushes() && !digestRule.MatchString(row.Digest) {
			// No digest is no proof of a push: before qits-5285 a build
			// whose log could not be read was recorded so, never pushed.
			continue
		}
		if b.pushes() {
			// The image may be gone from the registry since. While the
			// registry does not say, the phase waits.
			held, digest, err := holdingsOf(sb.Holdings).Holds(ctx, holdings.Item{Type: holdings.TypeImage, Name: b.Name, Version: b.Version})
			if err != nil {
				return ImageState{}, false, fmt.Errorf("whether the registry still holds the image %s:%s is not known: %w", b.Name, b.Version, err)
			}
			if !held || digest != row.Digest {
				continue
			}
		}
		st := ImageState{State: ImageBuilt, Detail: row.Detail, Digest: row.Digest}
		if err := sb.finish(ctx, b, ownerRef, "", st); err != nil {
			return ImageState{}, false, err
		}
		sb.recordTerminal(ownerRef, st)
		return st, true, nil
	}
	return ImageState{}, false, nil
}

// imageBuildOwnerRef is a deterministic, qits-system-safe owner ref for one
// image build of one release generation. The push build keeps the key it
// always had; a check build adds its check target, an export its target and
// directory (qits-3883).
func imageBuildOwnerRef(b ImageBuild) string {
	key := fmt.Sprintf("%s\x00%s\x00%d\x00%s", b.RequestID, b.Version, b.Generation, b.Name)
	switch {
	case b.Check != "":
		key += "\x00check\x00" + b.Check
	case b.OutputDir != "":
		key += "\x00export\x00" + b.Target + "\x00" + b.OutputDir
	}
	h := sha256.Sum256([]byte(key))
	return "img-" + hex.EncodeToString(h[:8])
}

// imageBuildTokenLife bounds a commissioned image-push token.
const imageBuildTokenLife = 2 * time.Hour

// Build advances one release image build via an IMAGE_BUILD lease in
// internal/nodehome.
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
			if st, ok, err := sb.builtBefore(ctx, b, ownerRef); err != nil || ok {
				return st, err
			}
		case err != nil:
			return ImageState{}, err
		case row.State == ImageBuilt || row.State == ImageFailed:
			st := ImageState{State: row.State, Detail: row.Detail, Digest: row.Digest}
			sb.recordTerminal(ownerRef, st)
			return st, nil
		default:
			// No lease with a token is an ask that was cut off (hold).
			leaseID, credID = text(row.LeaseID), text(row.CredentialID)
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
		if leaseID != "" {
			// It ended without a result, or was lost: what is there of its
			// log is kept before another starts.
			sb.keepLog(ctx, b, ownerRef, leaseID)
		}
		l, found, err = sb.System.FindStep(ctx, ownerRef)
		if err != nil {
			return ImageState{}, err
		}
		if found && l.ID != leaseID {
			if err := sb.storeLease(ctx, b, ownerRef, l.ID, "", ""); err != nil {
				return ImageState{}, err
			}
		}
	}
	if found {
		return sb.followLease(ctx, b, ownerRef, credID, l)
	}
	return sb.startLease(ctx, ownerRef, b, credID)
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
		unread := b.pushes() && l.LogErr != nil && (l.Layout == "" || !digestRule.MatchString(l.Digest))
		if unread && sb.waits(ownerRef, credID, l, ownLogPatience) {
			return ImageState{State: ImageBuilding, Detail: clip("the image " + b.Name + " is built and not pushed yet: the log of " + l.ID + ", which names what to push, is read again: " + l.LogErr.Error())}, nil
		}
		notHeld := ""
		if exited0 := l.ExitCode != nil && *l.ExitCode == 0; exited0 && b.pushes() && !unread && l.Layout == "" && !sb.ownBuild(l.ID) &&
			(digestRule.MatchString(l.Digest) || !imagePushRefRule.MatchString(l.ID)) {
			// It says it pushed the image: the registry must hold it, so
			// nothing else of the version is published without it.
			var digest string
			var wait bool
			if digest, notHeld, wait = sb.heldImage(ctx, ownerRef, credID, b, l); wait {
				return ImageState{State: ImageBuilding, Detail: clip(notHeld)}, nil
			}
			if l.Digest == "" {
				l.Digest = digest
			}
		}
		sb.keepLog(ctx, b, ownerRef, l.ID)
		if sb.learn(ctx, b, l) {
			// Out of memory under the figure it learned: it runs once more
			// at the one it declares, as a step does (qits-3958). Its
			// command id carries that figure, so it is a new one.
			if sb.Log != nil {
				sb.Log.Info("an image's own build ran out of memory under the figure it learned; it runs again at the one it declares",
					"image", b.Name, "version", b.Version, "command", l.ID, "declared", b.DeclaredMB)
			}
			sb.cleanup(ctx, l.ID, ReasonExited, credID)
			again := b
			again.MemoryMB = b.DeclaredMB
			return sb.startLease(ctx, ownerRef, again, "")
		}
		var detail string
		ok := l.ExitCode != nil && *l.ExitCode == 0
		if !ok {
			code := -1
			if l.ExitCode != nil {
				code = *l.ExitCode
			}
			detail = fmt.Sprintf("the image build %s exited with %d", l.ID, code)
			if l.OOMKilled {
				detail += " (OOM killed)"
			}
			// Why it failed is at the end of its log; say why that is not
			// read (qits-4267), never only the exit code.
			tail, perr := lastLogLines(ctx, sb.System, l.ID, 10)
			if perr != nil {
				detail += "; its log could not be read: " + perr.Error()
			} else if tail != "" {
				detail += ": " + tail
			}
		}
		if ok && b.pushes() && (unread || l.Layout == "" && sb.ownBuild(l.ID)) {
			// It pushed nothing, and what to push is not known: never BUILT
			// (qits-5285: qidgs-rr-78 was released without its image).
			ok, detail = false, fmt.Sprintf("the image %s was built by %s and not pushed: its log names no image layout to push", b.Name, l.ID)
			if unread {
				detail = fmt.Sprintf("the image %s was built by %s and not pushed: its log, which names what to push, could not be read within %s: %v", b.Name, l.ID, ownLogPatience, l.LogErr)
			}
		}
		if notHeld != "" {
			ok, detail = false, notHeld
		}
		if ok && l.Layout != "" && b.pushes() {
			// Built in the request's container, which pushes nothing
			// (qits-4259): the preparer pushes the layout it exported.
			return sb.startPush(ctx, b, ownerRef, l.ID, l.Layout, l.Digest, credID)
		}
		st := ImageState{State: ImageFailed, Detail: clip(detail)}
		if ok {
			st = ImageState{State: ImageBuilt, Digest: l.Digest}
		}
		if ok && imagePushRefRule.MatchString(l.ID) && !digestRule.MatchString(l.Digest) {
			detail := "the preparer's push " + l.ID + " of the image " + b.Name + " exited 0 and answered no digest"
			if l.Detail != "" {
				detail += ": " + l.Detail
			}
			st = ImageState{State: ImageFailed, Detail: clip(detail)}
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
		sb.keepLog(ctx, b, ownerRef, l.ID)
		detail := l.Detail
		if detail == "" {
			detail = "the image build " + l.ID + " failed"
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

// startLease starts b with a token of its own. replaced, unless "", is the
// token of an earlier ask whose build was not found; it goes once this one
// started.
func (sb *SystemImageBuilds) startLease(ctx context.Context, ownerRef string, b ImageBuild, replaced string) (ImageState, error) {
	img, err := sb.toolsImage(ctx, b.RequestID)
	if err != nil {
		return ImageState{}, err
	}

	claims := map[string]string{"project": b.ProjectID, "repository": b.Repository}
	life := min(imageBuildTokenLife, idptokens.MaxExpiresIn)
	// ContextID uses "img-" (not "rel-") so Service.revoke's step-token sweep
	// does not revoke an active image-build push token while it is building
	// (it deletes one whose build ended: revokeImages).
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
	args := imageBuildArgs(sb.Platform, b.BuildArgs)
	env := map[string]string{"QITS_IMAGE_BUILD_REGISTRY_AUTH": string(authJSON)}
	repo := ""
	worktree := b.Worktree
	if b.fromGit() {
		// qits-3952: the context is the commit on the git host. The token
		// reads it there; the runner hands it to git alone. Built in the
		// request's container, it builds from its worktree instead, which
		// takes no token (qits-4259).
		env[GitURLEnv], env[GitShaEnv], env[GitTokenEnv] = b.GitURL, b.Sha, issued.Token
		env[ReleaseWorktreeEnv] = b.Worktree
		repo, worktree = b.RepoName, ""
	}
	ib := &system.ImageBuild{
		Worktree:          worktree,
		Context:           ".",
		DockerfileDir:     b.DockerfileDir,
		Dockerfile:        dockerfile,
		DockerfileContent: b.DockerfileContent,
		Target:            b.Target,
		BuildArgs:         args,
		CacheFrom:         b.CacheFrom,
	}
	if b.pushes() {
		ib.Image, ib.Push = host+"/"+b.Name+":"+b.Version, true
		ib.Tags = slices.Clone(b.Tags)
		ib.CacheInline = b.CacheInline
	} else {
		// A check or an export pushes nothing (qits-3883). On the shared
		// builder the token below still reaches BuildKit's client session,
		// for the pulls of the platform's own images and of the cache,
		// which the registry does not answer anonymously. In the request's
		// container it is given none (ownBuildLease) and pulls through the
		// node's image cache.
		ib.OutputDir = b.OutputDir
	}
	lease := system.StepLease{
		OwnerRef:       ownerRef,
		WorkKey:        b.WorkKey,
		ProjectID:      b.ProjectID,
		Repository:     repo,
		Image:          img,
		User:           dsl.DefaultUser,
		Env:            env,
		MemoryMB:       mem,
		DeclaredMB:     b.DeclaredMB,
		TimeoutSeconds: timeout,
		ImageBuild:     ib,
		KeepTimestamps: b.KeepTimestamps,
		Builds:         cmp.Or(b.RepoName, b.Repository),
	}
	if sb.DB != nil {
		// The request's priority, as on its other leases (qits-3950).
		sources, err := store.Open(sb.DB).ListSources(ctx, b.RequestID)
		if err != nil {
			return ImageState{}, err
		}
		lease.Priority = requests.Rank(sources)
		lease.CredentialID = issued.TokenID
	}
	// Stored before the start (qits-4733): the next ask of a build whose
	// start was cut off, by this process or another, finds the running build
	// with its token.
	if err := sb.hold(ctx, b, ownerRef, "", issued.TokenID, ""); err != nil {
		sb.Credentials.Delete(ctx, issued.TokenID)
		return ImageState{}, err
	}
	got, err := sb.System.StartStep(ctx, lease)
	if errors.Is(err, errReplaced) {
		return sb.askedAnew(ctx, issued.TokenID), nil
	}
	if system.Exists(err) {
		// An earlier ask's build runs, with that ask's token.
		sb.Credentials.Delete(ctx, issued.TokenID)
		foundLease, found, ferr := sb.System.FindStep(ctx, ownerRef)
		if ferr != nil {
			return ImageState{}, ferr
		}
		if found {
			if err := sb.hold(ctx, b, ownerRef, foundLease.ID, replaced, ""); err != nil {
				return ImageState{}, err
			}
			return sb.followLease(ctx, b, ownerRef, replaced, foundLease)
		}
		return ImageState{}, err
	}
	if system.Permanent(err) {
		sb.Credentials.Delete(ctx, issued.TokenID)
		if replaced != "" {
			sb.Credentials.Delete(ctx, replaced)
		}
		st := ImageState{State: ImageFailed, Detail: clip("it cannot be built: " + err.Error())}
		if err := sb.finish(ctx, b, ownerRef, "", st); err != nil {
			return ImageState{}, err
		}
		sb.recordTerminal(ownerRef, st)
		return st, nil
	}
	if system.Refuses(err) {
		// Not now, such as no room: nothing started with this ask's token,
		// and the next ask has one of its own.
		sb.Credentials.Delete(ctx, issued.TokenID)
		return ImageState{}, err
	}
	if err != nil {
		// It may run all the same: its token, and the one before it, stay
		// until the next ask found it, or its build ended (revokeImages).
		return ImageState{}, err
	}
	if replaced != "" {
		sb.Credentials.Delete(ctx, replaced)
	}
	if err := sb.hold(ctx, b, ownerRef, got.ID, issued.TokenID, ""); err != nil {
		return ImageState{}, err
	}
	return ImageState{State: ImageBuilding, Detail: "lease " + got.ID + " started"}, nil
}

// imageBuildArgs are the Dockerfile build args of an image build: the
// QITS_DOMAIN and GONOSUMDB every build gets, and the image's own.
func imageBuildArgs(p Platform, extra map[string]string) map[string]string {
	args := map[string]string{
		"QITS_DOMAIN": p.Domain,
		"GONOSUMDB":   p.goNoSumDB(),
	}
	for k, v := range extra {
		args[k] = v
	}
	return args
}

func (sb *SystemImageBuilds) cleanup(ctx context.Context, leaseID, reason, credID string) {
	if err := sb.System.EndStep(ctx, leaseID, reason); err != nil && sb.Log != nil {
		sb.Log.Info("an image build lease could not be ended", "lease", leaseID, "error", err)
	}
	if credID != "" {
		sb.Credentials.Delete(ctx, credID)
	}
}

// askedAnew answers a build another process asked for meanwhile, with a token
// of its own (errReplaced): what that one stored stands, and the next pass
// follows it. credID, the token of this ask, goes.
func (sb *SystemImageBuilds) askedAnew(ctx context.Context, credID string) ImageState {
	sb.Credentials.Delete(ctx, credID)
	return ImageState{State: ImageBuilding, Detail: errReplaced.Error()}
}

// hold records what b holds, in memory and as storeLease stores it.
func (sb *SystemImageBuilds) hold(ctx context.Context, b ImageBuild, ownerRef, leaseID, credID, digest string) error {
	sb.mu.Lock()
	sb.runs[ownerRef] = &imageRun{leaseID: leaseID, credentialID: credID}
	sb.mu.Unlock()
	return sb.storeLease(ctx, b, ownerRef, leaseID, credID, digest)
}

// storeLease records the lease of a BUILDING image build ("" while it is
// asked for: qits-4733), and its push token unless credID is "" (qits-3882).
// digest, unless "", is the digest the build made, which the preparer's push
// of it compares (qits-4267).
func (sb *SystemImageBuilds) storeLease(ctx context.Context, b ImageBuild, ownerRef, leaseID, credID, digest string) error {
	if sb.DB == nil {
		return nil
	}
	p := store.UpsertImageBuildLeaseParams{
		OwnerRef: ownerRef, RequestID: b.RequestID, Version: b.Version, Generation: b.Generation, Name: b.Name,
	}
	if leaseID != "" {
		p.LeaseID = &leaseID
	}
	if credID != "" {
		p.CredentialID = &credID
	}
	if digest != "" {
		p.Digest = &digest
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

// ReasonRebuild ends the lease or command of an image build a rerun of the
// publish phase dropped.
const ReasonRebuild = "the release's publish phase runs again; its image builds are asked again"

// Forget drops the BUILDING image builds of a request (qits-3959): their
// lease or command is ended, their push token deleted, and their record
// removed, so the next pass asks each of them again from the start. A
// rerun of the publish phase calls it: a build whose command was lost is
// never waited for again. BUILT and FAILED builds stay.
func (sb *SystemImageBuilds) Forget(ctx context.Context, requestID string) error {
	if sb.DB == nil {
		return nil
	}
	rows, err := store.Open(sb.DB).DeleteBuildingImageBuilds(ctx, requestID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		sb.mu.Lock()
		delete(sb.runs, row.OwnerRef)
		sb.mu.Unlock()
		if row.LeaseID != nil && sb.System != nil {
			sb.keepCutLog(ctx, row, ReasonRebuild)
			if err := sb.System.EndStep(ctx, *row.LeaseID, ReasonRebuild); err != nil && sb.Log != nil {
				sb.Log.Info("a dropped image build's lease could not be ended", "lease", *row.LeaseID, "error", err)
			}
		}
		if row.CredentialID != nil && sb.Credentials != nil {
			sb.Credentials.Delete(ctx, *row.CredentialID)
		}
	}
	return nil
}

// ReasonMoved ends the image builds of a request that moved.
const ReasonMoved = "the request moved, and its image builds start anew where it is now"

// EndMoved ends the image builds of release worktrees that moved on since
// (qits-5444): the publish phase asks for a build under its worktree's newest
// generation only, so nobody read the end of the earlier ones. Their push ran
// on in the preparer of the node the request left, and they stayed BUILDING.
// One whose command cannot be ended now stays, and the next pass ends it.
func (sb *SystemImageBuilds) EndMoved(ctx context.Context) error {
	if sb.DB == nil {
		return nil
	}
	rows, err := store.Open(sb.DB).ListMovedImageBuilds(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.LeaseID != nil && sb.System != nil {
			sb.keepCutLog(ctx, row, ReasonMoved)
			if err := sb.System.EndStep(ctx, *row.LeaseID, ReasonMoved); err != nil {
				sb.log().Warn("the image build of a request that moved could not be ended; the next pass ends it", "request", row.RequestID, "command", *row.LeaseID, "error", err)
				continue
			}
		}
		if err := store.Open(sb.DB).FinishImageBuild(ctx, store.FinishImageBuildParams{
			OwnerRef: row.OwnerRef, RequestID: row.RequestID, Version: row.Version, Generation: row.Generation, Name: row.Name,
			State: ImageFailed, Detail: "ended: " + ReasonMoved, Digest: row.Digest,
		}); err != nil {
			return err
		}
		sb.mu.Lock()
		delete(sb.runs, row.OwnerRef)
		sb.mu.Unlock()
		if row.CredentialID != nil && sb.Credentials != nil {
			sb.Credentials.Delete(ctx, *row.CredentialID)
		}
		sb.log().Info("an image build of a request that moved is ended", "request", row.RequestID, "image", row.Name, "version", row.Version, "command", text(row.LeaseID))
	}
	return nil
}

// endMovedImages is the phase of a pass that ends the image builds of requests
// that moved, before their old volumes go (volumes) and before the pipeline
// is held up against the store (prune).
func (s *Service) endMovedImages(ctx context.Context) error {
	if e, ok := s.Builds.(interface{ EndMoved(context.Context) error }); ok {
		return e.EndMoved(ctx)
	}
	return nil
}

// ForgetImageBuilds drops the request's BUILDING image builds, where its
// builder keeps them (SystemImageBuilds.Forget; requests.ImageForgetter).
func (s *Service) ForgetImageBuilds(ctx context.Context, requestID string) error {
	if f, ok := s.Builds.(interface {
		Forget(context.Context, string) error
	}); ok {
		return f.Forget(ctx, requestID)
	}
	return nil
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
//
// The builds are imageAsks', asked one at a time in that order: an image's
// check targets first (qits-3883), each a build that pushes nothing, then
// its push, which pushes <name>:<version> and, for latest, :latest from the
// same build, then the export of its sbom-target. An image waits for the one
// before it, so an image that names another in ${IMAGE:…} is built after it
// is pushed. A failed export is logged and fails nothing: the publish step
// submits the Dockerfile's SBOM instead.
func (s *Service) images(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease, generation int64, dockerfileDir string, names []string) (built []publish.Published, state, why string, err error) {
	v, err := s.queries().GetVolume(ctx, r.ID)
	key := ""
	if err == nil {
		key = v.WorkKey
	}
	asks, why, err := s.imageAsks(ctx, r, rel, generation, dockerfileDir, names)
	if err != nil {
		return nil, "", "", err
	}
	if why != "" {
		return nil, ImageFailed, why, nil
	}
	sha := text(rel.ReleaseSha)
	memory := s.imageMemoryMB(ctx, r, sha)
	for _, ib := range asks {
		declared := max(ib.MemoryMB, memory)
		ib.WorkKey, ib.MemoryMB, ib.DeclaredMB = key, declared, declared
		if s.pipe != nil {
			// qits-3958: an image asks for what it learned it needs where
			// it builds in the request's container, never more than it
			// declares.
			if ib.MemoryMB, err = s.imageSized(ctx, r, sha, ib, declared); err != nil {
				return nil, "", "", err
			}
		}
		st, err := s.imageBuilds().Build(ctx, ib)
		if err != nil {
			return nil, "", "", err
		}
		if st.State == ImageFailed && ib.exports() {
			// The image is pushed; its SBOM is no reason to stop the
			// release. The publish step submits the Dockerfile's.
			s.log().Warn("an image's SBOM export failed; the Dockerfile's SBOM stands in", "image", ib.Name, "version", rel.Version, "target", ib.Target, "detail", st.Detail)
			continue
		}
		if st.State != ImageBuilt {
			state, why := imageWait(ib, st)
			return nil, state, why, nil
		}
		if ib.pushes() {
			built = append(built, publish.Published{Type: "docker", Name: ib.Name, Version: rel.Version, Outcome: publish.OutcomePublished})
		}
	}
	return built, "", "", nil
}

// imagesStored says how the release's image builds stand from what the
// worktree builder recorded, starting and following nothing (qits-3884):
// ImageBuilt once every one is, ImageFailed with the reason once one failed,
// else ImageBuilding. An export that failed is done, as images takes it
// (qits-3883). Its answers survive a restart where the builder keeps them in
// the database (SystemImageBuilds). err is errUnreachable while the githost
// does not answer for release.yml.
func (s *Service) imagesStored(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease, generation int64, dockerfileDir string, names []string) (state, why string, err error) {
	wb, ok := s.Builds.(worktreeImageBuilds)
	if !ok {
		return ImageBuilding, "the image builder records no outcome", nil
	}
	asks, why, err := s.imageAsks(ctx, r, rel, generation, dockerfileDir, names)
	if err != nil {
		return "", "", err
	}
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
			if ib.exports() {
				continue
			}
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
// are built: for each image in imagePlans' order, its check builds, then its
// push (with :latest among its Tags for a latest image, its cache exported
// inline and imported from CacheFrom), then the export of its sbom-target.
// images and imagesStored both read them, so they agree on every build's
// key. MemoryMB and WorkKey are left to images, as neither is part of a
// build's key. why says what is wrong when the images cannot be built at
// all; err is errUnreachable while the githost does not answer.
func (s *Service) imageAsks(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease, generation int64, dockerfileDir string, names []string) (asks []ImageBuild, why string, err error) {
	// Where the release's worktree is: its fold's directory (qits-4251), or
	// one of its own. A builder that needs none has none yet.
	relWorktree := dsl.ReleaseWorktree(rel.Version)
	switch w, err := s.queries().GetWorktreeByName(ctx, store.GetWorktreeByNameParams{RequestID: r.ID, Kind: apigen.ReleaseWorktreeKindRelease.String(), Name: rel.Version}); {
	case err == nil:
		relWorktree = w.Path
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, "", err
	}
	relWorktree = strings.TrimPrefix(relWorktree, dsl.VolumeRoot+"/")
	sha := text(rel.ReleaseSha)
	yml, err := s.file(ctx, r.RepoID, sha, dsl.ReleasePath)
	if err != nil {
		return nil, "", err
	}
	decls, err := imageDeclsIn(yml)
	if err != nil {
		return nil, err.Error(), nil
	}
	facts, _ := dsl.ReadRelease(yml)
	provided := false
	if facts.Archetype == dsl.AppArchetype {
		plan, err := s.planOf(ctx, r, sha)
		if errors.Is(err, errUnreachable) {
			return nil, "", err
		}
		if provided = err == nil && plan.AppImage; provided {
			dockerfileDir = dsl.AppImageDir
		}
	}
	plans, why := s.imagePlans(names, decls, rel.Version, dockerfileDir, false)
	if why != "" {
		return nil, why, nil
	}
	if facts.Archetype == dsl.GoServiceArchetype {
		applyGoServiceDockerfile(decls, plans)
	}
	prev, err := s.previousVersion(ctx, r.RepoID, rel.Version)
	if err != nil {
		return nil, "", err
	}
	host := ""
	if s.Platform.Domain != "" {
		host = "registry.qits." + s.Platform.Domain
	}
	gitURL, err := s.imageGitURL(ctx, r, sha)
	if err != nil {
		return nil, "", err
	}
	if provided {
		// The app and its Dockerfile are in the worktree, not in the commit.
		gitURL = ""
	}
	return imagePlanAsks(r, generation, sha, relWorktree, host, prev, gitURL, plans), "", nil
}

// applyGoServiceDockerfile assigns the shared embedded Dockerfile to every
// planned image of a go-service repository whose build: map does not declare
// an explicit dockerfile: (qits-3026). Any docker/Dockerfile on disk is ignored.
func applyGoServiceDockerfile(decls map[string]dsl.ImageDecl, plans []imagePlan) {
	for i := range plans {
		if b := decls[plans[i].ib.Name].Build; b != nil && b.Dockerfile != "" {
			continue
		}
		plans[i].ib.DockerfileDir = ""
		plans[i].ib.Dockerfile = "Dockerfile"
		plans[i].ib.DockerfileContent = dsl.GoServiceDockerfile
	}
}

// applyLegacyGoServiceDockerfile resolves the Dockerfile for historical SBOM
// backfill (legacy == true) of a go-service repository at an earlier commit
// sha: explicit build.dockerfile keeps its file on disk, go-service build
// options always use dsl.GoServiceDockerfile, and earlier pre-migration
// commits with docker/Dockerfile on disk use that file (otherwise
// dsl.GoServiceDockerfile).
func (s *Service) applyLegacyGoServiceDockerfile(ctx context.Context, repoID, sha string, decls map[string]dsl.ImageDecl, plans []imagePlan) error {
	checkedDisk := false
	var disk []byte
	for i := range plans {
		b := decls[plans[i].ib.Name].Build
		if b != nil && b.Dockerfile != "" {
			continue
		}
		if b.HasGoServiceOptions() {
			plans[i].ib.DockerfileDir = ""
			plans[i].ib.Dockerfile = "Dockerfile"
			plans[i].ib.DockerfileContent = dsl.GoServiceDockerfile
			continue
		}
		if !checkedDisk {
			var err error
			disk, err = s.raw(ctx, repoID, sha, "docker/Dockerfile")
			if err != nil {
				return err
			}
			checkedDisk = true
		}
		if disk != nil {
			plans[i].ib.DockerfileDir = "docker"
			plans[i].ib.Dockerfile = "Dockerfile"
			plans[i].ib.DockerfileContent = disk
		} else {
			plans[i].ib.DockerfileDir = ""
			plans[i].ib.Dockerfile = "Dockerfile"
			plans[i].ib.DockerfileContent = dsl.GoServiceDockerfile
		}
	}
	return nil
}

// imagePlanAsks turns planned image builds into the ImageBuild asks of a
// release. Export-only plans (p.ib.OutputDir != "") name a local export step
// rather than a pushed registry image, so they carry no registry CacheFrom,
// CacheInline, KeepTimestamps, or Tags (qits-6065).
func imagePlanAsks(r store.ReleaseRequest, generation int64, sha, relWorktree, host, prev, gitURL string, plans []imagePlan) []ImageBuild {
	var asks []ImageBuild
	for _, p := range plans {
		name := p.ib.Name
		ib := p.ib
		ib.RequestID, ib.Generation = r.ID, generation
		ib.ProjectID, ib.Repository, ib.Sha = r.ProjectID, r.RepoID, sha
		ib.Worktree = relWorktree
		exportOnly := ib.OutputDir != ""
		if gitURL != "" && !exportOnly {
			ib.GitURL, ib.RepoName = gitURL, *r.RepoName
		}
		// The layer cache (qits-3883): a latest image's :latest, else the
		// image of the repository's release before this one. A ref that is
		// not there costs only the cache.
		if !exportOnly {
			switch {
			case host == "":
			case p.latest:
				ib.CacheFrom = host + "/" + name + ":latest"
			case prev != "":
				ib.CacheFrom = host + "/" + name + ":" + prev
			}
		}
		for _, c := range p.checks {
			cb := ib
			cb.Check, cb.Target = c, c
			asks = append(asks, cb)
		}
		push := ib
		if !exportOnly {
			push.CacheInline = true
			push.KeepTimestamps = p.keepTimestamps
			if p.latest && host != "" {
				push.Tags = []string{host + "/" + name + ":latest"}
			}
		}
		asks = append(asks, push)
		if p.sbomTarget != "" {
			eb := ib
			// An export writes into the worktree, so it runs where the
			// worktree is.
			eb.GitURL, eb.RepoName = "", ""
			eb.Target, eb.OutputDir = p.sbomTarget, p.sbomDir
			asks = append(asks, eb)
		}
	}
	return asks
}

// imageGitURL is the git address the release's image builds take their
// context from (qits-3952), or "" when they build from the worktree. A
// commit with a .gitmodules builds from the worktree: the submodules, and
// what the release's steps built in them, are there and not in the commit.
// err is errUnreachable while the githost does not answer.
func (s *Service) imageGitURL(ctx context.Context, r store.ReleaseRequest, sha string) (string, error) {
	if r.RepoName == nil || *r.RepoName == "" || !shaRule.MatchString(sha) {
		return "", nil
	}
	modules, err := s.file(ctx, r.RepoID, sha, ".gitmodules")
	if err != nil {
		return "", err
	}
	if modules != nil {
		return "", nil
	}
	project := r.ProjectID
	if r.ProjectSlug != nil && *r.ProjectSlug != "" {
		project = *r.ProjectSlug
	}
	u, err := s.Platform.RepositoryURL(project, *r.RepoName)
	if err != nil {
		return "", nil
	}
	return u, nil
}

// imageWait is the state and reason of an image build ib that is not BUILT.
func imageWait(ib ImageBuild, st ImageState) (state, why string) {
	name := ib.Name
	switch {
	case ib.Check != "":
		switch st.State {
		case ImageBuilding:
			return ImageBuilding, "the check target " + ib.Check + " of the image " + name + " is building: " + st.Detail
		case ImageFailed:
			return ImageFailed, "the image " + name + " failed its check target " + ib.Check + ", so nothing of it is pushed: " + st.Detail
		default:
			return ImageUnavailable, "image " + name + " (check target " + ib.Check + "): " + st.Detail
		}
	case ib.exports():
		switch st.State {
		case ImageBuilding:
			return ImageBuilding, "the SBOM of the image " + name + " is exported (target " + ib.Target + "): " + st.Detail
		case ImageFailed:
			return ImageFailed, "the SBOM export of the image " + name + " (target " + ib.Target + ") failed: " + st.Detail
		default:
			return ImageUnavailable, "image " + name + " (SBOM export): " + st.Detail
		}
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

// previousVersion is the newest version of the repository whose publish
// passed, other than version; "" when there is none (qits-3883).
func (s *Service) previousVersion(ctx context.Context, repoID, version string) (string, error) {
	prev, err := s.queries().GetPreviousPublishedVersion(ctx, store.GetPreviousPublishedVersionParams{RepoID: repoID, Version: version})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return prev, err
}

// imageDecls are the docker artifacts the release.yml at sha declares, by
// name. A release.yml that is not there declares none; one whose build: is
// wrong is an error that says why, and a githost that does not answer is
// errUnreachable.
func (s *Service) imageDecls(ctx context.Context, repoID, sha string) (map[string]dsl.ImageDecl, error) {
	content, err := s.file(ctx, repoID, sha, dsl.ReleasePath)
	if err != nil {
		return nil, err
	}
	return imageDeclsIn(content)
}

// imageDeclsIn are the images the release.yml content declares, by name.
func imageDeclsIn(content []byte) (map[string]dsl.ImageDecl, error) {
	list, err := dsl.ReadImages(content)
	if err != nil {
		return nil, err
	}
	out := make(map[string]dsl.ImageDecl, len(list))
	for _, d := range list {
		out[d.Name] = d
	}
	return out, nil
}

// imagePlan is how one image of a release is built: its push build, the
// check targets built before it, and the stage exported after it as its
// SBOM.
type imagePlan struct {
	// ib is the push build, with what the request adds left empty.
	ib ImageBuild
	// latest also pushes :latest from the same build.
	latest bool
	// keepTimestamps is the push build's KeepTimestamps.
	keepTimestamps bool
	checks         []string
	// sbomTarget is exported into sbomDir, the directory of sbomPath.
	sbomTarget, sbomDir, sbomPath string
	// deps are the images of the release it is built after.
	deps []string
}

// imagePlans are the plans of the images names, in the order they are
// built: an image after each it names in ${IMAGE:…}, otherwise as declared.
// legacy plans an image without a build: map as legacyImageSpec would, for
// the SBOM of a version released before build: maps (qits-3883); a build
// never sets it. why says what is wrong when they cannot be ordered.
func (s *Service) imagePlans(names []string, decls map[string]dsl.ImageDecl, version, dockerfileDir string, legacy bool) ([]imagePlan, string) {
	byName := make(map[string]imagePlan, len(names))
	deps := make(map[string][]string, len(names))
	for _, name := range names {
		p, why := s.imagePlanOf(name, names, decls, version, dockerfileDir, legacy)
		if why != "" {
			return nil, why
		}
		byName[name], deps[name] = p, p.deps
	}
	ordered, why := orderImages(names, deps)
	if why != "" {
		return nil, why
	}
	out := make([]imagePlan, 0, len(ordered))
	for _, name := range ordered {
		out = append(out, byName[name])
	}
	return out, ""
}

// imagePlanOf is the plan of the image name: from its build: map when
// release.yml declares one (qits-3883), else the plain default of imageSpec,
// or with legacy the spec legacyImageSpec says it was built with.
func (s *Service) imagePlanOf(name string, names []string, decls map[string]dsl.ImageDecl, version, dockerfileDir string, legacy bool) (imagePlan, string) {
	d, ok := decls[name]
	if !ok || d.Build == nil {
		if legacy {
			return s.legacyImageSpec(name, names, version, dockerfileDir)
		}
		return imageSpec(name, version, dockerfileDir), ""
	}
	b := d.Build
	ib := ImageBuild{Version: version, Name: name, DockerfileDir: dockerfileDir, Dockerfile: "Dockerfile", Target: b.Target, TimeoutSeconds: 3600}
	if b.Dockerfile != "" {
		ib.DockerfileDir, ib.Dockerfile = path.Dir(b.Dockerfile), path.Base(b.Dockerfile)
	}
	if b.TimeoutSeconds > 0 {
		ib.TimeoutSeconds = b.TimeoutSeconds
	}
	ib.MemoryMB = b.MemoryMB
	ib.BuildArgs = b.BuildArgs(s.Platform.Domain, version)
	p := imagePlan{ib: ib, latest: b.Latest, keepTimestamps: b.KeepTimestamps, checks: slices.Clone(b.Check), deps: b.ImageRefs()}
	if b.SbomTarget != "" {
		p.sbomTarget, p.sbomDir, p.sbomPath = b.SbomTarget, d.SbomDir(), d.Sbom
	}
	return p, ""
}

// orderImages orders names so that each comes after the images deps says it
// is built after, and otherwise keeps their order. why says what is wrong
// when an image names one the release does not build, or they name each
// other in a cycle.
func orderImages(names []string, deps map[string][]string) ([]string, string) {
	for _, n := range names {
		for _, d := range deps[n] {
			if !slices.Contains(names, d) {
				return nil, fmt.Sprintf("the image %s is built from ${IMAGE:%s}, which this release does not build", n, d)
			}
		}
	}
	placed := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))
	for len(out) < len(names) {
		progress := false
		for _, n := range names {
			if placed[n] {
				continue
			}
			ready := true
			for _, d := range deps[n] {
				ready = ready && placed[d]
			}
			if ready {
				placed[n], progress = true, true
				out = append(out, n)
				break
			}
		}
		if !progress {
			var left []string
			for _, n := range names {
				if !placed[n] {
					left = append(left, n)
				}
			}
			return nil, "the images " + strings.Join(left, ", ") + " are built from each other in a cycle through ${IMAGE:…}; none can be built first"
		}
	}
	return out, ""
}

// imageSpec is the plan of an image that declares no build: map, and there
// is no other: <dockerfileDir>/Dockerfile, no target, no build args, the
// lease's default size and limit, not also pushed as latest, no checks. What
// an image needs beyond that, it declares in its build: map.
func imageSpec(name, version, dockerfileDir string) imagePlan {
	return imagePlan{ib: ImageBuild{Version: version, Name: name, DockerfileDir: dockerfileDir, Dockerfile: "Dockerfile", TimeoutSeconds: 3600}}
}

// legacyImageSpec is the spec a repository's image was built with before it
// declared build: in its release.yml (qits-3883): its Dockerfile, target,
// build args, the lease's size, its order and whether it was also pushed as
// latest, by its name. It is read only to make the SBOMs of versions
// released before that, from the Dockerfile and build args their builds
// got; it is never used to build. An image it knows no case for is plain.
func (s *Service) legacyImageSpec(name string, names []string, version, dockerfileDir string) (imagePlan, string) {
	p := imageSpec(name, version, dockerfileDir)
	ib := p.ib
	builder := func() map[string]string {
		if s.Platform.Domain == "" {
			return nil
		}
		return map[string]string{"BUILDER_IMAGE": "registry.qits." + s.Platform.Domain + "/qits/graalvmce-musl-builder:jdk-25"}
	}
	switch {
	case name == "qits/qits-platform-access-mcp-service":
		ib.Target = "service"
		ib.TimeoutSeconds = 5400
		ib.MemoryMB = max(ib.MemoryMB, NativeImageBuildMB)
		ib.BuildArgs = builder()
	case name == "qits/qits-system-runner" || name == "qits/qits-mirror-node":
		ib.TimeoutSeconds = 5400
		ib.MemoryMB = max(ib.MemoryMB, NativeImageBuildMB)
		ib.BuildArgs = builder()
	case name == "qits/build-images/release-tools":
		p.latest = true
		ib.DockerfileDir = "."
		ib.Dockerfile = "release-tools.Dockerfile"
		if s.Platform.Domain != "" {
			ib.BuildArgs = map[string]string{
				"CI_SLOT_IMAGE": "registry.qits." + s.Platform.Domain + "/qits/build-images/" + legacyCiSlot + ":" + version,
			}
		}
		// It layered the ci-slot its release pushed, so it was built after it.
		if slices.Contains(names, "qits/build-images/"+legacyCiSlot) {
			p.deps = []string{"qits/build-images/" + legacyCiSlot}
		}
	case name == legacyProjectAgentImage:
		// qits-projects-daemon's agent image (qits-3756): workspace-base
		// with the daemon image its release pushed layered on, the
		// repository's one other docker artifact at that version, built and
		// pushed before it.
		var others []string
		for _, n := range names {
			if n != legacyProjectAgentImage {
				others = append(others, n)
			}
		}
		if len(others) != 1 {
			return imagePlan{}, fmt.Sprintf("the image %s layers its repository's daemon image, and release.yml declares %d other docker artifact(s) beside it, not one", legacyProjectAgentImage, len(others))
		}
		daemon := others[0]
		p.deps = []string{daemon}
		ib.DockerfileDir = "docker"
		ib.Dockerfile = "Dockerfile.projects"
		ib.TimeoutSeconds = 5400
		if s.Platform.Domain != "" {
			ib.BuildArgs = map[string]string{
				"DAEMON_IMAGE": "registry.qits." + s.Platform.Domain + "/" + daemon + ":" + version,
			}
		}
	case strings.HasPrefix(name, "qits/build-images/"):
		p.latest = true
		dir := strings.TrimPrefix(name, "qits/build-images/")
		ib.DockerfileDir = dir
		ib.Dockerfile = "Dockerfile"
		if dir == legacyCiSlot {
			ib.Target = legacyCiSlot
		}
	}
	p.ib = ib
	return p, ""
}

// legacyCiSlot is the build image release-tools layered (legacyImageSpec's).
const legacyCiSlot = "ci-slot"

// legacyProjectAgentImage is the second docker artifact of
// qits-projects-daemon: a project agent container, docker/Dockerfile.projects,
// which layered the daemon image of the same release onto
// qits/workspace-base (qits-3756), in legacyImageSpec.
const legacyProjectAgentImage = "qits/project-agent"

// DefaultImageBuildMB is what a release image build asks when
// nothing larger is declared: the MB internal/nodehome holds it to, against the
// target's release memory and its shared buildkitd (qits-3886).
const DefaultImageBuildMB = 4000

// NativeImageBuildMB is what a GraalVM native-image build asks: the DSL's
// figure (dsl.NativeImageBuildMB, qits-4024), which the archetypes' native
// build steps declare.
const NativeImageBuildMB = dsl.NativeImageBuildMB

// imageMemoryMB is what the release's image builds ask (qits-3886): the
// largest memory the plan's build or publish phase declares for a buildkit
// step (the archetype's "build image" or "build daemon" verifies the same
// Dockerfile, as an app's "export sourcemaps" builds its stage, qits-4025;
// a repository's release.yml memory: overrides them), never below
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
		if ph.Phase != dsl.Build && ph.Phase != dsl.Publish {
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

// The step under which a release image's own builds learn their memory
// (qits-3958): phase ImageMemoryPhase, which no plan step has, owner
// platform, and the step imageMemoryStep names.
const ImageMemoryPhase = "release"

// imageMemoryStepMax is the longest step name release_step_memory keeps.
const imageMemoryStepMax = 255

// imageMemoryStep names the image build b among its repository's measured
// commands: "image <name>", and a check's target or an export's after it,
// as each builds another stage. A name too long for the column is the
// hash of it.
func imageMemoryStep(b ImageBuild) string {
	step := "image " + b.Name
	switch {
	case b.Check != "":
		step += " check " + b.Check
	case b.OutputDir != "":
		step += " export " + b.Target
	}
	if len(step) > imageMemoryStepMax {
		h := sha256.Sum256([]byte(step))
		step = "image sha256:" + hex.EncodeToString(h[:])
	}
	return step
}

// imageSized is the memory the image build b of the release at sha asks
// for, when it declares declared MB: what its own newest builds learned
// (Learned). Until one of them was measured, it learns from the release's
// build-phase buildkit steps, which build the same Dockerfile in the fold
// (build image, build daemon): the one that learned the most. The build
// that pushes the image never asks less than that step does (qits-4369):
// its own builds reuse the fold's layers and measure next to nothing, and
// one that found them gone, and compiled, was killed at that. Its own
// builds that ran out of memory count first, so one raises the figure
// either way. With no history at all it asks declared.
func (s *Service) imageSized(ctx context.Context, r store.ReleaseRequest, sha string, b ImageBuild, declared int) (int, error) {
	q := s.queries()
	own, err := q.ListStepMemory(ctx, store.ListStepMemoryParams{RepoID: r.RepoID, Phase: ImageMemoryPhase,
		Step: imageMemoryStep(b), Owner: string(dsl.OwnerPlatform), Limit: LearnWindow})
	if err != nil {
		return 0, err
	}
	var steps [][]store.ListStepMemoryRow
	if (measured(own) < LearnMinRuns || b.pushes()) && sha != "" {
		if plan, err := s.planOf(ctx, r, sha); err == nil {
			for _, st := range imageBuildSteps(plan) {
				h, err := q.ListStepMemory(ctx, store.ListStepMemoryParams{RepoID: r.RepoID, Phase: string(st.Phase),
					Step: st.Name, Owner: string(st.Owner), Limit: LearnWindow})
				if err != nil {
					return 0, err
				}
				steps = append(steps, h)
			}
		}
	}
	return learnedImage(declared, own, steps), nil
}

// learnedImage is what an image build that declares declared MB asks, from
// its own history and the history of the step among steps that learned the
// most (imageSized): the larger figure of the two or, while its own measured
// fewer than LearnMinRuns builds, what both teach together.
func learnedImage(declared int, own []store.ListStepMemoryRow, steps [][]store.ListStepMemoryRow) int {
	var best []store.ListStepMemoryRow
	most := -1
	for _, h := range steps {
		if measured(h) < LearnMinRuns {
			continue
		}
		if mb := Learned(declared, h); mb > most {
			best, most = h, mb
		}
	}
	if measured(own) >= LearnMinRuns {
		return max(Learned(declared, own), most)
	}
	return Learned(declared, append(slices.Clone(own), best...))
}

// measured counts the commands of history that ran to their end with a
// peak, as ordinary samples: a raise (qits-4034) is none.
func measured(history []store.ListStepMemoryRow) int {
	n := 0
	for _, h := range history {
		if !h.OomKilled && !h.Raise {
			n++
		}
	}
	return n
}

// imageBuildSteps are the build-phase steps of plan that build through
// BuildKit: what a release image learns from before it measured a build
// of its own.
func imageBuildSteps(plan dsl.Plan) []dsl.PlanStep {
	var out []dsl.PlanStep
	for _, ph := range plan.Phases {
		if ph.Phase != dsl.Build {
			continue
		}
		for _, st := range ph.Steps {
			if st.Buildkit {
				out = append(out, st)
			}
		}
	}
	return out
}

// imageMeasurer is the pipeline runner, which says whether an own build ran
// in its request's container, measured (pipeline.Measures).
type imageMeasurer interface {
	Measures(ref string) bool
}

// learn records what the own build l of b used, under b's
// imageMemoryStep (qits-3958), and says whether it ran out of memory under
// less than b declares, so it runs once more at that. Only a build that ran
// in its request's container was measured; one that exited 0 at more than
// b asks now ran again at its declared figure after it ran out of memory:
// it is no sample (qits-4007: it shows what that figure gives), but its
// peak is recorded as a raise (qits-4034), which lifts what the image asks
// for its next LearnWindow builds to that peak plus the margin. One that
// exited 0 after an out-of-memory kill is built, as a step passed (qits-5462),
// and teaches the kill.
func (sb *SystemImageBuilds) learn(ctx context.Context, b ImageBuild, l system.Lease) bool {
	m, ok := sb.System.(imageMeasurer)
	if !ok || !m.Measures(l.ID) || l.ExitCode == nil {
		return false
	}
	_, mb, ok := imageRunOf(l.ID)
	if !ok {
		return false
	}
	limit, asks := commandMB(mb), b.MemoryMB
	if asks <= 0 {
		asks = DefaultImageBuildMB
	}
	log := lastPageOf(ctx, sb.System, l.ID)
	oom := ranOutOfMemory(l, log) || *l.ExitCode != 0 && OutOfMemory(log)
	killed := oom || lostToMemory(l, log)
	raise := *l.ExitCode == 0 && limit > asks && !killed
	if sb.DB != nil && b.Repository != "" && (*l.ExitCode == 0 && limit <= asks || killed || raise) {
		if err := recordPeak(ctx, store.Open(sb.DB), store.InsertStepMemoryParams{
			RepoID: b.Repository, Phase: ImageMemoryPhase, Step: imageMemoryStep(b), Owner: string(dsl.OwnerPlatform),
			LimitMb: int32(limit), Raise: raise}, log, killed); err != nil && sb.Log != nil {
			sb.Log.Warn("an image build's memory peak was not recorded", "image", b.Name, "command", l.ID, "error", err)
		}
	}
	return oom && limit < b.DeclaredMB
}

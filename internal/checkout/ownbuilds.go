package checkout

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// A release run builds its images itself (qits-3959). An image build — a
// step's (build image, the exports) or a release image's (SystemImageBuilds)
// — is a command in the request's own container, like any other step:
// rootless BuildKit runs there for the one command, under the command's
// memory, which grows the container as every step's does. No run waits for
// another request's build at the node's one shared builder.
//
// The request's container asks for the builder in its spec
// (ImageBuilderEnv, and a numeric uid). The runner gives it leave to make
// user namespaces (qits-system-runner-daemon, SlotPolicy.imageBuilder; on an
// AppArmor host the builder container runs apparmor=unconfined). The builder
// is missing only on an older runner, or in an image without the tools.
// Where it is, the command exits OwnBuildUnavailable before it
// builds anything, and the build goes to the shared builder as an
// IMAGE_BUILD lease, as before. That is the one fallback; the container is
// then known to have no builder, and its later builds go there at once.
//
// An own build carries no credential (qits-4259, on qits-4249 and owner
// decision (a) on qits-3601): a request's container holds none, not even
// for one command. It builds from the worktree, never from the git host, and
// pulls the platform's images and the cache of the release before through
// the node's image cache (RegistryConfigEnv), which reads the registry with
// the node's own credential. A release image's push is two commands: its
// build in the request's container exports the image as an OCI image layout
// onto the request's volume (ImageLayout), and the target's preparer pushes
// that layout with the build's push token (ImagePushScript), the same image
// by its digest, from the layers the build made. Neither waits at a shared
// gate. Only the shared builder, the fallback, is given the token to push
// itself, outside every request's container.

// ImageBuilderEnv and ImageBuilderRootless are the request container's ask
// for its own image builder (the runner's SystemRunnerProtocol names).
const (
	ImageBuilderEnv      = "QITS_RELEASE_IMAGE_BUILDER"
	ImageBuilderRootless = "rootless-buildkit"
)

// RegistryConfigEnv is what the runner gives a container with its own
// image builder (SystemRunnerProtocol.RELEASE_BUILDKIT_REGISTRY_CONFIG):
// base64 of the [registry."<host>"] tables of the node's shared buildkitd,
// its image cache first, and nothing else.
const RegistryConfigEnv = "QITS_RELEASE_BUILDKIT_REGISTRY_CONFIG"

// BuilderUID is the build user of the release images (ci-slot,
// release-tools) by number: a container that may make user namespaces runs
// as a numeric uid, as a name could be root in its image.
const BuilderUID = "1001"

// OwnBuildUnavailable is the exit code of an own build that found no
// builder in its container; the build then goes to the shared builder.
const OwnBuildUnavailable = 75

// OwnBuildNeedsRunner is the exit code of an own build whose Dockerfile needs what only
// the runner's builder may do (qits-5760): a container that builds for itself may make no
// network, nor may a builder of internal/imagebuilder. It built nothing, or nothing that
// counts, and goes to the runner's builder alone: the container keeps its own for the rest.
const OwnBuildNeedsRunner = 74

// NoRunnerBuilderEnv, with any value, says to an own build that its container is not a
// lease of qits-system, so there is no runner's builder to go to: it fails and says why.
// Who requests the container from nodes-control sets it (qits-5342).
const NoRunnerBuilderEnv = "QITS_RELEASE_NO_RUNNER_BUILDER"

// toRunner says whether an own build that exited so goes to the runner's builder.
func toRunner(exit int) bool { return exit == OwnBuildUnavailable || exit == OwnBuildNeedsRunner }

// RegistryAuthEnv is the registry auth of an image build, as
// SystemImageBuilds gives it (a docker config's auths, with the build's
// own token).
const RegistryAuthEnv = "QITS_IMAGE_BUILD_REGISTRY_AUTH"

// ReleaseWorktreeEnv names, beside a release image build from git
// (qits-3952), the worktree it builds from where it is an own build: the
// request's container fetches nothing from the git host, as it holds no
// token to fetch with (qits-4259). The shared builder does not read it.
const ReleaseWorktreeEnv = "QITS_IMAGE_BUILD_RELEASE_WORKTREE"

// The own build's variables. Each value is checked before it is set.
const (
	ownWorktree    = "QITS_IMAGE_BUILD_WORKTREE"
	ownDockerDir   = "QITS_IMAGE_BUILD_DOCKERFILE_DIR"
	ownDockerfile  = "QITS_IMAGE_BUILD_DOCKERFILE"
	ownTarget      = "QITS_IMAGE_BUILD_TARGET"
	ownLayout      = "QITS_IMAGE_BUILD_LAYOUT"
	ownOutputDir   = "QITS_IMAGE_BUILD_OUTPUT_DIR"
	ownCacheFrom   = "QITS_IMAGE_BUILD_CACHE_FROM"
	ownCacheInline = "QITS_IMAGE_BUILD_CACHE_INLINE"
	ownArgCount    = "QITS_IMAGE_BUILD_ARGS"
	ownArgPrefix   = "QITS_IMAGE_BUILD_ARG_"
	ownTimeout     = "QITS_IMAGE_BUILD_TIMEOUT"
	// ownKeepTimes is set, to 1, only for an image that keeps its layers'
	// file times (qits-5243).
	ownKeepTimes = "QITS_IMAGE_BUILD_KEEP_TIMESTAMPS"
	// ownShared asks for the node's shared builder (qits-5447).
	ownShared = target.EnvSharedBuild
)

// imageRunRefRule is the command id of a release image's own build: its
// owner ref's hash and the MB it holds, so a restarted process reads the
// memory of a build still running back from the id alone (recover), and,
// from its second run on, the run's number: a build whose command ended
// without a result runs again under a new id, as no command id is run
// twice.
var imageRunRefRule = regexp.MustCompile(`^imgr-([0-9a-f]{16})-([0-9]{1,6})(?:-([0-9]{1,2}))?$`)

// ownRunsMax is how often a release image's build runs in the request's
// container when its command ends without a result (the runner lost it, its
// container went). Then it takes the shared builder.
const ownRunsMax = 3

// imageOwnerRefRule is a release image build's owner ref
// (imageBuildOwnerRef).
var imageOwnerRefRule = regexp.MustCompile(`^img-([0-9a-f]{16})$`)

// imageRunRef is the command id of the n-th run of ownerRef's own build of
// mb MB.
func imageRunRef(ownerRef string, mb, n int) string {
	ref := "imgr-" + strings.TrimPrefix(ownerRef, "img-") + "-" + strconv.Itoa(mb)
	if n > 1 {
		ref += "-" + strconv.Itoa(n)
	}
	return ref
}

// imageRunOf answers the owner ref and MB of an own build's command id.
func imageRunOf(ref string) (ownerRef string, mb int, ok bool) {
	m := imageRunRefRule.FindStringSubmatch(ref)
	if m == nil {
		return "", 0, false
	}
	mb, _ = strconv.Atoi(m[2])
	return "img-" + m[1], mb, true
}

// execRef says whether ref names a command the pipeline runs: a step's, a
// release image's own build, or the preparer's push of its image.
func execRef(ref string) bool {
	return stepOwnerRef.MatchString(ref) || imageRunRefRule.MatchString(ref) || imagePushRefRule.MatchString(ref)
}

// imageCommandOwner answers the owner ref of a release image's command: its
// own build's or its push's.
func imageCommandOwner(ref string) (string, bool) {
	if owner, _, ok := imageRunOf(ref); ok {
		return owner, true
	}
	return imagePushOf(ref)
}

var (
	ownPathRule   = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._/-]{0,255}$`)
	ownNameRule   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	ownImageRule  = regexp.MustCompile(`^[a-z0-9.:-]+(/[a-z0-9._-]+)+(:[A-Za-z0-9._-]{1,128})?$`)
	ownArgKeyRule = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	digestRule    = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// ownPath checks a path relative to the worktree or the volume: no
// absolute path, no step out of it.
func ownPath(what, p string) error {
	if !ownPathRule.MatchString(p) || slices.Contains(strings.Split(p, "/"), "..") {
		return fmt.Errorf("the image build's %s %q is no plain relative path", what, p)
	}
	return nil
}

// ownBuildLease is l, an IMAGE_BUILD lease, as a command in the request's
// container: the same build, digest, cache and output, and no credential
// (qits-4259). A release image's push exports its image to ImageLayout
// instead, for the preparer to push. err says why it cannot be one (a value
// it cannot be given safely, a lease of no request, a push of no release
// image); such a build takes the shared builder.
func ownBuildLease(l system.StepLease) (system.StepLease, error) {
	ib := l.ImageBuild
	if ib == nil || l.WorkKey == "" || l.Place == apigen.ReleaseStepPlacePreparer.String() {
		return system.StepLease{}, errors.New("it is no image build of a request")
	}
	id := l.OwnerRef
	image := imageOwnerRefRule.MatchString(l.OwnerRef)
	switch {
	case image:
		id = imageRunRef(l.OwnerRef, commandMB(l.MemoryMB), 1)
	case !stepOwnerRef.MatchString(l.OwnerRef):
		return system.StepLease{}, fmt.Errorf("its owner ref %q names no step and no release image", l.OwnerRef)
	}
	if ib.Context != "" && ib.Context != "." {
		return system.StepLease{}, fmt.Errorf("its context %q is not its worktree", ib.Context)
	}
	env := map[string]string{}
	// A build from the commit on the git host (qits-3952) builds from its
	// worktree here: the container holds no token to fetch the commit with.
	wt := ib.Worktree
	if l.Env[GitURLEnv] != "" {
		wt = l.Env[ReleaseWorktreeEnv]
		if wt == "" {
			return system.StepLease{}, errors.New("it builds from the git host and names no worktree to build from instead")
		}
	}
	if wt == "" {
		wt = "."
	}
	if err := ownPath("worktree", wt); err != nil {
		return system.StepLease{}, err
	}
	env[ownWorktree] = wt
	// A build that names no Dockerfile directory finds it as the shared
	// builder does (SlotPolicy): the worktree's own when it has one, else
	// docker/. The script decides, as only the worktree knows.
	if dir := ib.DockerfileDir; dir != "" {
		if err := ownPath("Dockerfile directory", dir); err != nil {
			return system.StepLease{}, err
		}
		env[ownDockerDir] = dir
	}
	dockerfile := ib.Dockerfile
	if dockerfile == "" {
		dockerfile = "Dockerfile"
	}
	if !ownNameRule.MatchString(dockerfile) {
		return system.StepLease{}, fmt.Errorf("its Dockerfile %q is no plain file name", dockerfile)
	}
	env[ownDockerfile] = dockerfile
	if ib.Target != "" {
		if !ownNameRule.MatchString(ib.Target) {
			return system.StepLease{}, fmt.Errorf("its target %q is no plain name", ib.Target)
		}
		env[ownTarget] = ib.Target
	}
	switch {
	case ib.Push:
		// The push itself is the preparer's (ImagePushScript), with the
		// token this command is never given.
		if !image {
			return system.StepLease{}, errors.New("it pushes, and only a release image's build is pushed by the preparer")
		}
		env[ownLayout] = ImageLayout(l.OwnerRef)
		if ib.CacheInline {
			env[ownCacheInline] = "1"
		}
		if l.KeepTimestamps {
			env[ownKeepTimes] = "1"
		}
	case ib.OutputDir != "":
		if err := ownPath("output directory", ib.OutputDir); err != nil {
			return system.StepLease{}, err
		}
		env[ownOutputDir] = ib.OutputDir
	}
	if ib.CacheFrom != "" {
		if !ownImageRule.MatchString(ib.CacheFrom) {
			return system.StepLease{}, fmt.Errorf("its cache %q is no plain image reference", ib.CacheFrom)
		}
		env[ownCacheFrom] = ib.CacheFrom
	}
	keys := make([]string, 0, len(ib.BuildArgs))
	for k := range ib.BuildArgs {
		if !ownArgKeyRule.MatchString(k) {
			return system.StepLease{}, fmt.Errorf("its build arg %q is no plain name", k)
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for i, k := range keys {
		env[ownArgPrefix+strconv.Itoa(i)] = k + "=" + ib.BuildArgs[k]
	}
	env[ownArgCount] = strconv.Itoa(len(keys))
	// No credential goes with it (qits-4259): not the registry auth or the
	// git token SystemImageBuilds gives a release image's build for the
	// shared builder, not a step's token. Its pulls go through the node's
	// image cache.
	timeout := l.TimeoutSeconds
	if timeout <= 0 {
		timeout = 3600
	}
	env[ownTimeout] = strconv.Itoa(timeout)
	env["QITS_RELEASE_STEP"] = OwnBuildScript
	out := l
	out.OwnerRef, out.Env, out.ImageBuild, out.Place, out.SecretFiles = id, env, nil, apigen.ReleaseStepPlaceContainer.String(), false
	return out, nil
}

// ownOwner is the owner ref the shared builder's lease of an own build
// carries: the release image's, or the step's.
func ownOwner(ref string) string {
	if owner, _, ok := imageRunOf(ref); ok {
		return owner
	}
	return ref
}

// digestFromLog reads an own build's digest from its log: the line
// QITS_IMAGE_DIGEST=<digest> the script prints last, as the runner reads an
// IMAGE_BUILD lease's. layout is the image layout a release image's build
// exported, from its line QITS_IMAGE_LAYOUT=<path> (qits-4259), "" for a
// build that exported none. The preparer's push prints its digest the same
// way. err is why the log could not be read to its end, nil when it was.
func (p *pipeline) digestFromLog(ctx context.Context, cid, ref string) (digest, layout string, err error) {
	after := ""
	for range 256 {
		page, err := p.t.Log(ctx, cid, ref, after)
		if err != nil {
			return digest, layout, err
		}
		for _, line := range strings.Split(page.Text, "\n") {
			line = strings.TrimSpace(line)
			if d, ok := strings.CutPrefix(line, "QITS_IMAGE_DIGEST="); ok && digestRule.MatchString(d) {
				digest = d
			}
			if d, ok := strings.CutPrefix(line, "QITS_IMAGE_LAYOUT="); ok && ownPath("layout", d) == nil {
				layout = d
			}
		}
		if page.Next == "" || page.Next == after {
			break
		}
		after = page.Next
	}
	return digest, layout, nil
}

// pushedDigest answers the digest the preparer's push ref, which exited 0
// in container cid, pushed: the one its log names. The push exits 0 only
// once every name it pushed answered the digest its build made, so a log
// that cannot be read, as the step daemon withholds the log of a step that
// took a secret once it restarted (target.ErrLogWithheld, qits-4267), answers
// the build's digest, stored with the push. Otherwise "" and why.
func (p *pipeline) pushedDigest(ctx context.Context, cid, ref string) (digest, why string) {
	digest, _, err := p.digestFromLog(ctx, cid, ref)
	if digest != "" {
		return digest, ""
	}
	if err == nil {
		return "", "its log names no digest"
	}
	why = "its log could not be read: " + err.Error()
	owner, _ := imageCommandOwner(ref)
	b, gerr := p.s.queries().GetImageBuild(ctx, owner)
	if gerr != nil || b.LeaseID == nil || *b.LeaseID != ref || !digestRule.MatchString(b.Digest) {
		return "", why + ", and no build's digest is stored with it"
	}
	p.s.log().Warn("the preparer's push exited 0 and its log could not be read; it pushed the digest its build made, which it compares before it exits 0",
		"command", ref, "container", cid, "digest", b.Digest, "error", err)
	return b.Digest, ""
}

// unavailableWhy reads why an own build found no builder from its log: the
// line `qits-release: <why>; this image builds on the node's shared builder`
// the script prints. "" when there is none.
func (p *pipeline) unavailableWhy(ctx context.Context, cid, ref string) string {
	after, why := "", ""
	for range 256 {
		page, err := p.t.Log(ctx, cid, ref, after)
		if err != nil {
			return why
		}
		for _, line := range strings.Split(page.Text, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "qits-release: ") && strings.Contains(line, "this image builds on the node's shared builder") {
				why = line
			}
		}
		if page.Next == "" || page.Next == after {
			break
		}
		after = page.Next
	}
	return why
}

// goesToRunner logs that an own build goes to the runner's builder (toRunner), with the reason
// its script printed. With OwnBuildUnavailable the container has no builder, and its later
// builds go there at once.
func (p *pipeline) goesToRunner(ctx context.Context, cid, ref string, exit int) {
	if exit == OwnBuildNeedsRunner {
		p.s.log().Info("an image build needs the runner's builder", "command", ref, "container", cid, "why", p.unavailableWhy(ctx, cid, ref))
		return
	}
	p.mu.Lock()
	p.unbuilt[cid] = true
	p.mu.Unlock()
	p.s.log().Warn("the request's container has no image builder of its own; the build takes the shared builder",
		"command", ref, "container", cid, "why", p.unavailableWhy(ctx, cid, ref))
}

// startOwn starts l, an IMAGE_BUILD lease, in the request's container, or
// on the shared builder where it cannot run there.
func (p *pipeline) startOwn(ctx context.Context, l system.StepLease) (system.Lease, error) {
	e, err := ownBuildLease(l)
	if err != nil {
		p.s.log().Warn("an image build takes the shared builder", "request", l.WorkKey, "owner", l.OwnerRef, "why", err)
		return p.startShared(ctx, atDeclared(l))
	}
	p.s.Platform.tellModulePrefix(e.Env)
	if p.sharesBuilder(ctx, l.WorkKey) {
		e.Env[ownShared] = sharedImage(l)
	}
	if p.noBuilder(ctx, l.WorkKey) {
		p.s.log().Warn("an image build takes the shared builder: the request's container has no image builder of its own", "request", l.WorkKey, "owner", l.OwnerRef)
		return p.toShared(ctx, e.OwnerRef, l)
	}
	if err := credentialInContainer(e); err != nil {
		return system.Lease{}, err
	}
	if owner, mb, image := imageRunOf(e.OwnerRef); image {
		ref, shared, err := p.freshRun(ctx, l.WorkKey, owner, mb)
		if err != nil {
			return system.Lease{}, err
		}
		if shared {
			return p.toShared(ctx, ref, l)
		}
		e.OwnerRef = ref
	}
	p.mu.Lock()
	p.builds[e.OwnerRef] = l
	p.pending[e.OwnerRef] = e
	p.mu.Unlock()
	return p.try(ctx, e)
}

// sharedImage names what l builds, the same in every release: the repository,
// the Dockerfile and its target. A build that pushes also says the image and
// version it publishes: the node keeps the layers of base images alone, and
// knows them by the pins (qits-5565).
func sharedImage(l system.StepLease) string {
	ib := l.ImageBuild
	name := l.Builds
	if name == "" {
		name = l.ProjectID
	}
	what := []string{name, ib.DockerfileDir, ib.Dockerfile, ib.Target}
	if ib.Push {
		what = append(what, ib.Image)
	}
	return strings.Join(what, "|")
}

// sharesBuilder says whether the target that holds the request's volume
// builds images on its shared builder.
func (p *pipeline) sharesBuilder(ctx context.Context, workKey string) bool {
	if slices.Contains(p.s.SharedBuilders, "*") {
		return true
	}
	if len(p.s.SharedBuilders) == 0 && p.s.HasImageBuilder == nil {
		return false
	}
	v, err := p.s.queries().GetVolumeByWorkKey(ctx, workKey)
	if err != nil || v.TargetID == nil {
		return false
	}
	if p.s.HasImageBuilder != nil && p.s.HasImageBuilder(ctx, *v.TargetID) {
		return true
	}
	return len(p.s.SharedBuilders) > 0 && slices.Contains(p.s.SharedBuilders, p.s.targetNames(ctx)[*v.TargetID])
}

// freshRun answers the command id a release image's own build runs under
// now: the first of its runs the request's live container has not ended. A
// run still going is followed, never started twice. shared says the build
// takes the shared builder: a run found no builder, or every run ended
// without a result.
func (p *pipeline) freshRun(ctx context.Context, workKey, owner string, mb int) (ref string, shared bool, err error) {
	cid := p.liveContainer(ctx, workKey)
	for n := 1; n <= ownRunsMax; n++ {
		ref = imageRunRef(owner, mb, n)
		if cid == "" {
			return ref, false, nil
		}
		e, err := p.state(ctx, cid, ref)
		switch {
		case errors.Is(err, target.ErrNotFound):
			return ref, false, nil
		case err != nil:
			return "", false, err
		case e.State == target.ExecRunning:
			return ref, false, nil
		case e.State == target.ExecExited && e.ExitCode != nil && *e.ExitCode == OwnBuildNeedsRunner:
			return ref, true, nil
		case e.State == target.ExecExited && e.ExitCode != nil && *e.ExitCode == OwnBuildUnavailable:
			p.mu.Lock()
			p.unbuilt[cid] = true
			p.mu.Unlock()
			p.s.log().Warn("an image build takes the shared builder: the request's container has no image builder of its own",
				"request", workKey, "owner", owner, "command", ref, "container", cid, "why", p.unavailableWhy(ctx, cid, ref))
			return ref, true, nil
		}
	}
	p.s.log().Warn("an image's own build ended without a result too often; it takes the shared builder", "request", workKey, "owner", owner)
	return ref, true, nil
}

// liveContainer answers the id of the request's live container, or "".
func (p *pipeline) liveContainer(ctx context.Context, workKey string) string {
	q := p.s.queries()
	v, err := q.GetVolumeByWorkKey(ctx, workKey)
	if err != nil {
		return ""
	}
	row, err := q.LiveContainer(ctx, v.RequestID)
	if err != nil || row.ContainerID == nil {
		return ""
	}
	return *row.ContainerID
}

// noBuilder says whether the request's live container is known to have no
// image builder of its own.
func (p *pipeline) noBuilder(ctx context.Context, workKey string) bool {
	cid := p.liveContainer(ctx, workKey)
	if cid == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.unbuilt[cid]
}

// startShared starts l on the shared builder, while its build still holds
// the token l carries (holdsToken).
func (p *pipeline) startShared(ctx context.Context, l system.StepLease) (system.Lease, error) {
	if err := p.holdsToken(ctx, l); err != nil {
		return system.Lease{}, err
	}
	return p.System.StartStep(ctx, l)
}

// toShared starts the shared builder's lease of the own build ref, l. Its
// answer carries ref: the caller follows the build by it (sharedStep).
func (p *pipeline) toShared(ctx context.Context, ref string, l system.StepLease) (system.Lease, error) {
	l = atDeclared(l)
	got, err := p.startShared(ctx, l)
	if system.Exists(err) {
		var found bool
		if got, found, err = p.System.FindStep(ctx, l.OwnerRef); err == nil && !found {
			err = errors.New("qits-system holds a lease for " + l.OwnerRef + " and lists none")
		}
	}
	if err != nil {
		return system.Lease{}, err
	}
	p.mu.Lock()
	p.shared[ref] = got.ID
	delete(p.builds, ref)
	delete(p.pending, ref)
	p.mu.Unlock()
	p.s.transient.ok(transientCommandStart + ref)
	got.ID = ref
	return got, nil
}

// atDeclared is l as the shared builder takes it: at the figure it
// declares, not one it learned (qits-3958): nothing measures a build
// there, so it could not learn that it ran out of memory.
func atDeclared(l system.StepLease) system.StepLease {
	l.MemoryMB = max(l.MemoryMB, l.DeclaredMB)
	return l
}

// Measures says whether the release image's own build ref runs in its
// request's container, where Measured reports its peak, and not on the
// shared builder (qits-3958).
func (p *pipeline) Measures(ref string) bool {
	if !imageRunRefRule.MatchString(ref) {
		return false
	}
	_, shared := p.sharedOf(ref)
	return !shared
}

// sharedOf answers the shared builder's lease an own build ref went to.
func (p *pipeline) sharedOf(ref string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	id, ok := p.shared[ref]
	return id, ok
}

// sharedStep reads the shared builder's lease id of the own build ref.
func (p *pipeline) sharedStep(ctx context.Context, ref, id string) (system.Lease, bool, error) {
	l, found, err := p.System.Step(ctx, id)
	if err != nil || !found {
		return l, found, err
	}
	l.ID = ref
	return l, true, nil
}

// ownExited handles the exit of the own build ref in container cid: one
// that found no builder goes to the shared builder, a release image's build
// answers the digest it built and the layout it exported, and the
// preparer's push of an image the digest it pushed. Any other command's
// exit is l as it is.
func (p *pipeline) ownExited(ctx context.Context, cid, ref string, l system.Lease) (system.Lease, bool, error) {
	if imagePushRefRule.MatchString(ref) {
		if l.State == system.Exited && l.ExitCode != nil && *l.ExitCode == 0 {
			l.Digest, l.Detail = p.pushedDigest(ctx, cid, ref)
		}
		return l, true, nil
	}
	_, _, image := imageRunOf(ref)
	if image && (l.State == system.Failed || l.State == system.Exited && l.ExitCode == nil) {
		// A release image's command that ended with no result: its
		// container went, or it was cancelled. Its build is asked again
		// (SystemImageBuilds), under a new command id (freshRun).
		p.s.log().Info("an image's own build ended without a result; it is asked again", "command", ref, "container", cid, "why", l.Detail)
		p.forget(ref)
		return system.Lease{}, false, nil
	}
	if l.State != system.Exited || l.ExitCode == nil {
		return l, true, nil
	}
	p.mu.Lock()
	orig, known := p.builds[ref]
	p.mu.Unlock()
	if !image && !known {
		// A step's own command, or a step's own build this process did
		// not start: its exit stands, unless a shared lease took it over.
		if toRunner(*l.ExitCode) {
			if got, found, err := p.findLease(ctx, ref); err == nil && found {
				p.mu.Lock()
				p.shared[ref] = got.ID
				p.mu.Unlock()
				p.goesToRunner(ctx, cid, ref, *l.ExitCode)
				got.ID = ref
				return got, true, nil
			}
		}
		return l, true, nil
	}
	if *l.ExitCode == 0 {
		if image {
			// A log that cannot be read leaves both unknown, never "no
			// layout" (qits-5285): followLease reads it again.
			l.Digest, l.Layout, l.LogErr = p.digestFromLog(ctx, cid, ref)
		}
		p.forget(ref)
		return l, true, nil
	}
	if !toRunner(*l.ExitCode) {
		p.forget(ref)
		return l, true, nil
	}
	p.goesToRunner(ctx, cid, ref, *l.ExitCode)
	if known && !image {
		got, err := p.toShared(ctx, ref, orig)
		return got, err == nil, err
	}
	// A release image's build, or one of a process that restarted: the
	// shared builder's lease of it, if one was started; else the build is
	// asked again (SystemImageBuilds.startLease), which goes to the shared
	// builder from what it asks, with its fallbacks (a qits-system that
	// refuses a build from git builds from the worktree).
	p.forget(ref)
	got, found, err := p.findLease(ctx, ownOwner(ref))
	if err != nil {
		return system.Lease{}, false, err
	}
	if !found {
		return system.Lease{}, false, nil
	}
	p.mu.Lock()
	p.shared[ref] = got.ID
	p.mu.Unlock()
	got.ID = ref
	return got, true, nil
}

// forget drops what the pipeline kept of an own build that ended.
func (p *pipeline) forget(ref string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.builds, ref)
}

// ownWhere finds where a release image's command runs after a restart:
// its own build in its request's live container, its push in the preparer
// that knows it, else in the one of the target that holds the request's
// volume.
func (p *pipeline) ownWhere(ctx context.Context, ref string) (string, error) {
	owner, ok := imageCommandOwner(ref)
	if !ok {
		return "", nil
	}
	q := p.s.queries()
	b, err := q.GetImageBuild(ctx, owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if imagePushRefRule.MatchString(ref) {
		// It runs where it was started: its request may have moved since
		// (qits-5444).
		// Those that could be read: with none of them it is looked for on the request's node.
		cs, _ := p.t.Preparers(ctx)
		for _, c := range cs {
			if _, err := p.state(ctx, c.ID, ref); err == nil {
				return c.ID, nil
			}
		}
		v, err := q.GetVolume(ctx, b.RequestID)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && v.TargetID == nil {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		return p.preparerID(ctx, *v.TargetID, v.WorkKey)
	}
	row, err := q.LiveContainer(ctx, b.RequestID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && row.ContainerID == nil {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return *row.ContainerID, nil
}

// ownRunning reads back the release images' own builds still running in
// the request's container (recover).
func (p *pipeline) ownRunning(ctx context.Context, containerID, requestID string, found map[string]int) error {
	builds, err := p.s.queries().ListBuildingImageBuilds(ctx, requestID)
	if err != nil {
		return err
	}
	for _, b := range builds {
		if b.LeaseID == nil {
			continue
		}
		ref := *b.LeaseID
		_, mb, ok := imageRunOf(ref)
		if !ok {
			continue
		}
		p.mu.Lock()
		_, known := p.need[containerID][ref]
		_, waits := p.pending[ref]
		p.mu.Unlock()
		if known || waits {
			continue
		}
		e, err := p.state(ctx, containerID, ref)
		if errors.Is(err, target.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if e.State == target.ExecRunning {
			found[ref] = commandMB(mb)
		}
	}
	return nil
}

// ownHeld says whether a release image's command ref (its own build, its
// push) is still its build's (prune): its build is not stored yet, or
// BUILDING under it.
func (p *pipeline) ownHeld(ctx context.Context, ref string) bool {
	owner, ok := imageCommandOwner(ref)
	if !ok {
		return false
	}
	b, err := p.s.queries().GetImageBuild(ctx, owner)
	if errors.Is(err, pgx.ErrNoRows) {
		// SystemImageBuilds without a database stores no build.
		return true
	}
	// It stores a build's lease once its start answers: until then any
	// command of the build may be the one it asks for.
	return err != nil || b.State == ImageBuilding && (b.LeaseID == nil || *b.LeaseID == ref)
}

// tryPendingImages tries any release image's own build or preparer push waiting
// in pending (for example while its container starts/grows memory or waits for
// a preparer slot), so a lease/exec wake starts it in checkout's pass without
// waiting for ReleasePass.
func (p *pipeline) tryPendingImages(ctx context.Context) error {
	p.mu.Lock()
	var waits []system.StepLease
	for ref, l := range p.pending {
		if imageRunRefRule.MatchString(ref) || imagePushRefRule.MatchString(ref) {
			waits = append(waits, l)
		}
	}
	p.mu.Unlock()
	for _, l := range waits {
		if _, err := p.try(ctx, l); err != nil && ctx.Err() != nil {
			return err
		}
	}
	return nil
}

// OwnBuildScript is the command of an own build, run by bash in the
// request's container with the variables above. It never splices a value
// into its text. It exits OwnBuildUnavailable, having built nothing, when
// the container has no builder of its own or rootless BuildKit cannot start
// in it; with NoRunnerBuilderEnv it fails instead. It holds no credential and pushes nothing (qits-4259): its docker
// config is empty, and a release image's build exports the image as an OCI
// image layout at QITS_IMAGE_BUILD_LAYOUT under the volume's root, after it
// cleared the layouts of the builds before (.qits-images), and prints
// QITS_IMAGE_LAYOUT=<path> after its digest. The preparer pushes it, and
// removes it once the push ended; a build that fails removes what it
// exported itself (qits-4285). It runs in the request's container, which
// sees no other request's directory.
//
// buildkitd's state is in the request's volume (.qits-buildkit), so every
// build of the request — an image's checks, build and export, the request's
// other images and its next fold's — reuses the layers the one before it
// made, and the layer cache of the release before (QITS_IMAGE_BUILD_CACHE_FROM)
// comes in from the registry as on the shared builder. One build of the
// request at a time holds that state (flock); a second waits for it.
//
// On a target with a shared builder (Service.SharedBuilders, qits-5447) the
// build gets its address in QITS_IMAGE_BUILD_BUILDKIT_HOST (daemontarget),
// and runs there: its base images are unpacked once
// for the node, and the runner deletes what nothing needs. The script waits
// for a builder that went away and builds again, once; one that does not
// answer or stays away leaves the build to the request's own. So does a step that is
// killed for want of memory in a builder of internal/imagebuilder, and a build that such a
// builder loses for the same reason (qits-5760). Such a
// builder takes the build with the certificate that came with its address, and keeps the
// cache mounts of each project apart; the runner's builder has neither.
// QITS_IMAGE_SHARED_BUILD=1 tells the reader of the log that the build's
// memory was the shared builder's.
//
// "RUN --network=none" and a frontend image ("# syntax=") need a network of their own,
// which neither of the two builders may make: the seccomp profiles of nodes-control and of
// the runner forbid it. BuildKit's log does not even say so for a frontend image. So the
// script reads the Dockerfile first, and exits OwnBuildNeedsRunner for one that has them,
// in whatever stage; with NoRunnerBuilderEnv it fails and names the line.
//
// buildkitd pulls as the shared builder does: the runner gives a container
// with its own builder the node's buildkitd registry tables
// (RegistryConfigEnv), which the script writes to buildkitd.toml in the
// run's temp dir and starts buildkitd with. Without them it starts without
// a config.
//
// Each line buildctl prints gets its time in brackets, and each full minute
// without one a line that says so (stamp, qits-5234), so that a slow build
// and a hung one can be told apart. In brackets, as a client that saw a line
// start with a bare time leaves lines without one out (lineStamp). This runs
// in every image build of the platform, the one that would repair it too, so:
//   - buildctl's exit code alone decides (PIPESTATUS), whatever stamp does.
//   - stamp ends at the line the script writes after buildctl ended, never
//     only at the pipe's end, which a process left behind could keep open.
//   - stamp ignores the signals of a cancel, to print what buildctl says last.
//   - where its loop fails, cat takes the rest, so buildctl keeps its reader.
//   - a bash that cannot print times runs buildctl as before, with no pipe.
//
// The lines read from their start (QITS_IMAGE_DIGEST, QITS_IMAGE_LAYOUT,
// unavailable's) are the script's own and take no time. No process is
// started per line. QITS_IMAGE_BUILD_QUIET_SECONDS is set by tests alone.
const OwnBuildScript = `set -euo pipefail
exec 2>&1
unavailable() {
  if [ -n "${QITS_RELEASE_NO_RUNNER_BUILDER:-}" ]; then
    echo "qits-release: $1, and this node has no other image builder for it"
    exit 1
  fi
  echo "qits-release: $1; this image builds on the node's shared builder"
  exit 75
}
[ "${QITS_RELEASE_IMAGE_BUILDER:-}" = rootless-buildkit ] || unavailable "this container has no image builder of its own"
for c in buildkitd buildctl rootlesskit newuidmap newgidmap flock timeout; do
  command -v "$c" >/dev/null 2>&1 || unavailable "$c is not in this image"
done
root=${QITS_RELEASE_ROOT:?}
state="$root/.qits-buildkit"
mkdir -p "$state"
exec 9>"$state.lock"
flock 9
run=$(mktemp -d /tmp/qits-buildkit.XXXXXX)
cfg=$(mktemp -d /tmp/qits-docker-cfg.XXXXXX)
meta=$(mktemp /tmp/qits-build-meta.XXXXXX)
bk=''
cleanup() {
  st=$?
  if [ -n "$bk" ]; then kill "$bk" 2>/dev/null || true; wait "$bk" 2>/dev/null || true; fi
  rm -rf -- "$run" "$cfg" "$meta"
  if [ -n "${tlsdir:-}" ]; then rm -rf -- "$tlsdir"; fi
  if [ "$st" -ne 0 ] && [ -n "${QITS_IMAGE_BUILD_LAYOUT:-}" ]; then
    # A failed build's layout is never pushed (qits-4285).
    rm -rf -- "$root/$QITS_IMAGE_BUILD_LAYOUT" || true
  fi
}
trap cleanup EXIT
printf '{}' > "$cfg/config.json"
export DOCKER_CONFIG="$cfg"
ctx="$root/$QITS_IMAGE_BUILD_WORKTREE"
export XDG_RUNTIME_DIR="$run"
bkconfig=()
if [ -n "${QITS_RELEASE_BUILDKIT_REGISTRY_CONFIG:-}" ]; then
  # The node's registry tables, as the shared builder pulls with them
  # (qits-3959): its image cache first, then the mirrors. An older runner
  # gives none, and buildkitd starts without a config, as before.
  printf '%s' "$QITS_RELEASE_BUILDKIT_REGISTRY_CONFIG" | base64 -d > "$run/buildkitd.toml" 2>/dev/null ||
    unavailable "the node's registry configuration does not decode"
  bkconfig=(--config "$run/buildkitd.toml")
fi
cd "$ctx"
dfdir=${QITS_IMAGE_BUILD_DOCKERFILE_DIR:-}
if [ -z "$dfdir" ]; then
  # As the shared builder: the worktree's own Dockerfile, else docker/'s.
  if [ -f "$QITS_IMAGE_BUILD_DOCKERFILE" ]; then dfdir=.; else dfdir=docker; fi
fi
# What in the Dockerfile needs a network of its own (qits-5760): special says what, instead
# what to do about it. Read as BuildKit does: directives at the top, instructions over
# several lines, comments within them, and no instruction inside a heredoc.
special=''
instead=''
read_dockerfile() {
  local line text rest flag word n=0 at=0 top=1 cut='\' cur='' marks=()
  local directive='^[[:space:]]*#[[:space:]]*([A-Za-z][A-Za-z0-9]*)[[:space:]]*=[[:space:]]*(.*[^[:space:]])[[:space:]]*$'
  while IFS= read -r line || [ -n "$line" ]; do
    n=$((n + 1))
    line=${line%$'\r'}
    if [ "$n" -eq 1 ]; then
      line=${line#$'\xef\xbb\xbf'}
      case "$line" in '#!'*) continue ;; esac
    fi
    if [ -n "$top" ]; then
      if [[ "$line" =~ $directive ]]; then
        case "${BASH_REMATCH[1],,}" in
          escape) cut=${BASH_REMATCH[2]} ;;
          syntax)
            special="$dfdir/$QITS_IMAGE_BUILD_DOCKERFILE line $n has a frontend image of its own (# syntax=${BASH_REMATCH[2]})"
            instead="take the line out, the builder knows the Dockerfile syntax of its own version"
            return 0
            ;;
        esac
        continue
      fi
      top=''
    fi
    if [ "${#marks[@]}" -gt 0 ]; then
      word=${marks[0]}
      text=$line
      if [ "${word:0:1}" = - ]; then text=${text#"${text%%[!$'\t']*}"}; fi
      if [ "$text" = "${word:1}" ]; then marks=("${marks[@]:1}"); fi
      continue
    fi
    if [[ "$line" =~ ^[[:space:]]*(#|$) ]]; then continue; fi
    if [ -z "$cur" ]; then at=$n; fi
    text=${line%"${line##*[![:space:]]}"}
    if [ "${text: -1}" = "$cut" ]; then
      cur+="${text%?} "
      continue
    fi
    cur+=$line
    if [[ "$cur" =~ ^[[:space:]]*([A-Za-z]+)[[:space:]]+(.*)$ ]]; then
      flag=${BASH_REMATCH[1],,}
      rest=${BASH_REMATCH[2]}
      case "$flag" in run | copy | add)
        for word in $rest; do
          if [[ "$word" =~ ^[0-9]*'<<'(-?)[\"\']?([^\<\"\']+)[\"\']?$ ]]; then marks+=("${BASH_REMATCH[1]:-+}${BASH_REMATCH[2]}"); fi
        done
        ;;
      esac
      while [ "$flag" = run ] && [[ "$rest" =~ ^[[:space:]]*(--[^[:space:]]+)(.*)$ ]]; do
        rest=${BASH_REMATCH[2]}
        word=${BASH_REMATCH[1]//[\"\']/}
        if [ "${word,,}" = --network=none ]; then
          special="$dfdir/$QITS_IMAGE_BUILD_DOCKERFILE line $at has a step with a network of its own (RUN --network=none)"
          instead="take --network=none out, and let the command itself see to it that it reaches nothing"
          return 0
        fi
      done
    fi
    cur=''
  done
}
if [ -f "$dfdir/$QITS_IMAGE_BUILD_DOCKERFILE" ]; then
  set -f
  read_dockerfile < "$dfdir/$QITS_IMAGE_BUILD_DOCKERFILE"
  set +f
fi
to_runner() {
  if [ -n "${QITS_RELEASE_NO_RUNNER_BUILDER:-}" ]; then
    echo "qits-release: $special, which the image builders of this node cannot run: $instead"
    exit 1
  fi
  echo "qits-release: $special, which only the runner's builder can run; this image builds on the node's shared builder"
  exit 74
}
own="unix://$run/buildkitd.sock"
start_own() {
if [ -n "$special" ]; then to_runner; fi
if [ -n "$tlsdir" ]; then rm -rf -- "$tlsdir"; tls=(); fi
rootlesskit --state-dir="$run/rk" --net=host --copy-up=/etc --copy-up=/run \
  buildkitd ${bkconfig[@]+"${bkconfig[@]}"} --root "$state" --addr "unix://$run/buildkitd.sock" --oci-worker-no-process-sandbox >"$run/buildkitd.log" 2>&1 &
bk=$!
own_up=''
for _ in $(seq 1 60); do
  if buildctl --addr "$own" debug workers >/dev/null 2>&1; then own_up=1; break; fi
  kill -0 "$bk" 2>/dev/null || break
  sleep 1
done
if [ -z "$own_up" ]; then
  tail -n 5 "$run/buildkitd.log" || true
  unavailable "rootless BuildKit does not start in this container"
fi
addr=$own
}
# The node's shared builder, when its address was given (qits-5447).
shared=${QITS_IMAGE_BUILD_BUILDKIT_HOST:-}
# Whether it is one of this service (qits-5760), and not the runner's.
ours=''
case "$shared" in tcp://nodes-* | unix:*) ours=1 ;; esac
if [ -n "$ours" ] && [ -n "$special" ]; then to_runner; fi
# A builder of this service lets in who has a certificate of its own (qits-5760).
tls=()
tlsdir=''
if [ -n "$shared" ] && [ -n "${QITS_IMAGE_BUILD_TLS_PRIVATE_KEY:-}" ]; then
  tlsdir=$(mktemp -d /dev/shm/qits-build-tls.XXXXXX 2>/dev/null || mktemp -d "$run/tls.XXXXXX")
  if printf '%s' "${QITS_IMAGE_BUILD_TLS_CA:-}" | base64 -d > "$tlsdir/ca.pem" 2>/dev/null &&
    printf '%s' "${QITS_IMAGE_BUILD_TLS_CERT:-}" | base64 -d > "$tlsdir/cert.pem" 2>/dev/null &&
    printf '%s' "$QITS_IMAGE_BUILD_TLS_PRIVATE_KEY" | base64 -d > "$tlsdir/key.pem" 2>/dev/null; then
    tls=(--tlsservername ` + target.SharedBuilderName + ` --tlscacert "$tlsdir/ca.pem" --tlscert "$tlsdir/cert.pem" --tlskey "$tlsdir/key.pem")
  else
    echo "qits-release: the certificate for the node's shared builder cannot be read"
    shared=''
  fi
fi
# No process of a build in the request's own builder has it.
unset QITS_IMAGE_BUILD_TLS_CA QITS_IMAGE_BUILD_TLS_CERT QITS_IMAGE_BUILD_TLS_PRIVATE_KEY
# Asks for about $1 seconds. One that is just starting refuses at once and is asked each
# second; one that lets the call hang is asked every 11 seconds.
shared_up() {
  local left=$1 at
  while :; do
    at=$SECONDS
    if timeout 10 buildctl --addr "$shared" ${tls[@]+"${tls[@]}"} debug workers >/dev/null 2>&1; then return 0; fi
    left=$((left - 1 - (SECONDS - at)))
    if [ "$left" -le 0 ]; then return 1; fi
    sleep 1
  done
}
# A start takes up to 20 seconds; a builder that hangs is asked three times.
if [ -n "$shared" ] && ! shared_up 25; then
  echo "qits-release: the node's shared builder does not answer"
  shared=''
fi
if [ -n "$shared" ]; then addr=$shared; else start_own; fi
args=(build --progress plain --frontend dockerfile.v0 --local "context=." --local "dockerfile=$dfdir" --opt "filename=$QITS_IMAGE_BUILD_DOCKERFILE")
if [ -n "${QITS_IMAGE_BUILD_TARGET:-}" ]; then args+=(--opt "target=$QITS_IMAGE_BUILD_TARGET"); fi
declare -A explicit=()
for ((i = 0; i < ${QITS_IMAGE_BUILD_ARGS:-0}; i++)); do
  var="QITS_IMAGE_BUILD_ARG_$i"
  kv="${!var}"
  explicit["${kv%%=*}"]=1
  args+=(--opt "build-arg:$kv")
done
if [ -n "${QITS_GO_MODULE_PREFIX:-}" ]; then
  # The lockfiles may name the sources' registry (qits-4826): as in the
  # archetypes' npm ci, replaced urls need the registry's root, unless the
  # reads go through the node mirror (http), which answers npm's paths.
  case "${QITS_NPM_PROXY_URL:-}" in
    https://*/artifacts/npm/npmjs/) QITS_NPM_PROXY_URL=${QITS_NPM_PROXY_URL%artifacts/npm/npmjs/} ;;
  esac
fi
for key in QITS_MAVEN_REPOSITORY_URL QITS_MAVEN_GOOGLE_URL QITS_MAVEN_CENTRAL_URL QITS_NPM_REGISTRY_URL QITS_NPM_PROXY_URL GOPROXY; do
  if [ -n "${!key:-}" ] && [ -z "${explicit[$key]:-}" ]; then args+=(--opt "build-arg:$key=${!key}"); fi
done
if [ -n "${QITS_NPM_PROXY_URL:-}" ] && [ -z "${explicit[QITS_NPM_REPLACE_REGISTRY_HOST]:-}" ]; then
  args+=(--opt "build-arg:QITS_NPM_REPLACE_REGISTRY_HOST=always")
fi
if [ -n "${QITS_IMAGE_BUILD_LAYOUT:-}" ]; then
  # qits-4730: the same inputs must give the same digest, so an unchanged image
  # is not rolled out. A constant epoch 0 (never the commit time) pins the
  # config and history timestamps and rewrite-timestamp clamps the layer
  # mtimes to it. A moved base tag still changes the digest, which is correct.
  # BuildKit rewrites every layer above the base again, cached ones too, which
  # takes minutes for a large image. An image whose release.yml says
  # rewrite-timestamp: false is exported without it (qits-5243): its digest is
  # the same only while its layers come from the cache.
  if [ -z "${explicit[SOURCE_DATE_EPOCH]:-}" ]; then args+=(--opt "build-arg:SOURCE_DATE_EPOCH=0"); fi
  # The image, for the preparer to push (qits-4259). One layout on the
  # volume at a time: the request's images are pushed one after another.
  rm -rf -- "$root/.qits-images"
  mkdir -p -- "$root/.qits-images"
  rewrite=,rewrite-timestamp=true
  if [ -n "${QITS_IMAGE_BUILD_KEEP_TIMESTAMPS:-}" ]; then rewrite=''; fi
  args+=(--output "type=oci,dest=$root/$QITS_IMAGE_BUILD_LAYOUT,tar=false$rewrite")
elif [ -n "${QITS_IMAGE_BUILD_OUTPUT_DIR:-}" ]; then
  mkdir -p -- "$QITS_IMAGE_BUILD_OUTPUT_DIR"
  args+=(--output "type=local,dest=$QITS_IMAGE_BUILD_OUTPUT_DIR")
fi
if [ -n "${QITS_IMAGE_BUILD_CACHE_FROM:-}" ]; then args+=(--import-cache "type=registry,ref=$QITS_IMAGE_BUILD_CACHE_FROM"); fi
if [ -n "${QITS_IMAGE_BUILD_CACHE_INLINE:-}" ]; then args+=(--export-cache "type=inline"); fi
args+=(--metadata-file "$meta")
end="qits-release: end of the build in $run"
stamp() {
  exec 9>&-
  trap '' HUP INT TERM
  if (
    set +eu
    export TZ=UTC0
    LC_ALL=C
    every=${QITS_IMAGE_BUILD_QUIET_SECONDS:-60}
    [ "$every" -gt 0 ] || every=60
    quiet=0
    while :; do
      line=''
      IFS= read -r -t "$every" line
      st=$?
      if [ "$st" -gt 128 ] && [ -z "$line" ]; then
        quiet=$((quiet + every))
        printf '[%(%Y-%m-%dT%H:%M:%SZ)T] qits-release: no output for %s s\n' -1 "$quiet"
        continue
      fi
      quiet=0
      if [ "$st" -gt 128 ]; then
        # The minute ended inside a line: its rest follows at once, or it has none.
        rest=''
        IFS= read -r -t 1 rest
        st=$?
        line=$line$rest
      fi
      last=''
      if [ "${line: -${#end}}" = "$end" ]; then last=1; line=${line:0:${#line}-${#end}}; fi
      if [ -n "$line" ] || { [ "$st" -eq 0 ] && [ -z "$last" ]; }; then
        printf '[%(%Y-%m-%dT%H:%M:%SZ)T] %s\n' -1 "$line"
      fi
      [ -z "$last" ] || exit 0
      [ "$st" -eq 0 ] || [ "$st" -gt 128 ] || exit 1
    done
  ); then exit 0; fi
  exec cat
}
year=''
printf -v year '%(%Y)T' -1 >/dev/null 2>&1 || true
built() {
  if [ -z "$shared" ]; then "${build[@]}" 2>&1; return; fi
  "${build[@]}" 2>&1 | (trap '' HUP INT TERM; exec tee -- "$run/build.log")
  return "${PIPESTATUS[0]}"
}
# Whether the shared builder went away under the build. It may answer again
# at once, so what buildctl said last counts first.
lost() {
  if tail -n 5 "$run/build.log" 2>/dev/null | grep -aqE '^error: .*code = Unavailable'; then return 0; fi
  ! shared_up 1
}
# Whether the step that failed was killed, as the kernel does when the builder's memory is
# used up. BuildKit has no other word for it: the step ends with 137, or, when only a
# child of its command was killed, with the command's own code and what that printed. So
# only the lines of the failed step count, "#<number> <seconds> <text>"; what a step
# printed that went on or was cancelled says nothing.
killed() {
  local n
  if tail -n 5 "$run/build.log" 2>/dev/null | grep -aE '^error: .*exit code: 137' >/dev/null; then return 0; fi
  for n in $(LC_ALL=C sed -nE 's/^#([0-9]+) ERROR: process .* did not complete successfully: exit code: [0-9]+$/\1/p' "$run/build.log" 2>/dev/null); do
    if LC_ALL=C grep -aE "^#$n [0-9.]+ " "$run/build.log" |
      LC_ALL=C grep -aE 'signal: killed|SIGKILL|Killed signal terminated program|(^#[0-9]+ [0-9.]+|[]:]) Killed[[:space:]]*$|line [0-9]+: +[0-9]+ Killed( |$)' >/dev/null; then return 0; fi
  done
  return 1
}
# A builder that has almost no memory left kills nothing, but is so slow that buildctl's
# session with it ends. It answers, so it did not go away.
starved() { tail -n 5 "$run/build.log" 2>/dev/null | grep -aE '^error: .*no active session for ' >/dev/null; }
run_build() {
if [ -n "${QITS_IMAGE_BUILD_LAYOUT:-}" ]; then rm -rf -- "$root/$QITS_IMAGE_BUILD_LAYOUT"; fi
build=(timeout --kill-after=30 "${QITS_IMAGE_BUILD_TIMEOUT:-3600}" buildctl --addr "$addr" ${tls[@]+"${tls[@]}"} "${args[@]}")
# The cache mounts of a builder of this service are apart for each project. The last
# value of an option counts, so this is never the one of a Dockerfile's own arguments.
if [ -n "$shared" ] && [ -n "${QITS_IMAGE_BUILD_CACHE_NS:-}" ]; then
  build+=(--opt "build-arg:BUILDKIT_CACHE_MOUNT_NS=$QITS_IMAGE_BUILD_CACHE_NS")
fi
case "$year" in
  [0-9][0-9][0-9][0-9])
    rc=0
    {
      st=0
      built || st=$?
      trap '' PIPE
      printf '%s\n' "$end" 2>/dev/null || true
      exit "$st"
    } | stamp || rc=${PIPESTATUS[0]}
    return "$rc"
    ;;
  *)
    rc=0
    built || rc=$?
    return "$rc"
    ;;
esac
}
rc=0
if [ -n "$shared" ]; then
  echo "qits-release: building on the node's shared builder"
  run_build || rc=$?
  # A build fails for its own reasons; only a builder that went away builds again.
  if [ "$rc" -ne 0 ] && [ "$rc" -lt 124 ] && ! { [ -n "$ours" ] && starved; } && lost; then
    if shared_up 60; then
      echo "qits-release: the node's shared builder went away and is back; building again"
      rc=0
      run_build || rc=$?
    fi
    if [ "$rc" -ne 0 ] && lost; then
      echo "qits-release: the node's shared builder went away"
      shared=''
      start_own
    fi
  fi
  # A shared image builder of this service has one memory limit for all builds at once
  # (qits-5760), so a step killed there may well end here. And it takes
  # frontend images of docker/dockerfile only, for the sake of the cache mounts.
  if [ -n "$ours" ] && [ -n "$shared" ] && [ "$rc" -ne 0 ] && [ "$rc" -lt 124 ]; then
    again=''
    if killed; then
      again="a build step was killed in the node's shared builder, as when its memory is used up"
    elif starved; then
      again="the node's shared builder lost this build, as when it has almost no memory left"
    elif tail -n 5 "$run/build.log" 2>/dev/null | grep -aE '^error: .*is not an allowed gateway source' >/dev/null; then
      special="this build has a frontend image of its own"
      instead="build without it, the builder knows the Dockerfile syntax of its own version"
      to_runner
    fi
    if [ -n "$again" ]; then
      echo "qits-release: $again"
      shared=''
      start_own
    fi
  fi
fi
# Its memory is the builder's, not this container's: it teaches nothing (recordPeak).
# The images it was made from are said again at the end, where a long log is still read:
# the builders unpack them ahead of time (imagebuilder.NoteBases).
if [ -n "$shared" ]; then
  LC_ALL=C sed -nE 's/^#[0-9]+ \[[^]]+\] FROM ([A-Za-z0-9][A-Za-z0-9._:\/-]*)@sha256:[0-9a-f]{64}$/QITS_IMAGE_BASE=\1/p' "$run/build.log" 2>/dev/null | sort -u || true
  echo "QITS_IMAGE_SHARED_BUILD=1"
fi
if [ -z "$shared" ]; then
  echo "qits-release: building in this request's own BuildKit"
  rc=0
  run_build || rc=$?
fi
if [ "$rc" -ne 0 ]; then exit "$rc"; fi
digest=$(sed -n 's/.*"containerimage\.digest"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$meta" | head -n 1)
if [ -n "$digest" ]; then echo "QITS_IMAGE_DIGEST=$digest"; fi
if [ -n "${QITS_IMAGE_BUILD_LAYOUT:-}" ]; then echo "QITS_IMAGE_LAYOUT=$QITS_IMAGE_BUILD_LAYOUT"; fi
`

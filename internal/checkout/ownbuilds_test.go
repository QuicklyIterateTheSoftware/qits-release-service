package checkout_test

import (
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target/targettest"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// fakeDigest is the digest the fake buildctl pushes.
const fakeDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// fakeBuilder puts a fake rootless BuildKit first on the target's PATH
// (qits-3959): rootlesskit runs its command, buildkitd waits to be killed
// (or exits at once with FAKE_NO_BUILDER) after it recorded its arguments
// and the config it was given in dir, and buildctl answers its workers
// and, for a build, records its arguments, its environment and the docker
// config it was given in dir, runs out of heap once while a file oom-once is
// in dir, moves a file memory-once in dir over its cgroup's memory.current
// once it built, has its cgroup count an out-of-memory kill while a file
// kill-once is in dir and builds on, waits until FAKE_WAIT builds started at once when that is set, or
// while a file hold is in dir, writes what an export writes, an OCI image layout
// where it is asked for one (qits-4259), and the metadata of the image. Its
// skopeo records its arguments, its environment, the auth file and the
// layout it pushes, waits while a file push-hold is in dir, fails while a
// file push-fails is in dir, and answers
// the digest in push-digest in dir, else fakeDigest.
func fakeBuilder(t *testing.T, tgt *targettest.Fake, noBuilder bool, wait int) string {
	t.Helper()
	bin, dir := t.TempDir(), t.TempDir()
	tools := map[string]string{
		"rootlesskit": `while [ "${1#--}" != "$1" ]; do shift; done; exec "$@"`,
		"buildkitd": `[ -n "${FAKE_NO_BUILDER:-}" ] && { echo "fake: no user namespaces" >&2; exit 1; }
id=$$-$RANDOM
printf '%s\n' "$@" > "$FAKE_BUILDS/buildkitd-args.$id"
if [ "$1" = --config ]; then cp "$2" "$FAKE_BUILDS/buildkitd-config.$id"; fi
touch "$XDG_RUNTIME_DIR/fake-up"; exec sleep 300`,
		"newuidmap": `exit 0`,
		"newgidmap": `exit 0`,
		"buildctl": `if [ "$3" = debug ]; then [ -e "$XDG_RUNTIME_DIR/fake-up" ]; exit; fi
shift 2
id=$$-$RANDOM
printf '%s\n' "$@" > "$FAKE_BUILDS/args.$id"
if [ -e "$FAKE_BUILDS/oom-once" ]; then rm "$FAKE_BUILDS/oom-once"; echo 'java.lang.OutOfMemoryError: Java heap space'; exit 1; fi
env > "$FAKE_BUILDS/env.$id"
cp "$DOCKER_CONFIG/config.json" "$FAKE_BUILDS/config.$id"
meta='' dest='' layout=''
while [ $# -gt 0 ]; do
  case "$1" in
    --metadata-file) meta=$2; shift ;;
    --output) case "$2" in
        type=local,dest=*) dest=${2#type=local,dest=} ;;
        type=oci,dest=*) layout=${2#type=oci,dest=}; layout=${layout%%,*} ;;
      esac; shift ;;
  esac
  shift
done
if [ -n "${FAKE_WAIT:-}" ]; then
  touch "$FAKE_BUILDS/started.$id"
  for _ in $(seq 1 300); do
    [ "$(ls "$FAKE_BUILDS" | grep -c '^started\.')" -ge "$FAKE_WAIT" ] && break
    sleep 0.1
  done
  [ "$(ls "$FAKE_BUILDS" | grep -c '^started\.')" -ge "$FAKE_WAIT" ] || { echo "fake: the other build never ran beside this one"; exit 3; }
fi
if [ -e "$FAKE_BUILDS/hold" ]; then
  touch "$FAKE_BUILDS/started.$id"
  while [ -e "$FAKE_BUILDS/hold" ]; do sleep 0.05; done
fi
if [ -e "$FAKE_BUILDS/memory-once" ]; then mv "$FAKE_BUILDS/memory-once" "$QITS_MEMORY_CGROUP/memory.current"; fi
if [ -e "$FAKE_BUILDS/kill-once" ]; then rm "$FAKE_BUILDS/kill-once"; echo 'oom_kill 1' > "$QITS_MEMORY_CGROUP/memory.events"; fi
if [ -n "$dest" ]; then mkdir -p "$dest"; echo '{"sbom":true}' > "$dest/sbom.json"; fi
if [ -n "$layout" ]; then
  mkdir -p "$layout/blobs/sha256"
  echo '{"imageLayoutVersion":"1.0.0"}' > "$layout/oci-layout"
  echo '{"schemaVersion":2,"manifests":[]}' > "$layout/index.json"
  echo 'a layer' > "$layout/blobs/sha256/0123"
fi
if [ -e "$FAKE_BUILDS/build-fails" ]; then echo "fake: a RUN step failed"; exit 1; fi
printf '{"containerimage.digest": "%s"}' "` + fakeDigest + `" > "$meta"
echo "fake: built"`,
		// The pauses between the tries of a push (qits-5117), cut short.
		"sleep": `case "$1" in 5 | 10 | 20 | 40) set -- 0.01 ;; esac
exec /usr/bin/sleep "$@"`,
		"skopeo": `id=$$-$RANDOM
printf '%s\n' "$@" > "$FAKE_BUILDS/skopeo-args.$id"
env > "$FAKE_BUILDS/skopeo-env.$id"
auth='' digestfile='' src=''
while [ $# -gt 0 ]; do
  case "$1" in
    --dest-authfile) auth=$2; shift ;;
    --digestfile) digestfile=$2; shift ;;
    oci:*) src=${1#oci:} ;;
  esac
  shift
done
cp "$auth" "$FAKE_BUILDS/skopeo-auth.$id"
(cd "$src" && find . | sort) > "$FAKE_BUILDS/skopeo-layout.$id"
if [ -e "$FAKE_BUILDS/push-hold" ]; then
  touch "$FAKE_BUILDS/push-started.$id"
  while [ -e "$FAKE_BUILDS/push-hold" ]; do sleep 0.05; done
fi
if [ -e "$FAKE_BUILDS/push-fails" ]; then echo "fake: the registry is down"; exit 1; fi
if [ -e "$FAKE_BUILDS/push-nospace" ]; then echo 'level=fatal msg="writing blob: write /var/tmp/container_images_storage1: no space left on device"'; exit 1; fi
if [ -e "$FAKE_BUILDS/push-digest" ]; then cp "$FAKE_BUILDS/push-digest" "$digestfile"; else printf '%s' "` + fakeDigest + `" > "$digestfile"; fi`,
	}
	for name, body := range tools {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/bash\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env := append([]string{}, tgt.Env...)
	for i, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			env[i] = "PATH=" + bin + ":" + strings.TrimPrefix(kv, "PATH=")
		}
	}
	env = append(env, "FAKE_BUILDS="+dir)
	if noBuilder {
		env = append(env, "FAKE_NO_BUILDER=1")
	}
	if wait > 0 {
		env = append(env, "FAKE_WAIT="+strconv.Itoa(wait))
	}
	tgt.Env = env
	return dir
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// builds reads what the fake buildctl recorded of kind (args, env, config).
func builds(t *testing.T, dir, kind string) []string {
	t.Helper()
	matches, _ := filepath.Glob(filepath.Join(dir, kind+".*"))
	var out []string
	for _, m := range matches {
		b, err := os.ReadFile(m)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(b))
	}
	return out
}

// ownPipeline is a pipeline runner whose image builds run in the request's
// container, with a volume of each request's own, as on a target.
func ownPipeline(t *testing.T, f *fixture) *targettest.Fake {
	tgt := f.usePipeline(2)
	volumes := t.TempDir()
	tgt.Volume = func(key string) string {
		dir := filepath.Join(volumes, key)
		_ = os.MkdirAll(dir, 0o700)
		return dir
	}
	return tgt
}

const buildImageSteps = `build:
  - name: build image
    memory: 4000
    buildkit: true
    script: 'echo unused'
`

// qits-3959: two requests on one target build their images at the same
// time, each in its own container with BuildKit of its own: no IMAGE_BUILD
// lease, no shared gate. The fake buildctl of each waits until the other
// runs beside it, and fails if it never does.
func TestTwoRequestsBuildTheirImagesAtOnceEachInItsOwnContainer(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	dir := fakeBuilder(t, tgt, false, 2)
	f.repo.Commit("main", ".config/qits/release-steps.yml", buildImageSteps)
	f.repo.Commit("main", "Dockerfile", "FROM scratch\n")
	r1, _ := f.folded()
	r2, _ := f.folded()
	f.until("both requests are ready", func() bool { return f.all(r1.ID, checkout.Ready)() && f.all(r2.ID, checkout.Ready)() })
	if n := len(f.imageLeases()); n != 0 {
		t.Fatalf("%d IMAGE_BUILD leases on the shared builder, want none", n)
	}
	if n := len(builds(t, dir, "started")); n != 2 {
		t.Fatalf("%d builds ran at once, want 2", n)
	}
	containers := map[string]bool{}
	for _, ran := range tgt.Ran() {
		if ran.Env["QITS_IMAGE_BUILD_DOCKERFILE"] != "" {
			if ran.Preparer || !strings.Contains(ran.Script, checkout.OwnBuildScript) {
				t.Fatalf("an image build ran outside its request's container: %+v", ran)
			}
			containers[ran.ContainerID] = true
		}
	}
	if len(containers) != 2 {
		t.Fatalf("the builds ran in %d containers, want each in its request's own", len(containers))
	}
	// The build's memory is the request's: its container grew by it.
	if tgt.MostTaken() < 2*4000 {
		t.Fatalf("the target held at most %d MB, want both builds' 4000 MB charged to their containers", tgt.MostTaken())
	}
	for _, s := range tgt.Specs() {
		if s.User != checkout.BuilderUID || s.Env[checkout.ImageBuilderEnv] != checkout.ImageBuilderRootless {
			t.Fatalf("a request container did not ask for its own builder: %+v", s)
		}
	}
	// The container's registries reach the build as build args, Google
	// Maven's among them (qits-4167).
	google := f.s.Platform.Registries()["QITS_MAVEN_GOOGLE_URL"]
	if google != "https://registry.qits."+f.s.Platform.Domain+"/artifacts/maven/google" {
		t.Fatalf("QITS_MAVEN_GOOGLE_URL is %q", google)
	}
	for _, args := range builds(t, dir, "args") {
		for _, want := range []string{"--frontend", "dockerfile.v0", "context=.", "dockerfile=.", "filename=Dockerfile", "build-arg:QITS_DOMAIN=" + f.s.Platform.Domain, "build-arg:QITS_MAVEN_GOOGLE_URL=" + google, "--metadata-file"} {
			if !strings.Contains(args, want) {
				t.Fatalf("buildctl was not given %q:\n%s", want, args)
			}
		}
	}
}

// qits-3959: where the request's container has no builder of its own (an
// AppArmor host, an older runner), its first build exits 75 having built
// nothing and goes to the shared builder; the container's next build goes
// there at once.
func TestAContainerWithoutABuilderSendsItsBuildsToTheSharedBuilder(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	dir := fakeBuilder(t, tgt, true, 0)
	f.repo.Commit("main", ".config/qits/release-steps.yml", `build:
  - name: build image
    memory: 4000
    buildkit: true
    script: 'echo unused'
  - name: build daemon
    memory: 4000
    buildkit: true
    script: 'echo unused'
`)
	r, _ := f.folded()
	f.until("build image takes the shared builder", func() bool { return len(f.imageLeases()) == 1 })
	l := f.imageLeases()[0]
	if l.ImageBuild == nil || l.ImageBuild.Dockerfile != "Dockerfile" || l.MemoryMB != 4000 {
		t.Fatalf("%+v", l)
	}
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build image")
	id := f.sys.order[len(f.sys.order)-1]
	f.sys.set(id, system.Exited, code(0), false)
	f.until("build daemon takes the shared builder", func() bool { return len(f.imageLeases()) == 2 })
	f.sys.set(f.sys.order[len(f.sys.order)-1], system.Exited, code(0), false)
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	own := 0
	for _, ran := range tgt.Ran() {
		if strings.Contains(ran.Script, checkout.OwnBuildScript) {
			own++
		}
	}
	if own != 1 {
		t.Fatalf("%d own builds ran, want only the first (the container then is known to have none)", own)
	}
	if len(builds(t, dir, "args")) != 0 {
		t.Fatal("an own build built without a builder")
	}
	if s.LeaseID == nil || !strings.HasPrefix(*s.LeaseID, "step-") {
		t.Fatalf("the step follows its build by its own ref, not the shared lease's: %+v", s.LeaseID)
	}
}

// qits-5760: a build whose Dockerfile needs a network of its own goes to the runner's builder
// before it built anything, and is followed there after a restart. The container has a
// builder nevertheless: its next build runs there.
func TestABuildThatNeedsTheRunnerGoesThereAlone(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	dir := fakeBuilder(t, tgt, false, 0)
	f.repo.Commit("main", ".config/qits/release-steps.yml", `build:
  - name: build image
    memory: 4000
    buildkit: true
    script: 'echo unused'
  - name: take the line out
    memory: 500
    script: 'echo "FROM scratch" > Dockerfile'
  - name: build daemon
    memory: 4000
    buildkit: true
    script: 'echo unused'
`)
	f.repo.Commit("main", "Dockerfile", "FROM scratch\nRUN --network=none true\n")
	r, _ := f.folded()
	f.until("build image takes the runner's builder", func() bool { return len(f.imageLeases()) == 1 })
	if n := len(builds(t, dir, "args")); n != 0 {
		t.Fatalf("%d builds ran in the container", n)
	}
	f.restart()
	f.sys.set(f.sys.order[len(f.sys.order)-1], system.Exited, code(0), false)
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	if n, own := len(f.imageLeases()), len(builds(t, dir, "args")); n != 1 || own != 1 {
		t.Fatalf("%d builds on the runner's builder and %d in the container, want one each", n, own)
	}
}

// qits-4259, criteria 1 and 2: a release image builds in its request's
// container with no registry or git token, and exports itself to its
// layout on the request's volume, with the inline cache and the cache of
// the release before; the preparer pushes that layout to each of its names
// with a push token of its own, taken as a file, and the build is BUILT
// with the digest the build made and the push landed. No command in the
// request's container carries the token, and none is live afterwards.
func TestAReleaseImageBuildsWithoutATokenAndThePreparerPushesIt(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	dir := fakeBuilder(t, tgt, false, 0)
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	sb := &checkout.SystemImageBuilds{System: f.s.System, Credentials: f.creds, Platform: f.s.Platform, Image: f.s.ToolsImage, DB: f.s.DB, Holdings: f.held}
	b := ownImage(f, r)
	host := "registry.qits." + f.s.Platform.Domain
	b.Tags = []string{host + "/qits/x:latest"}
	b.CacheFrom, b.CacheInline = host+"/qits/x:0.9.0", true
	var st checkout.ImageState
	f.until("the image is built", func() bool {
		var err error
		if st, err = sb.Build(f.ctx, b); err != nil {
			t.Fatal(err)
		}
		return st.State != checkout.ImageBuilding
	})
	if st.State != checkout.ImageBuilt || st.Digest != fakeDigest {
		t.Fatalf("%+v, want BUILT %s", st, fakeDigest)
	}
	if n := len(f.imageLeases()); n != 0 {
		t.Fatalf("%d IMAGE_BUILD leases, want none", n)
	}
	owner := ownerRefOf(t, f)
	args := builds(t, dir, "args")
	if len(args) != 1 {
		t.Fatalf("%d builds, want 1", len(args))
	}
	for _, want := range []string{
		"type=oci,dest=", "/" + checkout.ImageLayout(owner) + ",tar=false,rewrite-timestamp=true",
		"build-arg:SOURCE_DATE_EPOCH=0", // qits-4730: equal inputs, equal digest
		"type=registry,ref=" + host + "/qits/x:0.9.0", "type=inline", "filename=Dockerfile", "dockerfile=docker",
	} {
		if !strings.Contains(args[0], want) {
			t.Fatalf("buildctl was not given %q:\n%s", want, args[0])
		}
	}
	if strings.Contains(args[0], "push=true") || strings.Contains(args[0], "type=image") {
		t.Fatalf("the build in the request's container pushed:\n%s", args[0])
	}
	if cfg := builds(t, dir, "config")[0]; strings.TrimSpace(cfg) != "{}" {
		t.Fatalf("buildctl's docker config is %s, want empty", cfg)
	}
	token := gitserver.Token
	carries := func(v string) bool { return strings.Contains(v, token) || strings.Contains(v, b64("token:"+token)) }
	var pushes []targettest.Ran
	for _, x := range tgt.Ran() {
		if strings.Contains(x.Script, checkout.ImagePushScript) {
			pushes = append(pushes, x)
			continue
		}
		if x.Preparer {
			continue
		}
		for k, v := range x.Env {
			if carries(v) || k == checkout.RegistryAuthEnv || k == checkout.GitTokenEnv || k == "QITS_TOKEN" {
				t.Fatalf("a command in the request's container carries %s: %+v", k, x)
			}
		}
		if x.SecretFiles {
			t.Fatalf("a command in the request's container took secret files: %+v", x)
		}
	}
	if len(pushes) != 1 {
		t.Fatalf("%d pushes ran, want 1", len(pushes))
	}
	push := pushes[0]
	if !push.Preparer || !push.SecretFiles || !carries(push.Env[checkout.RegistryAuthEnv]) {
		t.Fatalf("the push did not run in the preparer with its token as a file: %+v", push)
	}
	pushed := builds(t, dir, "skopeo-args")
	if len(pushed) != 2 {
		t.Fatalf("skopeo ran %d times, want once for each name", len(pushed))
	}
	all := strings.Join(pushed, "\n")
	for _, want := range []string{"--preserve-digests", "docker://" + host + "/qits/x:" + relVersion, "docker://" + host + "/qits/x:latest"} {
		if !strings.Contains(all, want) {
			t.Fatalf("skopeo was not given %q:\n%s", want, all)
		}
	}
	for _, auth := range builds(t, dir, "skopeo-auth") {
		if !strings.Contains(auth, b64("token:"+token)) || !strings.Contains(auth, host) {
			t.Fatalf("skopeo's auth file holds no push token for %s: %s", host, auth)
		}
	}
	for _, env := range builds(t, dir, "skopeo-env") {
		if carries(env) || strings.Contains(env, checkout.RegistryAuthEnv) {
			t.Fatal("skopeo's environment carries the push token")
		}
	}
	for _, layout := range builds(t, dir, "skopeo-layout") {
		if !strings.Contains(layout, "./blobs/sha256/0123") || !strings.Contains(layout, "./index.json") {
			t.Fatalf("skopeo pushed no copy of the build's layout:\n%s", layout)
		}
	}
	if f.creds.liveCount() != 0 {
		t.Fatalf("%d push tokens live after the build, want 0", f.creds.liveCount())
	}
	row, err := f.q.GetImageBuild(f.ctx, owner)
	if err != nil || row.LeaseID == nil || !strings.HasPrefix(*row.LeaseID, "imgp-") || row.Digest != fakeDigest {
		t.Fatalf("the stored build is %+v %v, want BUILT by its push", row, err)
	}
	// qits-4285: recorded BUILT, the image leaves nothing on the volume.
	noLayoutLeft(t, tgt.Volume(b.WorkKey), owner)
}

// noLayoutLeft fails unless the release image owner left no layout and no
// push snapshot on the volume at root (qits-4285).
func noLayoutLeft(t *testing.T, root, owner string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(root, checkout.ImageLayout(owner))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the image layout of %s is still on the volume: %v", owner, err)
	}
	if left, _ := os.ReadDir(filepath.Join(root, "git", ".qits-image-push")); len(left) != 0 {
		t.Fatalf("push snapshots left on the volume: %v", left)
	}
}

// qits-4285 criterion 2: an image whose build failed after it exported
// part of its layout leaves no layout on the volume.
func TestAFailedBuildLeavesNoLayout(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	dir := fakeBuilder(t, tgt, false, 0)
	write(t, filepath.Join(dir, "build-fails"), "")
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	b := ownImage(f, r)
	st := doneBy(t, f, ownBuilds(f), b)
	if st.State != checkout.ImageFailed || !strings.Contains(st.Detail, "a RUN step failed") {
		t.Fatalf("%+v", st)
	}
	if n := len(builds(t, dir, "skopeo-args")); n != 0 {
		t.Fatalf("a failed build was pushed %d times", n)
	}
	noLayoutLeft(t, tgt.Volume(b.WorkKey), ownerRefOf(t, f))
}

// qits-4285 criterion 4: a push that runs out of disk space fails the
// image naming the disk error, not "no digest".
func TestAPushThatRunsOutOfDiskFailsNamingTheDiskError(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	dir := fakeBuilder(t, tgt, false, 0)
	write(t, filepath.Join(dir, "push-nospace"), "")
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	b := ownImage(f, r)
	st := doneBy(t, f, ownBuilds(f), b)
	if st.State != checkout.ImageFailed || !strings.Contains(st.Detail, "no space left on device") ||
		!strings.Contains(st.Detail, "ran out of space") || strings.Contains(st.Detail, "no digest") {
		t.Fatalf("%+v", st)
	}
	noLayoutLeft(t, tgt.Volume(b.WorkKey), ownerRefOf(t, f))
}

// qits-3959: an image's export (its SBOM target) runs in the request's
// container and writes its outputDir in the worktree, as on the shared
// builder.
func TestAnExportWritesItsOutputDirFromTheRequestsContainer(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	dir := fakeBuilder(t, tgt, false, 0)
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	sb := &checkout.SystemImageBuilds{System: f.s.System, Credentials: f.creds, Platform: f.s.Platform, Image: f.s.ToolsImage, DB: f.s.DB, Holdings: f.held}
	b := ownImage(f, r)
	b.Target, b.OutputDir = "sbom", "out/sbom"
	var st checkout.ImageState
	f.until("the export ends", func() bool {
		var err error
		if st, err = sb.Build(f.ctx, b); err != nil {
			t.Fatal(err)
		}
		return st.State != checkout.ImageBuilding
	})
	if st.State != checkout.ImageBuilt {
		t.Fatalf("%+v", st)
	}
	args := builds(t, dir, "args")
	if len(args) != 1 || !strings.Contains(args[0], "type=local,dest=out/sbom") || !strings.Contains(args[0], "target=sbom") ||
		strings.Contains(args[0], "push=true") {
		t.Fatalf("%v", args)
	}
	if _, err := os.Stat(filepath.Join(tgt.Volume(b.WorkKey), "fold", "out", "sbom", "sbom.json")); err != nil {
		t.Fatalf("the export wrote nothing into the worktree: %v", err)
	}
}

// ownImage is a release image build of r's fold worktree.
func ownImage(f *fixture, r store.ReleaseRequest) checkout.ImageBuild {
	v, err := f.q.GetVolume(f.ctx, r.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return checkout.ImageBuild{
		RequestID: r.ID, WorkKey: v.WorkKey, Version: relVersion, Generation: 1,
		ProjectID: r.ProjectID, Repository: r.RepoID, Worktree: "fold",
		Name: "qits/x", DockerfileDir: "docker", Dockerfile: "Dockerfile",
	}
}

// ownerRefOf is the owner ref of the one stored image build.
func ownerRefOf(t *testing.T, f *fixture) string {
	t.Helper()
	var ref string
	if err := f.s.DB.QueryRow(f.ctx, "select owner_ref from release_image_build limit 1").Scan(&ref); err != nil {
		t.Fatal(err)
	}
	return ref
}

// qits-3959: a build that names no Dockerfile directory finds its
// Dockerfile as the shared builder does: in docker/ when the worktree has
// none of its own. On 2026-12-16 every own build of a repository with
// docker/Dockerfile handed BuildKit "." and failed: open Dockerfile: no
// such file or directory.
func TestAnOwnBuildFindsItsDockerfileInDockerAsTheSharedBuilderDoes(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	dir := fakeBuilder(t, tgt, false, 0)
	f.repo.Commit("main", ".config/qits/release-steps.yml", buildImageSteps)
	f.repo.Commit("main", "docker/Dockerfile", "FROM scratch\n")
	r, _ := f.folded()
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	args := builds(t, dir, "args")
	if len(args) == 0 {
		t.Fatal("no build ran")
	}
	for _, a := range args {
		if !strings.Contains(a, "dockerfile=docker\n") || !strings.Contains(a, "filename=Dockerfile") {
			t.Fatalf("buildctl was not pointed at docker/Dockerfile:\n%s", a)
		}
	}
}

// An own build's Dockerfile may run npm ci: on a platform of another domain
// than the sources' (qits-4826) it is given the registry's root, where
// replace-registry-host=always finds every package; the node mirror's address
// and every other platform's build args stand.
func TestAnOwnBuildReadsTheSourcesLockfilesFromThePlatform(t *testing.T) {
	parallel(t)
	const own, mirror = "https://registry.qits.example.org/", "http://10.0.0.1:47380/artifacts/registry/"
	for _, c := range []struct{ name, prefix, proxy, want string }{
		{"untold", "", own + "artifacts/npm/npmjs/", own + "artifacts/npm/npmjs/"},
		{"told", "qits.sources.example", own + "artifacts/npm/npmjs/", own},
		{"told through the node mirror", "qits.sources.example", mirror + "artifacts/npm/npmjs/", mirror + "artifacts/npm/npmjs/"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			tgt := ownPipeline(t, f)
			dir := fakeBuilder(t, tgt, false, 0)
			f.s.Platform.GoModulePrefix = c.prefix
			// As the runner does, over the address of the container's spec.
			runner := filepath.Join(t.TempDir(), "runner.sh")
			if err := os.WriteFile(runner, []byte("export QITS_NPM_PROXY_URL="+c.proxy+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			tgt.Env = append(tgt.Env, "BASH_ENV="+runner)
			f.repo.Commit("main", ".config/qits/release-steps.yml", buildImageSteps)
			f.repo.Commit("main", "docker/Dockerfile", "FROM scratch\n")
			r, _ := f.folded()
			f.until("the request is ready", f.all(r.ID, checkout.Ready))
			args := builds(t, dir, "args")
			if len(args) == 0 {
				t.Fatal("no build ran")
			}
			for _, a := range args {
				if !strings.Contains(a, "build-arg:QITS_NPM_PROXY_URL="+c.want+"\n") || !strings.Contains(a, "build-arg:QITS_NPM_REPLACE_REGISTRY_HOST=always\n") {
					t.Fatalf("buildctl was not told %s:\n%s", c.want, a)
				}
			}
		})
	}
}

// qits-3959: the request's own buildkitd pulls as the shared builder does.
// The runner gives the container the node's registry tables (base64); the
// script writes them to buildkitd.toml in the run's temp dir and starts
// buildkitd with it. A container without them (an older runner) starts
// buildkitd without a config, as before.
func TestAnOwnBuildkitdStartsWithTheNodesRegistryConfigWhenTheRunnerGivesOne(t *testing.T) {
	parallel(t)
	registries := "[registry.\"registry.qits.example.eu\"]\n  mirrors = [\"172.31.0.1:47381/r\"]\n" +
		"[registry.\"172.31.0.1:47381\"]\n  http = true\n"
	for _, given := range []bool{true, false} {
		t.Run(strconv.FormatBool(given), func(t *testing.T) {
			f := newFixture(t)
			tgt := ownPipeline(t, f)
			dir := fakeBuilder(t, tgt, false, 0)
			if given {
				tgt.Env = append(tgt.Env, checkout.RegistryConfigEnv+"="+b64(registries))
			}
			f.repo.Commit("main", ".config/qits/release-steps.yml", buildImageSteps)
			f.repo.Commit("main", "docker/Dockerfile", "FROM scratch\n")
			r, _ := f.folded()
			f.until("the request is ready", f.all(r.ID, checkout.Ready))
			if len(builds(t, dir, "args")) == 0 {
				t.Fatal("no build ran")
			}
			started := builds(t, dir, "buildkitd-args")
			if len(started) == 0 {
				t.Fatal("no buildkitd started")
			}
			configs := builds(t, dir, "buildkitd-config")
			for _, a := range started {
				if strings.Contains(a, "--config\n") != given {
					t.Fatalf("buildkitd --config is %v, want %v:\n%s", !given, given, a)
				}
				if given && !strings.Contains(a, "/buildkitd.toml\n") {
					t.Fatalf("buildkitd's config is not the run's buildkitd.toml:\n%s", a)
				}
			}
			if !given {
				if len(configs) != 0 {
					t.Fatalf("buildkitd got a config without one from the runner: %v", configs)
				}
				return
			}
			if len(configs) != len(started) {
				t.Fatalf("%d configs for %d buildkitd starts", len(configs), len(started))
			}
			for _, c := range configs {
				if c != registries {
					t.Fatalf("buildkitd's config is\n%s\nwant the runner's\n%s", c, registries)
				}
			}
			logged := 0
			for _, x := range tgt.Ran() {
				if !strings.Contains(x.Script, checkout.OwnBuildScript) {
					continue
				}
				page, err := tgt.Log(f.ctx, x.ContainerID, x.ExecID, "")
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(page.Text, "47381") || strings.Contains(page.Text, b64(registries)) {
					t.Fatalf("the own build logged the registry config:\n%s", page.Text)
				}
				logged++
			}
			if logged == 0 {
				t.Fatal("no own build ran")
			}
		})
	}
}

// When an own-container release image build (imgr-*) exits, checkout's
// readStates notices it on the pass its step daemon's Exited wakes and fires
// OnReleaseProgress so ReleasePass advances to the next image or publish step
// immediately instead of waiting for FoldInterval.
func TestOnReleaseProgressFiresWhenOwnImageBuildExits(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	fakeBuilder(t, tgt, false, 0)
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	sb := &checkout.SystemImageBuilds{System: f.s.System, Credentials: f.creds, Platform: f.s.Platform, Image: f.s.ToolsImage, DB: f.s.DB, Holdings: f.held}
	b := ownImage(f, r)
	b.Target, b.OutputDir = "sbom", "out/sbom"
	st, err := sb.Build(f.ctx, b)
	if err != nil || st.State != checkout.ImageBuilding {
		t.Fatalf("start = %+v %v", st, err)
	}
	wakes := 0
	f.s.OnReleaseProgress = func() { wakes++ }
	f.until("checkout sees the own image build exit and wakes ReleasePass", func() bool {
		return wakes > 0
	})
	st, err = sb.Build(f.ctx, b)
	if err != nil || st.State != checkout.ImageBuilt {
		t.Fatalf("after wake = %+v %v", st, err)
	}
}

func TestQABuildImageImportsPreviousReleaseCache(t *testing.T) {
	parallel(t)
	cases := []struct {
		name       string
		releaseYML string
		prevVer    string
		wantCache  string
	}{
		{
			name:       "previous published release",
			releaseYML: "artifacts:\n  - { type: docker, name: qits/app-image }\n",
			prevVer:    "2026.1220.145110",
			wantCache:  "registry.qits.example.org/qits/app-image:2026.1220.145110",
		},
		{
			name:       "latest tag",
			releaseYML: "artifacts:\n  - { type: docker, name: qits/app-image, build: { latest: true } }\n",
			wantCache:  "registry.qits.example.org/qits/app-image:latest",
		},
		{
			name:       "no previous release",
			releaseYML: "artifacts:\n  - { type: docker, name: qits/app-image }\n",
			wantCache:  "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tgt := ownPipeline(t, f)
			dir := fakeBuilder(t, tgt, false, 0)
			f.repo.Commit("main", ".config/qits/release.yml", tc.releaseYML)
			f.repo.Commit("main", ".config/qits/release-steps.yml", `build:
  - name: build image
    memory: 4000
    buildkit: true
    script: 'echo unused'
`)
			f.repo.Commit("main", "Dockerfile", "FROM scratch\n")
			r, _ := f.folded()
			if tc.prevVer != "" {
				gv := "v0." + tc.prevVer
				prev, err := f.q.InsertRelease(f.ctx, store.InsertReleaseParams{
					RequestID: r.ID, FoldSha: strings.Repeat("e", 40), Mode: "LIVE",
					Stage: requests.StageFinalized, Version: tc.prevVer, GoVersion: &gv,
					Tag: tc.prevVer, Plan: []byte("{}"), CreatedAt: time.Now().UTC(),
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.s.DB.Exec(f.ctx, "update release_release set publish_state = 'PASSED', tagged_at = now() - interval '1 hour' where id = $1", prev.ID); err != nil {
					t.Fatal(err)
				}
			}
			f.until("the fold is ready", f.all(r.ID, checkout.Ready))
			args := builds(t, dir, "args")
			if len(args) != 1 {
				t.Fatalf("%d builds, want 1", len(args))
			}
			if tc.wantCache == "" {
				if strings.Contains(args[0], "--import-cache") {
					t.Fatalf("unexpected --import-cache in buildctl args:\n%s", args[0])
				}
				return
			}
			want := "type=registry,ref=" + tc.wantCache
			if !strings.Contains(args[0], want) {
				t.Fatalf("buildctl was not given %q:\n%s", want, args[0])
			}
		})
	}
}

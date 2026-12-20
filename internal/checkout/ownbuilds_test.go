package checkout_test

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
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
// once it built, waits until FAKE_WAIT builds started at once when that is set, or
// while a file hold is in dir, writes what an export writes and the metadata of a push.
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
meta='' dest=''
while [ $# -gt 0 ]; do
  case "$1" in
    --metadata-file) meta=$2; shift ;;
    --output) case "$2" in type=local,dest=*) dest=${2#type=local,dest=} ;; esac; shift ;;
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
if [ -n "$dest" ]; then mkdir -p "$dest"; echo '{"sbom":true}' > "$dest/sbom.json"; fi
printf '{"containerimage.digest": "%s"}' "` + fakeDigest + `" > "$meta"
echo "fake: built"`,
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
	s := f.step(r.ID, checkout.KindFold, "build image")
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

// qits-3959: a release image's own build pushes as the shared builder did —
// its names, the inline cache, the cache of the release before — and answers
// the digest it pushed. Its push token, commissioned for it alone, reaches
// the command in its environment and nothing else does: not buildctl's
// environment, only its docker config. It is deleted when the build ends.
func TestAReleaseImagePushesFromTheRequestsContainerWithItsOwnToken(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	dir := fakeBuilder(t, tgt, false, 0)
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	sb := &checkout.SystemImageBuilds{System: f.s.System, Credentials: f.creds, Platform: f.s.Platform, Image: f.s.ToolsImage, DB: f.s.DB}
	b := ownImage(f, r)
	b.Tags = []string{"registry.qits." + f.s.Platform.Domain + "/qits/x:latest"}
	b.CacheFrom, b.CacheInline = "registry.qits."+f.s.Platform.Domain+"/qits/x:0.9.0", true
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
	args := builds(t, dir, "args")
	if len(args) != 1 {
		t.Fatalf("%d builds, want 1", len(args))
	}
	host := "registry.qits." + f.s.Platform.Domain
	for _, want := range []string{
		`type=image,"name=` + host + `/qits/x:` + relVersion + `,` + host + `/qits/x:latest",push=true`,
		"type=registry,ref=" + host + "/qits/x:0.9.0", "type=inline", "filename=Dockerfile", "dockerfile=docker",
	} {
		if !strings.Contains(args[0], want) {
			t.Fatalf("buildctl was not given %q:\n%s", want, args[0])
		}
	}
	token := gitserver.Token
	var ran *targettest.Ran
	for _, x := range tgt.Ran() {
		if strings.Contains(x.Script, checkout.OwnBuildScript) {
			ran = &x
		}
	}
	if ran == nil {
		t.Fatal("no own build ran")
	}
	secrets := 0
	for k, v := range ran.Env {
		if strings.Contains(v, token) || strings.Contains(v, b64("token:"+token)) {
			if k != checkout.RegistryAuthEnv {
				t.Fatalf("the push token is in %s, want only %s", k, checkout.RegistryAuthEnv)
			}
			secrets++
		}
		if k == "QITS_TOKEN" || strings.Contains(k, "BEARER") {
			t.Fatalf("a platform credential %s reached the build", k)
		}
	}
	if secrets != 1 {
		t.Fatalf("the push token is in %d variables, want 1", secrets)
	}
	env := builds(t, dir, "env")[0]
	if strings.Contains(env, token) || strings.Contains(env, b64("token:"+token)) || strings.Contains(env, checkout.RegistryAuthEnv) {
		t.Fatal("buildctl's environment carries the push token")
	}
	if cfg := builds(t, dir, "config")[0]; !strings.Contains(cfg, b64("token:"+token)) || !strings.Contains(cfg, host) {
		t.Fatalf("buildctl's docker config has no push token for %s: %s", host, cfg)
	}
	if f.creds.liveCount() != 0 {
		t.Fatalf("%d push tokens live after the build, want 0", f.creds.liveCount())
	}
	row, err := f.q.GetImageBuild(f.ctx, ownerRefOf(t, f))
	if err == nil && (row.LeaseID == nil || !strings.HasPrefix(*row.LeaseID, "imgr-")) {
		t.Fatalf("the stored build follows %v, want its own command", row.LeaseID)
	}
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
	sb := &checkout.SystemImageBuilds{System: f.s.System, Credentials: f.creds, Platform: f.s.Platform, Image: f.s.ToolsImage, DB: f.s.DB}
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

// qits-3959: the request's own buildkitd pulls as the shared builder does.
// The runner gives the container the node's registry tables (base64); the
// script writes them to buildkitd.toml in the run's temp dir and starts
// buildkitd with it. A container without them (an older runner) starts
// buildkitd without a config, as before.
func TestAnOwnBuildkitdStartsWithTheNodesRegistryConfigWhenTheRunnerGivesOne(t *testing.T) {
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
// readStates notices it on the TargetExecChanged pass and fires
// OnReleaseProgress so ReleasePass advances to the next image or publish step
// immediately instead of waiting for FoldInterval.
func TestOnReleaseProgressFiresWhenOwnImageBuildExits(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	fakeBuilder(t, tgt, false, 0)
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	sb := &checkout.SystemImageBuilds{System: f.s.System, Credentials: f.creds, Platform: f.s.Platform, Image: f.s.ToolsImage, DB: f.s.DB}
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

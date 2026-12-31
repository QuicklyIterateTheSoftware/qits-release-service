package checkout_test

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/publish"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// routedImages answers each build by its kind: states keys a build by
// "<name>", "<name> check <target>" or "<name> export <dir>"; a build it
// has no state for is BUILT.
type routedImages struct {
	states map[string]checkout.ImageState
	builds []checkout.ImageBuild
}

func buildKey(ib checkout.ImageBuild) string {
	switch {
	case ib.Check != "":
		return ib.Name + " check " + ib.Check
	case ib.OutputDir != "":
		return ib.Name + " export " + ib.OutputDir
	}
	return ib.Name
}

func (b *routedImages) Build(_ context.Context, ib checkout.ImageBuild) (checkout.ImageState, error) {
	b.builds = append(b.builds, ib)
	if st, ok := b.states[buildKey(ib)]; ok {
		return st, nil
	}
	return checkout.ImageState{State: checkout.ImageBuilt}, nil
}

func (b *routedImages) keys() []string {
	var out []string
	for _, ib := range b.builds {
		out = append(out, buildKey(ib))
	}
	return out
}

// declaredRelease commits release.yml and tags the release.
func (f *fixture) declaredRelease(yml string) (store.ReleaseRequest, store.ReleaseRelease) {
	f.t.Helper()
	f.s.Releases = tagReads{gitGithost: f.gh}
	r := f.open(requests.Pending)
	f.repo.Commit(r.FoldBranch, ".config/qits/release.yml", yml)
	sha := f.fold(r, requests.Released, map[string]string{"docker/Dockerfile": "FROM scratch\n"})
	return r, f.released(r, sha, true)
}

// qits-3883: an image with a build: map is built from it: its Dockerfile,
// target, substituted args and lease size; its check target first, with no
// push; :latest as a tag of its one push; the layer cache imported and
// exported. An image whose args name another in ${IMAGE:…} is built after
// it, whatever order release.yml declares them in.
func TestADeclaredImageIsBuiltFromItsBuildMap(t *testing.T) {
	f := newFixture(t)
	r, rel := f.declaredRelease("artifacts:\n" +
		"  - type: docker\n    name: qits/b\n    build:\n" +
		"      dockerfile: build/b.Dockerfile\n      target: img\n      check: [check]\n      latest: true\n" +
		"      args: { BASE: \"${IMAGE:qits/a}\", V: \"v${VERSION}\" }\n      memory-mb: 7000\n      timeout-seconds: 5400\n" +
		"  - { type: docker, name: qits/a }\n")
	b := &routedImages{}
	f.s.Builds = b
	out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
	if err != nil || out.State != requests.PhasePassed || len(out.Published) != 2 {
		t.Fatalf("%+v %v", out, err)
	}
	if got := b.keys(); !slices.Equal(got, []string{"qits/a", "qits/b check check", "qits/b"}) {
		t.Fatalf("builds %v, want qits/a's push, then qits/b's check and its push: one build per image, no :latest of its own", got)
	}
	a, check, push := b.builds[0], b.builds[1], b.builds[2]
	if a.Dockerfile != "Dockerfile" || a.DockerfileDir != "docker" || a.Target != "" || len(a.Tags) != 0 || !a.CacheInline || a.CacheFrom != "" {
		t.Fatalf("an image with no build: map and no release before it: %+v", a)
	}
	latest := "registry.qits.example.org/qits/b:latest"
	if check.Target != "check" || len(check.Tags) != 0 || check.CacheInline || check.CacheFrom != latest || check.DockerfileDir != "build" || check.Dockerfile != "b.Dockerfile" {
		t.Fatalf("the check build: %+v", check)
	}
	wantArgs := map[string]string{"BASE": "registry.qits.example.org/qits/a:" + relVersion, "V": "v" + relVersion}
	if push.Target != "img" || push.DockerfileDir != "build" || push.Dockerfile != "b.Dockerfile" || !maps.Equal(push.BuildArgs, wantArgs) ||
		push.MemoryMB != 7000 || push.TimeoutSeconds != 5400 || !slices.Equal(push.Tags, []string{latest}) || !push.CacheInline ||
		push.CacheFrom != latest || push.Check != "" || push.OutputDir != "" {
		t.Fatalf("the push build: %+v", push)
	}
	if !maps.Equal(check.BuildArgs, push.BuildArgs) || check.MemoryMB != push.MemoryMB {
		t.Fatalf("the check builds what the push builds: %+v", check)
	}
}

// qits-3883: a check target that fails fails the image, naming the target,
// and nothing of it is pushed; while it builds, the image waits.
func TestAFailedCheckTargetPushesNothing(t *testing.T) {
	f := newFixture(t)
	r, rel := f.declaredRelease("artifacts:\n  - { type: docker, name: qits/x, build: { check: [check, trust] } }\n")
	b := &routedImages{states: map[string]checkout.ImageState{"qits/x check trust": {State: checkout.ImageBuilding, Detail: "lease 9"}}}
	f.s.Builds = b
	out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
	if err != nil || out.State != requests.PhasePending || !strings.Contains(out.Detail, "the check target trust of the image qits/x is building: lease 9") {
		t.Fatalf("%+v %v", out, err)
	}
	b.states["qits/x check trust"] = checkout.ImageState{State: checkout.ImageFailed, Detail: "check-tools.sh exited 1"}
	out, err = f.s.Publish(f.ctx, r, rel, release.Plan{})
	if err != nil || out.State != requests.PhaseFailed ||
		!strings.Contains(out.Detail, "the image qits/x failed its check target trust, so nothing of it is pushed: check-tools.sh exited 1") {
		t.Fatalf("%+v %v", out, err)
	}
	for _, ib := range b.builds {
		if ib.Check == "" && ib.OutputDir == "" {
			t.Fatalf("a push was asked for after a check failed: %v", b.keys())
		}
	}
}

// qits-3883: an image that is not latest imports the layer cache of its
// repository's release before this one.
func TestAnImageImportsTheCacheOfThePreviousRelease(t *testing.T) {
	f := newFixture(t)
	r, rel := f.declaredRelease("artifacts:\n  - { type: docker, name: qits/x }\n")
	gv := "v0.20261201.1"
	prev, err := f.q.InsertRelease(f.ctx, store.InsertReleaseParams{RequestID: r.ID, FoldSha: strings.Repeat("e", 40), Mode: "LIVE",
		Stage: requests.StageFinalized, Version: "2026.1201.1", GoVersion: &gv, Tag: "2026.1201.1", Plan: []byte("{}"), CreatedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.DB.Exec(f.ctx, "update release_release set publish_state = 'PASSED', tagged_at = now() - interval '1 day' where id = $1", prev.ID); err != nil {
		t.Fatal(err)
	}
	b := &routedImages{}
	f.s.Builds = b
	if out, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil || out.State != requests.PhasePassed {
		t.Fatalf("%+v %v", out, err)
	}
	if len(b.builds) != 1 || b.builds[0].CacheFrom != "registry.qits.example.org/qits/x:2026.1201.1" || !b.builds[0].CacheInline {
		t.Fatalf("%+v", b.builds)
	}
}

// qits-3883: an image that declares sbom-target has that stage exported,
// after its push, into the directory of its sbom: path in the release
// worktree; nothing is pushed by the export. A failed export leaves the
// image published (the Dockerfile's SBOM stands in).
func TestAnSbomTargetIsExportedAfterThePush(t *testing.T) {
	f := newFixture(t)
	r, rel := f.declaredRelease("artifacts:\n  - { type: docker, name: qits/x, sbom: out/sbom.json, build: { target: image, sbom-target: sbom } }\n")
	b := &routedImages{states: map[string]checkout.ImageState{"qits/x export out": {State: checkout.ImageBuilding, Detail: "lease 3"}}}
	f.s.Builds = b
	out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
	if err != nil || out.State != requests.PhasePending || !strings.Contains(out.Detail, "the SBOM of the image qits/x is exported (target sbom): lease 3") {
		t.Fatalf("%+v %v", out, err)
	}
	if got := b.keys(); !slices.Equal(got, []string{"qits/x", "qits/x export out"}) {
		t.Fatal(got)
	}
	e := b.builds[1]
	if e.Target != "sbom" || e.OutputDir != "out" || len(e.Tags) != 0 || e.CacheInline || e.Worktree != "rel/"+relVersion {
		t.Fatalf("%+v", e)
	}
	b.states["qits/x export out"] = checkout.ImageState{State: checkout.ImageFailed, Detail: "no stage sbom"}
	if out, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil || out.State != requests.PhasePassed || len(out.Published) != 1 {
		t.Fatalf("%+v %v", out, err)
	}
}

// qits-3883: an image whose args name an image the release does not build,
// or images that name each other, fail the release, saying why; nothing is
// built.
func TestImagesThatCannotBeOrderedFail(t *testing.T) {
	f := newFixture(t)
	// release.yml refuses a cycle itself; the images built here come from
	// the docker artifacts, so the reason is release.yml's.
	r, rel := f.declaredRelease("artifacts:\n" +
		"  - { type: docker, name: qits/a, build: { args: { X: \"${IMAGE:qits/b}\" } } }\n" +
		"  - { type: docker, name: qits/b, build: { args: { X: \"${IMAGE:qits/a}\" } } }\n")
	b := &routedImages{}
	f.s.Builds = b
	out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
	if err != nil || out.State != requests.PhaseFailed || !strings.Contains(out.Detail, "cycle") {
		t.Fatalf("%+v %v", out, err)
	}
	if len(b.builds) != 0 {
		t.Fatalf("%v", b.keys())
	}
}

// qits-3883: an image that exports its SBOM is pushed, then exported into
// the release worktree, and only then does the publish step run (qits-3884
// holds it for every image build, the export included), whose manifest names
// the exported file for it to submit.
func TestAnExportedSbomIsBuiltBeforeThePublishStep(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.s.Builds = &checkout.SystemImageBuilds{
		System: f.sys, Credentials: f.creds, Platform: f.s.Platform,
		Image: f.s.ToolsImage, Pin: f.s.PinImage, Holdings: f.held,
	}
	f.sys.shim = t.TempDir()
	shim := "#!/bin/sh\nif [ \"$1\" = publish-artifacts ]; then\n" +
		"  echo \"$QITS_STEP_NONCE \"'qits-release-publish: {\"artifacts\":[]}'\n" +
		"  exit 0\nfi\nexec " + filepath.Join(binDir(t), "qits-release-service") + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(f.sys.shim, "qits-release-service"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	r, rel := f.declaredRelease("artifacts:\n  - { type: docker, name: qits/x, sbom: out/sbom.json, build: { sbom-target: sbom } }\n")
	stepStarted := func(step string) string {
		for _, l := range f.sys.leaseList() {
			if strings.Contains(l.Env["QITS_RELEASE_STEP"], step) {
				return l.Env[publish.EnvManifest]
			}
		}
		return ""
	}
	imageLease := func(export bool) (string, *system.StepLease) {
		f.sys.mu.Lock()
		defer f.sys.mu.Unlock()
		for i, l := range f.sys.started {
			if l.ImageBuild != nil && (l.ImageBuild.OutputDir != "") == export {
				return f.sys.order[i], &f.sys.started[i]
			}
		}
		return "", nil
	}
	code0 := 0
	f.until("the image's push lease starts", func() bool {
		if _, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
			t.Fatal(err)
		}
		id, _ := imageLease(false)
		return id != ""
	})
	pushID, _ := imageLease(false)
	f.pass()
	if stepStarted("publish-artifacts") != "" {
		t.Fatalf("the publish step started before the image was built\n%s", f.describe())
	}
	f.sys.set(pushID, system.Exited, &code0, false)
	f.until("the SBOM export lease starts", func() bool {
		if _, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
			t.Fatal(err)
		}
		id, _ := imageLease(true)
		return id != ""
	})
	exportID, export := imageLease(true)
	if ib := export.ImageBuild; ib.Push || ib.Image != "" || ib.Target != "sbom" || ib.OutputDir != "out" {
		t.Fatalf("%+v", ib)
	}
	f.pass()
	if stepStarted("publish-artifacts") != "" {
		t.Fatalf("the publish step started before the SBOM was exported\n%s", f.describe())
	}
	f.sys.set(exportID, system.Exited, &code0, false)
	var manifest string
	f.until("the publish step starts", func() bool {
		if _, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
			t.Fatal(err)
		}
		manifest = stepStarted("publish-artifacts")
		return manifest != ""
	})
	m, err := publish.ParseManifest(manifest)
	if err != nil || len(m.Images) != 1 || m.Images[0].Path != "out/sbom.json" {
		t.Fatalf("%+v %v", m.Images, err)
	}
	out := f.publishUntil(r, rel)
	if out.State != requests.PhasePassed || len(out.Published) != 1 || out.Published[0].Name != "qits/x" {
		t.Fatalf("%+v", out)
	}
	if n := len(f.imageLeases()); n != 2 {
		t.Fatalf("%d image leases, want the push and the export", n)
	}
}

// qits-6065: a daemon-only repository (no docker artifact, e.g. archetype:
// go-library or archetype: daemon with type: daemon artifacts and a prior
// published release) runs "export daemon" and "export daemon sbom" as worktree
// export steps with no CacheFrom/CacheInline/Tags, and never feeds those step
// names into the release Docker image builder.
func TestADaemonOnlyReleaseWithPriorVersionPublishesWithoutImageCacheError(t *testing.T) {
	for _, archetype := range []string{"go-library", "daemon"} {
		t.Run(archetype, func(t *testing.T) {
			f := newFixture(t)
			f.sys.run = true
			f.s.Releases = tagReads{gitGithost: f.gh}
			f.s.Builds = &checkout.SystemImageBuilds{
				System: f.sys, Credentials: f.creds, Platform: f.s.Platform,
				Image: f.s.ToolsImage, Pin: f.s.PinImage, Holdings: f.held,
			}
			f.sys.shim = t.TempDir()
			shim := "#!/bin/sh\nif [ \"$1\" = publish-artifacts ]; then\n" +
				"  echo \"$QITS_STEP_NONCE \"'qits-release-publish: {\"artifacts\":[{\"id\":\"a1\",\"type\":\"daemon\",\"name\":\"qits-x-daemon\",\"version\":\"" + relVersion + "\",\"outcome\":\"published\"}]}'\n" +
				"  exit 0\nfi\nexec " + filepath.Join(binDir(t), "qits-release-service") + " \"$@\"\n"
			if err := os.WriteFile(filepath.Join(f.sys.shim, "qits-release-service"), []byte(shim), 0o755); err != nil {
				t.Fatal(err)
			}
			r := f.open(requests.Pending)
			f.repo.Commit(r.FoldBranch, ".config/qits/release.yml", "archetype: "+archetype+"\nartifacts:\n  - { type: daemon, name: qits-x-daemon, sbom: .sbom/daemon/sbom.json }\n")
			f.repo.Commit(r.FoldBranch, ".config/qits/release-steps.yml", "dependencies:\n  - name: go modules\n    key: [\"go.mod\"]\n    memory: 100\n    script: 'true'\npublish:\n  - name: publish modules\n    memory: 100\n    script: 'true'\n  - name: publish jars\n    memory: 100\n    script: 'true'\n")
			f.repo.Commit(r.FoldBranch, "docker/Dockerfile", "FROM scratch\n")

			// Seed a prior published release so any stray imageAsks call would
			// attempt to construct CacheFrom with prev ("export daemon:2026.1201.1").
			gv := "v0.20261201.1"
			prev, err := f.q.InsertRelease(f.ctx, store.InsertReleaseParams{
				RequestID: r.ID, FoldSha: strings.Repeat("e", 40), Mode: "LIVE",
				Stage: requests.StageFinalized, Version: "2026.1201.1", GoVersion: &gv,
				Tag: "2026.1201.1", Plan: []byte("{}"), CreatedAt: time.Now().UTC().Add(-24 * time.Hour),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.DB.Exec(f.ctx, "update release_release set publish_state = 'PASSED', tagged_at = now() - interval '1 day' where id = $1", prev.ID); err != nil {
				t.Fatal(err)
			}

			sha := f.fold(r, requests.Released, nil)
			rel := f.released(r, sha, true)

			done := map[string]bool{}
			var exportLeases []*system.ImageBuild
			f.until("daemon-only publish finishes", func() bool {
				out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
				if err != nil {
					t.Fatal(err)
				}
				f.sys.mu.Lock()
				for id, l := range f.sys.leases {
					if l.SlotType != "IMAGE_BUILD" || done[id] {
						continue
					}
					var ib *system.ImageBuild
					for _, s := range f.sys.started {
						if s.OwnerRef == l.OwnerRef && s.ImageBuild != nil {
							ib = s.ImageBuild
						}
					}
					code := 0
					l.State, l.ExitCode, done[id] = system.Exited, &code, true
					exportLeases = append(exportLeases, ib)
					if ib.Push {
						t.Errorf("unexpected push image lease on daemon-only release: %+v", ib)
						continue
					}
					file, body := "qits-x-daemon", "\x7fELF"
					if ib.Target == "sbom" {
						file, body = "sbom.json", `{"bomFormat":"CycloneDX","specVersion":"1.6"}`
					}
					dir := filepath.Join(f.sys.volume, ib.Worktree, ib.OutputDir)
					if err := os.MkdirAll(dir, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				f.sys.mu.Unlock()
				return out.State != requests.PhasePending
			})
			out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
			if err != nil || out.State != requests.PhasePassed || len(out.Published) != 1 || out.Published[0].Name != "qits-x-daemon" {
				t.Fatalf("%+v %v\n%s", out, err, f.describe())
			}
			if len(exportLeases) != 2 {
				t.Fatalf("got %d IMAGE_BUILD leases, want 2 (export daemon + export daemon sbom)", len(exportLeases))
			}
			for _, ib := range exportLeases {
				if ib.Push || ib.OutputDir == "" || ib.CacheFrom != "" || ib.CacheInline || len(ib.Tags) != 0 {
					t.Errorf("unexpected export IMAGE_BUILD spec: %+v", ib)
				}
			}
		})
	}
}

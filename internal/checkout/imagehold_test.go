package checkout_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// imageAndPackageRelease is a release of an image and a package artifact,
// built by SystemImageBuilds on the fixture's database: a publish step shim
// answers as qits-artifacts would have let it, so a publish that ran shows.
func imageAndPackageRelease(t *testing.T, f *fixture) (store.ReleaseRequest, store.ReleaseRelease) {
	t.Helper()
	return imageAndPackageReleaseOf(t, f, "  - { type: docker, name: qits/x }\n")
}

// imageAndPackageReleaseOf is imageAndPackageRelease with docker, the
// release.yml line of its image.
func imageAndPackageReleaseOf(t *testing.T, f *fixture, docker string) (store.ReleaseRequest, store.ReleaseRelease) {
	t.Helper()
	f.sys.run = true
	f.s.Releases = tagReads{gitGithost: f.gh}
	f.s.Builds = f.storedBuilds()
	f.sys.shim = t.TempDir()
	shim := "#!/bin/sh\nif [ \"$1\" = publish-artifacts ]; then\n" +
		"  test -n \"$QITS_TOKEN\" || exit 7\n" +
		"  echo \"$QITS_STEP_NONCE \"'qits-release-publish: {\"artifacts\":[{\"id\":\"a1\",\"type\":\"go\",\"name\":\"qits-x\",\"version\":\"" + relGo + "\",\"outcome\":\"published\"}]}'\n" +
		"  exit 0\nfi\nexec " + filepath.Join(binDir(t), "qits-release-service") + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(f.sys.shim, "qits-release-service"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	r := f.open(requests.Pending)
	f.repo.Commit(r.FoldBranch, ".config/qits/release.yml",
		"artifacts:\n"+docker+"  - { type: go, name: qits-x, path: golib }\n")
	f.repo.Commit(r.FoldBranch, "docker/Dockerfile", "FROM scratch\n")
	f.repo.Commit(r.FoldBranch, "golib/go.mod", "module qits.example.org/qits-x\n\ngo 1.27\n")
	sha := f.fold(r, requests.Released, map[string]string{"golib/x.go": "package x\n"})
	rel := f.released(r, sha, false)
	gitserver.Git(t, f.repo.Bare(), "tag", relVersion, sha)
	return r, rel
}

// publishLeases counts the leases asked for the publish artifacts step.
func (f *fixture) publishLeases() int {
	n := 0
	for _, l := range f.sys.leaseList() {
		if strings.Contains(l.Env["QITS_RELEASE_STEP"], "publish-artifacts") {
			n++
		}
	}
	return n
}

// publishStep is the newest run of the release's publish artifacts step.
func (f *fixture) publishStep(r store.ReleaseRequest) checkout.StepView {
	f.t.Helper()
	steps, err := f.s.Steps(f.ctx, r.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, s := range steps {
		if s.Phase == "publish" && s.Step == "publish artifacts" {
			return s
		}
	}
	f.t.Fatalf("no publish artifacts step: %s", f.describe())
	return checkout.StepView{}
}

// imageLeaseID is the id of the newest IMAGE_BUILD lease, "" when none.
func (f *fixture) imageLeaseID() string {
	f.sys.mu.Lock()
	defer f.sys.mu.Unlock()
	for i := len(f.sys.started) - 1; i >= 0; i-- {
		if f.sys.started[i].ImageBuild != nil {
			return f.sys.order[i]
		}
	}
	return ""
}

// untilImageLease publishes until an IMAGE_BUILD lease other than but
// starts, with the phase pending throughout.
func (f *fixture) untilImageLease(r store.ReleaseRequest, rel store.ReleaseRelease, but string) string {
	f.t.Helper()
	var id string
	f.until("an IMAGE_BUILD lease starts", func() bool {
		out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
		if err != nil || out.State != requests.PhasePending {
			f.t.Fatalf("%+v %v\n%s", out, err, f.describe())
		}
		id = f.imageLeaseID()
		return id != "" && id != but
	})
	return id
}

// assertHeld checks that the publish artifacts step is QUEUED, waiting for
// the images, and that no lease was asked for it.
func (f *fixture) assertHeld(r store.ReleaseRequest) {
	f.t.Helper()
	f.until("the publish step waits for the images", func() bool {
		st := f.publishStep(r)
		return st.Detail != nil && strings.HasPrefix(*st.Detail, "Waiting for the release's images before publishing: ")
	})
	if st := f.publishStep(r); st.State.String() != apigen.ReleaseStepStateQueued.String() || st.LeaseID != nil || f.publishLeases() != 0 {
		f.t.Fatalf("the publish step is not held: %+v, %d publish leases\n%s", st, f.publishLeases(), f.describe())
	}
}

// qits-3884, the reproduction: an image that fails leaves nothing of the
// version published. The publish artifacts step waits for the image, never
// asks for a lease, and is skipped once the image failed; the phase fails with
// the image's reason.
func TestAFailedImageLeavesNothingPublished(t *testing.T) {
	f := newFixture(t)
	r, rel := imageAndPackageRelease(t, f)
	id := f.untilImageLease(r, rel, "")
	f.assertHeld(r)
	code1 := 1
	f.sys.set(id, system.Exited, &code1, false)
	f.sys.mu.Lock()
	f.sys.logs[id] = "2026-12-14T09:00:00Z ERROR: Dockerfile RUN failed\n"
	f.sys.mu.Unlock()
	out := f.publishUntil(r, rel)
	if out.State != requests.PhaseFailed || !strings.Contains(out.Detail, "the image qits/x failed") || !strings.Contains(out.Detail, "Dockerfile RUN failed") {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
	f.until("the publish step is skipped", func() bool { return f.publishStep(r).State.String() == apigen.ReleaseStepStateSkipped.String() })
	for range 3 {
		f.pass()
	}
	if st := f.publishStep(r); st.State.String() != apigen.ReleaseStepStateSkipped.String() || st.StartedAt != nil || !strings.Contains(*st.Detail, "the image qits/x failed") || f.publishLeases() != 0 {
		t.Fatalf("the publish step ran or was asked for: %+v, %d publish leases\n%s", st, f.publishLeases(), f.describe())
	}
	if out, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil || out.State != requests.PhaseFailed {
		t.Fatalf("%+v %v", out, err)
	}
	if f.creds.liveCount() != 0 {
		t.Fatalf("%d live tokens", f.creds.liveCount())
	}
}

// qits-3884: while an image builds, the phase is pending on it and the
// publish artifacts step stays queued, its lease not asked for, however
// many passes run.
func TestThePublishStepWaitsWhileAnImageBuilds(t *testing.T) {
	f := newFixture(t)
	r, rel := imageAndPackageRelease(t, f)
	id := f.untilImageLease(r, rel, "")
	f.sys.set(id, system.Running, nil, false)
	for range 5 {
		out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
		if err != nil || out.State != requests.PhasePending || !strings.Contains(out.Detail, "the image qits/x is building") {
			t.Fatalf("%+v %v", out, err)
		}
		f.pass()
	}
	f.assertHeld(r)
	if st := f.publishStep(r); !strings.Contains(*st.Detail, "the image qits/x is building") {
		t.Fatalf("%+v", st)
	}
	// The steps before it ran: stage artifacts passed.
	steps, err := f.s.Steps(f.ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range steps {
		if s.Step == "stage artifacts" && s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
			t.Fatalf("stage artifacts is %s\n%s", s.State, f.describe())
		}
	}
	// The worktree is not READY while its publish step waits.
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String()); w.State.String() == checkout.Ready || w.State.String() == checkout.Failed {
		t.Fatalf("%+v", w)
	}
}

// qits-3884: no publish artifacts lease is asked before every image is
// BUILT; then the step runs and the phase passes with the step's published
// artifacts and the image.
func TestImagesAreBuiltBeforePublishArtifacts(t *testing.T) {
	f := newFixture(t)
	r, rel := imageAndPackageRelease(t, f)
	id := f.untilImageLease(r, rel, "")
	f.assertHeld(r)
	code0 := 0
	f.sys.set(id, system.Exited, &code0, false)
	out := f.publishUntil(r, rel)
	if out.State != requests.PhasePassed || len(out.Published) != 2 ||
		out.Published[0].Name != "qits-x" || out.Published[1].Type != "docker" || out.Published[1].Name != "qits/x" ||
		!strings.Contains(out.Detail, "go qits-x "+relGo+": published; image(s) qits/x") {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
	// The publish lease came after the image lease, which had exited.
	f.sys.mu.Lock()
	img, pub := -1, -1
	for i, l := range f.sys.started {
		if l.ImageBuild != nil && img < 0 {
			img = i
		}
		if strings.Contains(l.Env["QITS_RELEASE_STEP"], "publish-artifacts") && pub < 0 {
			pub = i
		}
	}
	f.sys.mu.Unlock()
	if img < 0 || pub < img {
		t.Fatalf("the publish lease (%d) was asked before the image lease (%d)", pub, img)
	}
	if f.creds.liveCount() != 0 {
		t.Fatalf("%d live tokens", f.creds.liveCount())
	}
}

// qits-3884: the hold is decided from the stored builds. A restart (a fresh
// builder with nothing in memory) keeps the step held while the image is
// not built, and once the build's outcome is stored, the passes alone
// start the publish step: nothing asks the builder again for it.
func TestTheImageHoldSurvivesARestart(t *testing.T) {
	f := newFixture(t)
	r, rel := imageAndPackageRelease(t, f)
	id := f.untilImageLease(r, rel, "")
	f.assertHeld(r)

	// The restart while building: still held.
	f.s.Builds = f.storedBuilds()
	for range 3 {
		f.pass()
	}
	f.assertHeld(r)

	// The image is built, its outcome stored by the publish phase's ask.
	code0 := 0
	f.sys.set(id, system.Exited, &code0, false)
	out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
	if err != nil || out.State != requests.PhasePending {
		t.Fatalf("%+v %v", out, err)
	}

	// The restart after: passes alone, from what is stored, let the step run.
	f.s.Builds = f.storedBuilds()
	f.until("the publish step runs", func() bool { return f.publishLeases() > 0 })
	f.s.Builds = f.storedBuilds()
	out = f.publishUntil(r, rel)
	if out.State != requests.PhasePassed || len(out.Published) != 2 {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
	if n := len(f.imageLeases()); n != 1 {
		t.Fatalf("%d image leases, want 1", n)
	}
}

// qits-3883 with qits-3884: the export of an image's sbom-target is one of
// the builds the publish step waits for, but a failed one is done, as it is
// for the phase: the step runs and the phase passes with the image.
func TestAFailedSbomExportDoesNotHoldThePublishStep(t *testing.T) {
	f := newFixture(t)
	r, rel := imageAndPackageReleaseOf(t, f, "  - { type: docker, name: qits/x, sbom: out/sbom.json, build: { sbom-target: sbom } }\n")
	push := f.untilImageLease(r, rel, "")
	f.assertHeld(r)
	code0, code1 := 0, 1
	f.sys.set(push, system.Exited, &code0, false)
	export := f.untilImageLease(r, rel, push)
	f.assertHeld(r)
	f.sys.set(export, system.Exited, &code1, false)
	out := f.publishUntil(r, rel)
	if out.State != requests.PhasePassed || len(out.Published) != 2 || out.Published[1].Name != "qits/x" {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
	if n := len(f.imageLeases()); n != 2 {
		t.Fatalf("%d image leases, want the push and the export", n)
	}
}

// OnReleaseProgress wakes requests.ReleasePass as soon as publish artifacts
// enters its image hold (all pre-image steps done) and again when the release
// worktree settles, without waiting for FoldInterval.
func TestOnReleaseProgressFiresOnImageHoldAndReleaseSettle(t *testing.T) {
	f := newFixture(t)
	wakes := 0
	f.s.OnReleaseProgress = func() { wakes++ }
	r, rel := imageAndPackageRelease(t, f)
	id := f.untilImageLease(r, rel, "")
	f.assertHeld(r)
	if wakes == 0 {
		t.Fatal("OnReleaseProgress did not fire when publish artifacts entered image hold")
	}
	afterHold := wakes
	for range 3 {
		f.pass()
	}
	if wakes != afterHold {
		t.Fatalf("OnReleaseProgress fired %d extra times while hold detail was unchanged", wakes-afterHold)
	}
	code0 := 0
	f.sys.set(id, system.Exited, &code0, false)
	out := f.publishUntil(r, rel)
	if out.State != requests.PhasePassed {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
	if wakes <= afterHold {
		t.Fatal("OnReleaseProgress did not fire when the release worktree settled")
	}
}

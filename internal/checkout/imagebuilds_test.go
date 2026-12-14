package checkout_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// storedBuilds is a SystemImageBuilds as a fresh process makes it: nothing
// in memory, the fixture's database behind it.
func (f *fixture) storedBuilds() *checkout.SystemImageBuilds {
	return &checkout.SystemImageBuilds{
		System: f.sys, Credentials: f.creds, Platform: f.s.Platform, Image: f.s.ToolsImage, DB: f.s.DB,
	}
}

func (f *fixture) imageBuild(r store.ReleaseRequest, name string) checkout.ImageBuild {
	return checkout.ImageBuild{
		RequestID: r.ID, WorkKey: "rel-" + r.QualifiedID, Version: relVersion, Generation: 1,
		ProjectID: r.ProjectID, Repository: r.RepoID, Worktree: "rel/" + relVersion,
		Name: name, DockerfileDir: "docker", Dockerfile: "Dockerfile",
	}
}

// imageLeases are the IMAGE_BUILD leases started, oldest first.
func (f *fixture) imageLeases() []system.StepLease {
	var out []system.StepLease
	for _, l := range f.sys.leaseList() {
		if l.ImageBuild != nil {
			out = append(out, l)
		}
	}
	return out
}

func (f *fixture) build(sb *checkout.SystemImageBuilds, b checkout.ImageBuild, state string) checkout.ImageState {
	f.t.Helper()
	st, err := sb.Build(f.ctx, b)
	if err != nil || st.State != state {
		f.t.Fatalf("%+v %v, want %s", st, err, state)
	}
	return st
}

// qits-3882: an image built before a restart answers BUILT, with its digest,
// from a fresh SystemImageBuilds on the same database; no second lease
// starts.
func TestABuiltImageStaysBuiltAcrossARestart(t *testing.T) {
	f := newFixture(t)
	r := f.open(requests.Pending)
	b := f.imageBuild(r, "qits/x")
	f.build(f.storedBuilds(), b, checkout.ImageBuilding)
	id := f.sys.order[len(f.sys.order)-1]
	code0 := 0
	f.sys.set(id, system.Exited, &code0, false)
	f.sys.mu.Lock()
	f.sys.leases[id].Digest = "sha256:abc"
	f.sys.mu.Unlock()
	if st := f.build(f.storedBuilds(), b, checkout.ImageBuilt); st.Digest != "sha256:abc" {
		t.Fatalf("%+v", st)
	}
	if f.sys.ended[id] != checkout.ReasonExited || f.creds.liveCount() != 0 {
		t.Fatalf("the lease was not ended or its push token not deleted: %v %d live", f.sys.ended, f.creds.liveCount())
	}
	st := f.build(f.storedBuilds(), b, checkout.ImageBuilt)
	if st.Digest != "sha256:abc" {
		t.Fatalf("%+v", st)
	}
	if n := len(f.imageLeases()); n != 1 {
		t.Fatalf("a built image started %d leases, want 1", n)
	}
}

// Without a database a fresh SystemImageBuilds knows nothing: the ENDED
// lease is not found and the image builds again (the bug of qits-3882).
func TestAnImageBuildWithoutADatabaseForgetsAcrossARestart(t *testing.T) {
	sys, cr := newSystem(t), newCreds()
	b := checkout.ImageBuild{RequestID: "req-1", WorkKey: "rel-x", Version: relVersion, Generation: 1, Worktree: "rel/" + relVersion, Name: "qits/x"}
	builds := func() *checkout.SystemImageBuilds {
		return &checkout.SystemImageBuilds{System: sys, Credentials: cr, Platform: checkout.NewPlatform("example.org", "", "")}
	}
	if st, err := builds().Build(t.Context(), b); err != nil || st.State != checkout.ImageBuilding {
		t.Fatalf("%+v %v", st, err)
	}
	code0 := 0
	sys.set("lease-1", system.Exited, &code0, false)
	first := builds()
	if st, err := first.Build(t.Context(), b); err != nil || st.State != checkout.ImageBuilt {
		t.Fatalf("%+v %v", st, err)
	}
	if st, err := builds().Build(t.Context(), b); err != nil || st.State != checkout.ImageBuilding || len(sys.leaseList()) != 2 {
		t.Fatalf("%+v %v %d leases", st, err, len(sys.leaseList()))
	}
}

// qits-3882: a fresh SystemImageBuilds follows the lease a BUILDING image
// stored, without looking for it, and deletes the stored push token when it
// exits.
func TestARestartFollowsTheStoredImageBuildLease(t *testing.T) {
	f := newFixture(t)
	r := f.open(requests.Pending)
	b := f.imageBuild(r, "qits/x")
	f.build(f.storedBuilds(), b, checkout.ImageBuilding)
	id := f.sys.order[len(f.sys.order)-1]
	if f.creds.liveCount() != 1 {
		t.Fatalf("%d live tokens, want the push token", f.creds.liveCount())
	}
	f.sys.findErr = errors.New("the lease list does not answer")
	f.sys.set(id, system.Running, nil, false)
	if st := f.build(f.storedBuilds(), b, checkout.ImageBuilding); !strings.Contains(st.Detail, id) {
		t.Fatalf("%+v, want lease %s", st, id)
	}
	code0 := 0
	f.sys.set(id, system.Exited, &code0, false)
	f.build(f.storedBuilds(), b, checkout.ImageBuilt)
	if n := len(f.imageLeases()); n != 1 {
		t.Fatalf("%d leases started, want 1", n)
	}
	if f.creds.liveCount() != 0 || !slices.Contains(f.creds.deleted, "tok-1") {
		t.Fatalf("the stored push token tok-1 was not deleted: deleted %v, %d live", f.creds.deleted, f.creds.liveCount())
	}
	if f.sys.ended[id] != checkout.ReasonExited {
		t.Fatalf("%v", f.sys.ended)
	}
}

// qits-3882: a FAILED image stays FAILED across a restart; a Republish's
// generation is a new build, with a new lease.
func TestAFailedImageStaysFailedUntilANewGeneration(t *testing.T) {
	f := newFixture(t)
	r := f.open(requests.Pending)
	b := f.imageBuild(r, "qits/x")
	f.build(f.storedBuilds(), b, checkout.ImageBuilding)
	id := f.sys.order[len(f.sys.order)-1]
	code1 := 1
	f.sys.set(id, system.Exited, &code1, false)
	failed := f.build(f.storedBuilds(), b, checkout.ImageFailed)
	if st := f.build(f.storedBuilds(), b, checkout.ImageFailed); st.Detail != failed.Detail || !strings.Contains(st.Detail, "exited with 1") {
		t.Fatalf("%+v, want %+v", st, failed)
	}
	if n := len(f.imageLeases()); n != 1 {
		t.Fatalf("%d leases started, want 1", n)
	}
	b.Generation = 2
	f.build(f.storedBuilds(), b, checkout.ImageBuilding)
	if n := len(f.imageLeases()); n != 2 {
		t.Fatalf("%d leases started, want a second for the new generation", n)
	}
}

// qits-3882: qits-system's permanent refusal of the lease is stored too.
func TestARefusedImageBuildStaysFailedAcrossARestart(t *testing.T) {
	f := newFixture(t)
	r := f.open(requests.Pending)
	b := f.imageBuild(r, "qits/x")
	f.sys.startErr = system.Refusal("createLease", 422, "INVALID")
	f.build(f.storedBuilds(), b, checkout.ImageFailed)
	f.sys.startErr = nil
	if st := f.build(f.storedBuilds(), b, checkout.ImageFailed); !strings.Contains(st.Detail, "refused the image build lease") {
		t.Fatalf("%+v", st)
	}
	if n := len(f.imageLeases()); n != 0 || f.creds.liveCount() != 0 {
		t.Fatalf("%d leases, %d live tokens", n, f.creds.liveCount())
	}
}

// qits-3882: a release of two images, restarted once the first is built,
// goes on with the second: the first is not built again.
func TestARestartedReleaseResumesAtTheNextImage(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.s.Releases = tagReads{gitGithost: f.gh}
	f.s.Builds = f.storedBuilds()
	r := f.open(requests.Pending)
	f.repo.Commit(r.FoldBranch, ".config/qits/release.yml", "artifacts:\n  - { type: docker, name: qits/a }\n  - { type: docker, name: qits/b }\n")
	f.repo.Commit(r.FoldBranch, "docker/Dockerfile", "FROM scratch\n")
	sha := f.fold(r, requests.Released, nil)
	rel := f.released(r, sha, false)
	gitserver.Git(t, f.repo.Bare(), "tag", relVersion, sha)
	publish := func(state string) requests.PublishOutcome {
		t.Helper()
		out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
		if err != nil || out.State != state {
			t.Fatalf("%+v %v, want %s", out, err, state)
		}
		return out
	}
	leaseOf := func(name string) string {
		f.sys.mu.Lock()
		defer f.sys.mu.Unlock()
		for i, l := range f.sys.started {
			if l.ImageBuild != nil && strings.Contains(l.ImageBuild.Image, "/"+name+":") {
				return f.sys.order[i]
			}
		}
		return ""
	}
	f.until("the first image's lease starts", func() bool {
		publish(requests.PhasePending)
		return leaseOf("qits/a") != ""
	})
	code0 := 0
	f.sys.set(leaseOf("qits/a"), system.Exited, &code0, false)
	out := publish(requests.PhasePending)
	if !strings.Contains(out.Detail, "the image qits/b is building") || leaseOf("qits/b") == "" {
		t.Fatalf("%+v", out)
	}

	// The restart.
	f.s.Builds = f.storedBuilds()
	out = publish(requests.PhasePending)
	if !strings.Contains(out.Detail, "the image qits/b is building") {
		t.Fatalf("%+v", out)
	}
	if n := len(f.imageLeases()); n != 2 {
		t.Fatalf("%d image leases started, want 2", n)
	}
	f.sys.set(leaseOf("qits/b"), system.Exited, &code0, false)
	// qits-3884: publish artifacts runs only now, once both images are built.
	out = f.publishUntil(r, rel)
	if out.State != requests.PhasePassed {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
	if len(out.Published) != 2 || len(f.imageLeases()) != 2 || f.creds.liveCount() != 0 {
		t.Fatalf("%+v, %d image leases, %d live tokens", out.Published, len(f.imageLeases()), f.creds.liveCount())
	}
}

// qits-3882: a later release of the same request (same generation, a new
// version) pushes :latest again; the versioned key is unchanged.
func TestALaterReleaseOfARequestPushesLatestAgain(t *testing.T) {
	f := newFixture(t)
	r := f.open(requests.Pending)
	b := f.imageBuild(r, "qits/build-images/x")
	b.Version, b.Tag = "v1", "latest"
	f.build(f.storedBuilds(), b, checkout.ImageBuilding)
	id := f.sys.order[len(f.sys.order)-1]
	code0 := 0
	f.sys.set(id, system.Exited, &code0, false)
	f.build(f.storedBuilds(), b, checkout.ImageBuilt)
	b.Version = "v2"
	f.build(f.storedBuilds(), b, checkout.ImageBuilding)
	ls := f.imageLeases()
	if len(ls) != 2 {
		t.Fatalf("%d leases started, want 2", len(ls))
	}
	if img := ls[1].ImageBuild.Image; !strings.HasSuffix(img, "/qits/build-images/x:latest") {
		t.Fatalf("pushed %q, want a :latest ref", img)
	}

	// A versioned build keeps the key it had before Tag existed.
	v := f.imageBuild(r, "qits/build-images/y")
	v.Version = "v1"
	f.build(f.storedBuilds(), v, checkout.ImageBuilding)
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d\x00%s", v.RequestID, v.Version, v.Generation, v.Name)))
	want := "img-" + hex.EncodeToString(sum[:8])
	ls = f.imageLeases()
	if got := ls[len(ls)-1].OwnerRef; got != want {
		t.Fatalf("owner ref %q, want %q", got, want)
	}
}

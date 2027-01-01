package checkout_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/apkversion"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/publish"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

const (
	relVersion = "2026.1208.1"
	relGo      = "v0.20261208.1"
)

// tagReads answers the publish phase's githost reads from the git server.
type tagReads struct {
	*gitGithost
	treeErr error
}

func (g tagReads) TagList(context.Context, string) ([]githost.Tag, error) {
	if err := g.fail(); err != nil {
		return nil, err
	}
	out, _ := g.git("for-each-ref", "--format=%(refname:short) %(objectname)", "refs/tags")
	var tags []githost.Tag
	for _, line := range strings.Split(out, "\n") {
		if name, sha, ok := strings.Cut(line, " "); ok {
			tags = append(tags, githost.Tag{Name: name, CommitSha: sha})
		}
	}
	return tags, nil
}

func (g tagReads) Tree(_ context.Context, _, rev string) ([]string, error) {
	if g.treeErr != nil {
		return nil, g.treeErr
	}
	out, err := g.git("ls-tree", "-r", "--name-only", rev)
	return strings.Fields(out), err
}

// released makes r's release row at the fold commit sha, tagged.
func (f *fixture) released(r store.ReleaseRequest, sha string, tag bool) store.ReleaseRelease {
	f.t.Helper()
	gv := relGo
	rel, err := f.q.InsertRelease(f.ctx, store.InsertReleaseParams{RequestID: r.ID, FoldSha: sha, Mode: "LIVE", Stage: requests.StagePublishing,
		Version: relVersion, GoVersion: &gv, Tag: relVersion, Plan: []byte("{}"), CreatedAt: time.Now().UTC()})
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.s.DB.Exec(f.ctx, "update release_release set release_sha = $1 where id = $2", sha, rel.ID); err != nil {
		f.t.Fatal(err)
	}
	if tag {
		gitserver.Git(f.t, f.repo.Bare(), "tag", relVersion, sha)
	}
	rel.ReleaseSha = &sha
	return rel
}

// publishUntil asks the publish phase until it is no longer pending.
func (f *fixture) publishUntil(r store.ReleaseRequest, rel store.ReleaseRelease) requests.PublishOutcome {
	f.t.Helper()
	var out requests.PublishOutcome
	f.until("the publish phase ends", func() bool {
		var err error
		if out, err = f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
			f.t.Fatal(err)
		}
		return out.State != requests.PhasePending
	})
	return out
}

const goRelease = "artifacts:\n  - { type: go, name: qits-x, path: golib }\n"

func goFold(f *fixture, r store.ReleaseRequest) string {
	f.repo.Commit(r.FoldBranch, ".config/qits/release.yml", goRelease)
	f.repo.Commit(r.FoldBranch, "golib/go.mod", "module qits.example.org/qits-x\n\ngo 1.27\n")
	return f.fold(r, requests.Released, map[string]string{"golib/x.go": "package x\n"})
}

// A release is published from a worktree of its own at the release
// commit: its checkout and dependency steps, then the platform's stage and
// publish steps; only the publish step gets a token, and the volume holds
// none afterwards.
func TestAReleaseIsPublishedInItsOwnWorktree(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.s.Releases = tagReads{gitGithost: f.gh}
	// The store is not reachable from a test: a shim answers the publish
	// step as qits-artifacts would have let it, after the real check ran.
	f.sys.shim = t.TempDir()
	shim := "#!/bin/sh\nif [ \"$1\" = publish-artifacts ]; then\n" +
		"  test -n \"$QITS_TOKEN\" || exit 7\n" +
		"  ls \"$QITS_WORKTREE/../../state/release/" + relVersion + "/a1.zip\" >/dev/null || exit 8\n" +
		"  n=$QITS_STEP_NONCE; if [ -f \"$(dirname \"$0\")/forge\" ]; then n=$(cat \"$(dirname \"$0\")/forge\"); fi\n" +
		"  echo 'qits-release: warning: qits-x had no SBOM; submitted' >&2\n" +
		"  echo 'qits-release-publish: {\"artifacts\":[]}'\n" +
		"  echo \"$n \"'qits-release-publish: {\"artifacts\":[{\"id\":\"a1\",\"type\":\"go\",\"name\":\"qits-x\",\"version\":\"" + relGo + "\",\"outcome\":\"published\"}]}'\n" +
		"  exit 0\nfi\nexec " + filepath.Join(binDir(t), "qits-release-service") + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(f.sys.shim, "qits-release-service"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	r := f.open(requests.Pending)
	sha := goFold(f, r)
	rel := f.released(r, sha, true)
	// A summary line without the run's nonce is not the step's: refused.
	forge := filepath.Join(f.sys.shim, "forge")
	if err := os.WriteFile(forge, []byte("0123456789abcdef0123456789abcdef"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := f.publishUntil(r, rel); out.State != requests.PhaseFailed || !strings.Contains(out.Detail, "printed no summary") {
		t.Fatalf("a forged summary: %+v\n%s", out, f.describe())
	}
	_ = os.Remove(forge)
	if err := f.s.Republish(f.ctx, r.ID, relVersion); err != nil {
		t.Fatal(err)
	}
	out := f.publishUntil(r, rel)
	if out.State != requests.PhasePassed || len(out.Published) != 1 || out.Published[0].Name != "qits-x" || !strings.Contains(out.Detail, "go qits-x "+relGo+": published") {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
	w := f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String())
	if w.Path != "/workspace/rel/"+relVersion {
		t.Fatalf("%+v", w)
	}
	// The stored log keeps what the step printed before its summary, and
	// ends with the summary read from the lines bound to its nonce: the
	// unbound summary line it printed is not kept (qits-3939).
	var tail string
	if err := f.s.DB.QueryRow(f.ctx, "select log_tail from release_step_run where worktree_id = $1 and step = 'publish artifacts' and state = $2 order by id desc limit 1", w.ID, apigen.ReleaseStepStateSucceeded.String()).Scan(&tail); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tail, "qits-x had no SBOM; submitted") || strings.Contains(tail, `{"artifacts":[]}`) ||
		!strings.HasSuffix(tail, "\n"+publish.SummaryPrefix+`{"artifacts":[{"id":"a1","type":"go","name":"qits-x","version":"`+relGo+`","outcome":"published"}]}`) {
		t.Fatalf("%q", tail)
	}
	tokens := 0
	for _, l := range f.sys.leaseList() {
		step := l.Env["QITS_RELEASE_STEP"]
		if l.Env["QITS_WORKTREE"] == w.Path && strings.Contains(step, "stage-artifacts") && l.Env["QITS_PUBLISH_MANIFEST"] == "" {
			t.Fatal("the stage step was told no manifest")
		}
		if l.Env["QITS_WORKTREE"] == w.Path && strings.Contains(step, "publish-artifacts") {
			tokens++
		}
	}
	if tokens == 0 || f.creds.liveCount() != 0 {
		t.Fatalf("publish steps %d, live tokens %d", tokens, f.creds.liveCount())
	}
	noToken(t, f.sys.volume)
	// Asked again, it answers the same without running anything again.
	n := len(f.sys.leaseList())
	if again, _ := f.s.Publish(f.ctx, r, rel, release.Plan{}); again.State != requests.PhasePassed || len(f.sys.leaseList()) != n {
		t.Fatalf("%+v", again)
	}
}

// A publish step that fails fails the phase with its log's last lines; a
// store that is not reachable is such a failure. The step itself tries for
// over a minute (qits-5214, internal/publish), so a shim ends as it does then.
func TestAPublishStepThatFails(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.sys.shim = t.TempDir()
	const away = "GET https://registry.qits.example.org/ did not answer: no route to host (try 5 of 5)"
	shim := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = publish-artifacts ]; then\n  echo 'qits-release: %s' >&2\n  exit %d\nfi\nexec %s \"$@\"\n",
		away, publish.ExitStore, filepath.Join(binDir(t), "qits-release-service"))
	if err := os.WriteFile(filepath.Join(f.sys.shim, "qits-release-service"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	f.s.Releases = tagReads{gitGithost: f.gh}
	r := f.open(requests.Pending)
	rel := f.released(r, goFold(f, r), true)
	out := f.publishUntil(r, rel)
	if out.State != requests.PhaseFailed || !strings.Contains(out.Detail, "publish/publish artifacts failed") || !strings.Contains(out.Detail, away) {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
	// The PUBLISH rerun moves the worktree again: every step runs anew.
	n := len(f.sys.leaseList())
	if err := f.s.Republish(f.ctx, r.ID, relVersion); err != nil {
		t.Fatal(err)
	}
	if out := f.publishUntil(r, rel); out.State != requests.PhaseFailed || len(f.sys.leaseList()) <= n {
		t.Fatalf("%+v", out)
	}
	if err := f.s.Republish(f.ctx, "missing", relVersion); err != nil {
		t.Fatal(err)
	}
}

// What the phase does not publish blocks it before anything runs: an
// image, contracts, an unknown type. A tag at another commit fails it; a
// githost that does not answer keeps it pending.
func TestThePublishPhaseRefusesBeforeItRuns(t *testing.T) {
	f := newFixture(t)
	reads := tagReads{gitGithost: f.gh}
	f.s.Releases = reads
	r := f.open(requests.Pending)
	f.repo.Commit(r.FoldBranch, ".config/qits/release.yml", "artifacts:\n  - { type: docker, name: qits/x }\ncontracts:\n  golden-masters: { from: x }\n")
	sha := f.fold(r, requests.Released, nil)
	rel := f.released(r, sha, false)
	if out, _ := f.s.Publish(f.ctx, r, rel, release.Plan{}); out.State != requests.PhaseFailed || !strings.Contains(out.Detail, "does not stand at the release commit") {
		t.Fatalf("%+v", out)
	}
	gitserver.Git(t, f.repo.Bare(), "tag", relVersion, sha)
	out, _ := f.s.Publish(f.ctx, r, rel, release.Plan{})
	if out.State != requests.PhaseBlocked || !strings.Contains(out.Detail, "docker qits/x: an image is built by the platform's build lease") ||
		!strings.Contains(out.Detail, "contracts golden-masters") || len(f.sys.leaseList()) != 0 {
		t.Fatalf("%+v", out)
	}
	f.s.Releases = tagReads{gitGithost: f.gh, treeErr: context.DeadlineExceeded}
	if out, _ := f.s.Publish(f.ctx, r, rel, release.Plan{}); out.State != requests.PhasePending {
		t.Fatalf("%+v", out)
	}
	f.gh.setDown(true)
	if out, _ := f.s.Publish(f.ctx, r, rel, release.Plan{}); out.State != requests.PhasePending || !strings.Contains(out.Detail, "did not list the tags") {
		t.Fatalf("%+v", out)
	}
	f.gh.setDown(false)
	f.s.Releases = nil
	if out, _ := f.s.Publish(f.ctx, r, rel, release.Plan{}); out.State != requests.PhaseFailed {
		t.Fatalf("%+v", out)
	}
	// A release.yml that declares nothing passes at once.
	f.s.Releases = reads
	r2 := f.open(requests.Pending)
	sha2 := f.fold(r2, requests.Released, nil)
	rel2 := f.released(r2, sha2, false)
	gitserver.Git(t, f.repo.Bare(), "tag", "-f", relVersion, sha2)
	if out, _ := f.s.Publish(f.ctx, r2, rel2, release.Plan{}); out.State != requests.PhasePassed {
		t.Fatalf("%+v", out)
	}
	// A release.yml that is wrong fails.
	r3 := f.open(requests.Pending)
	f.repo.Commit(r3.FoldBranch, ".config/qits/release.yml", "artifacts:\n  - { type: go, name: x, path: ../out }\n")
	sha3 := f.fold(r3, requests.Released, nil)
	rel3 := f.released(r3, sha3, false)
	gitserver.Git(t, f.repo.Bare(), "tag", "-f", relVersion, sha3)
	if out, _ := f.s.Publish(f.ctx, r3, rel3, release.Plan{}); out.State != requests.PhaseFailed {
		t.Fatalf("%+v", out)
	}
}

// A publish step that builds an image blocks the phase before anything
// runs; a plan that cannot be made fails it once the worktree is planned.
func TestThePublishPhaseBlocksAnImageAndFailsWithoutAPlan(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.s.Releases = tagReads{gitGithost: f.gh}
	r := f.open(requests.Pending)
	f.repo.Commit(r.FoldBranch, ".config/qits/release-steps.yml", stepsYML+"publish:\n  - name: build image\n    memory: 100\n    buildkit: true\n    script: 'true'\n")
	rel := f.released(r, goFold(f, r), true)
	out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
	if err != nil || out.State != requests.PhaseBlocked || !strings.Contains(out.Detail, "image build image: an image is built") || len(f.sys.leaseList()) != 0 {
		t.Fatalf("%+v %v", out, err)
	}
	r2 := f.open(requests.Pending)
	f.repo.Commit(r2.FoldBranch, ".config/qits/release-steps.yml", "publish: [\n")
	rel2 := f.released(r2, goFold(f, r2), false)
	gitserver.Git(t, f.repo.Bare(), "tag", "-f", relVersion, *rel2.ReleaseSha)
	if out := f.publishUntil(r2, rel2); out.State != requests.PhaseFailed || !strings.Contains(out.Detail, "could not be planned") {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
}

// From the stage step's start to the publish step's end no other step of
// the request runs on the volume; the stage step waits for the others.
func TestTheVolumeIsHeldWhileARelease(t *testing.T) {
	f := newFixture(t)
	r := f.open(requests.Pending)
	sha := f.repo.Commit(r.FoldBranch, "f", "1\n")
	at := time.Now().UTC()
	tree := func(kind, name string) store.ReleaseWorktree {
		w, err := f.q.InsertWorktree(f.ctx, store.InsertWorktreeParams{RequestID: r.ID, Kind: kind, Name: name, Path: "/workspace/" + name, Branch: r.FoldBranch, UpdatedAt: at})
		if err != nil {
			t.Fatal(err)
		}
		if w, err = f.q.MoveWorktree(f.ctx, store.MoveWorktreeParams{ID: w.ID, WantedSha: &sha, UpdatedAt: at}); err != nil {
			t.Fatal(err)
		}
		return w
	}
	step := func(w store.ReleaseWorktree, pos int32, phase, name, owner, state string) store.ReleaseStepRun {
		run, err := f.q.InsertStepRun(f.ctx, store.InsertStepRunParams{RequestID: r.ID, WorktreeID: w.ID, Generation: w.Generation, Position: pos,
			Phase: phase, Step: name, Owner: owner, Sha: sha, Digest: "d", State: state, CreatedAt: at})
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	fold, rel := tree(apigen.ReleaseWorktreeKindFold.String(), "fold"), tree(apigen.ReleaseWorktreeKindRelease.String(), relVersion)
	build := step(fold, 1, "build", "build", "archetype", apigen.ReleaseStepStateQueued.String())
	stage := step(rel, 1, "publish", "stage artifacts", "platform", apigen.ReleaseStepStateQueued.String())
	pub := step(rel, 2, "publish", "publish artifacts", "platform", apigen.ReleaseStepStateQueued.String())
	step(rel, 0, "publish", "publish package", "archetype", apigen.ReleaseStepStateSucceeded.String())
	gone := tree(apigen.ReleaseWorktreeKindSource.String(), "gone")
	if _, err := f.s.DB.Exec(f.ctx, "update release_worktree set state = 'LEFT' where id = $1", gone.ID); err != nil {
		t.Fatal(err)
	}
	window := func(w store.ReleaseWorktree, run store.ReleaseStepRun) string {
		why, err := checkout.VolumeWindow(f.s, f.ctx, f.request(r.ID), w, run)
		if err != nil {
			t.Fatal(err)
		}
		return why
	}
	if window(fold, build) != "" || window(rel, stage) != "" {
		t.Fatal("nothing holds the volume yet")
	}
	setState := func(run store.ReleaseStepRun, state string) {
		if _, err := f.s.DB.Exec(f.ctx, "update release_step_run set state = $1 where id = $2", state, run.ID); err != nil {
			t.Fatal(err)
		}
	}
	setState(build, apigen.ReleaseStepStateRunning.String())
	if !strings.Contains(window(rel, stage), "Waits for the steps of the other worktrees") {
		t.Fatal("the stage step started beside another step")
	}
	setState(build, apigen.ReleaseStepStateQueued.String())
	setState(stage, apigen.ReleaseStepStateSucceeded.String())
	if !strings.Contains(window(fold, build), "Waits for the release "+relVersion) {
		t.Fatal("a step ran between the stage and the publish")
	}
	setState(pub, apigen.ReleaseStepStateSucceeded.String())
	if window(fold, build) != "" {
		t.Fatal("the volume stayed held after the publish")
	}
	// A stage step that recorded nothing gives the publish step nothing.
	if _, err := checkout.StagedOf(f.s, f.ctx, rel, pub); err == nil {
		t.Fatal("a record was read where none is")
	}
	if _, err := f.s.DB.Exec(f.ctx, "update release_step_run set log_tail = $1 where id = $2",
		`qits-release-staged: {"files":{"a1.zip":"`+strings.Repeat("a", 64)+`"}}`, stage.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := checkout.StagedOf(f.s, f.ctx, rel, pub); err != nil || !strings.Contains(got, "a1.zip") {
		t.Fatal(got, err)
	}
	// How the phase stands, read from the steps of the move.
	if _, err := f.s.DB.Exec(f.ctx, "update release_worktree set planned = generation where id = $1", rel.ID); err != nil {
		t.Fatal(err)
	}
	outcome := func(state, detail string) {
		t.Helper()
		got, why, _, err := checkout.PublishOutcome(f.s, f.ctx, rel)
		if err != nil || got != state || !strings.Contains(why, detail) {
			t.Fatalf("%s %q %v, want %s %q", got, why, err, state, detail)
		}
	}
	setState(pub, apigen.ReleaseStepStateRunning.String())
	outcome(requests.PhasePending, "publish/publish artifacts is running")
	setState(pub, apigen.ReleaseStepStateSucceeded.String())
	outcome(requests.PhaseFailed, "printed no summary")
	if _, err := f.s.DB.Exec(f.ctx, "update release_step_run set state = 'FAILED', detail = 'the store refused' where id = $1", pub.ID); err != nil {
		t.Fatal(err)
	}
	outcome(requests.PhaseFailed, "the store refused")
	setState(pub, apigen.ReleaseStepStateOwed.String())
	outcome(requests.PhaseBlocked, "publish/publish artifacts")
	if err := f.s.Republish(f.ctx, r.ID, relVersion); err != nil {
		t.Fatal(err)
	}
}

// A stage step whose log carries no record bound to its nonce fails, and
// the publish step is told nothing without one.
func TestAStageStepWithoutARecordFails(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.s.Releases = tagReads{gitGithost: f.gh}
	f.sys.shim = t.TempDir()
	shim := "#!/bin/sh\nif [ \"$1\" = stage-artifacts ]; then echo 'qits-release-staged: {\"files\":{}}'; exit 0; fi\n" +
		"exec " + filepath.Join(binDir(t), "qits-release-service") + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(f.sys.shim, "qits-release-service"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	r := f.open(requests.Pending)
	rel := f.released(r, goFold(f, r), true)
	if out := f.publishUntil(r, rel); out.State != requests.PhaseFailed || !strings.Contains(out.Detail, "no record of what it staged") {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
}

// fakeImages answers every image build with state, and keeps what it was
// asked.
type fakeImages struct {
	state  checkout.ImageState
	err    error
	builds []checkout.ImageBuild
}

func (b *fakeImages) Build(_ context.Context, ib checkout.ImageBuild) (checkout.ImageState, error) {
	b.builds = append(b.builds, ib)
	return b.state, b.err
}

// An image goes to the build lease through the seam: it waits while it
// builds, fails with the build, and passes, announced, once built. With no
// builder it stays BLOCKED with the reason.
func TestImagesGoToTheBuildLease(t *testing.T) {
	f := newFixture(t)
	f.s.Releases = tagReads{gitGithost: f.gh}
	r := f.open(requests.Pending)
	f.repo.Commit(r.FoldBranch, ".config/qits/release.yml", "artifacts:\n  - { type: docker, name: qits/x }\n")
	sha := f.fold(r, requests.Released, nil)
	rel := f.released(r, sha, false)
	gitserver.Git(t, f.repo.Bare(), "tag", relVersion, sha)
	publishAs := func(state, detail string) requests.PublishOutcome {
		t.Helper()
		out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
		if err != nil || out.State != state || !strings.Contains(out.Detail, detail) {
			t.Fatalf("%+v %v, want %s %q", out, err, state, detail)
		}
		return out
	}
	publishAs(requests.PhaseBlocked, "image qits/x: an image is built by the platform's build lease")
	b := &fakeImages{state: checkout.ImageState{State: checkout.ImageBuilding, Detail: "lease 7"}}
	f.s.Builds = b
	publishAs(requests.PhasePending, "the image qits/x is building: lease 7")
	if got := b.builds[0]; got.Sha != sha || got.Repository != r.RepoID || got.Name != "qits/x" || got.Version != relVersion || got.RequestID != r.ID {
		t.Fatalf("%+v", got)
	}
	if got := b.builds[0].MemoryMB; got != checkout.DefaultImageBuildMB {
		t.Fatalf("an image of a plan that declares no build memory asks %d MB, want the default %d", got, checkout.DefaultImageBuildMB)
	}
	b.state = checkout.ImageState{State: checkout.ImageFailed, Detail: "RUN exited 1"}
	publishAs(requests.PhaseFailed, "the image qits/x failed: RUN exited 1")
	b.state = checkout.ImageState{State: checkout.ImageBuilt}
	out := publishAs(requests.PhasePassed, "Published the image(s) qits/x")
	if len(out.Published) != 1 || out.Published[0].Type != "docker" || out.Published[0].Version != relVersion {
		t.Fatalf("%+v", out.Published)
	}
	b.state = checkout.ImageState{State: checkout.ImageUnavailable, Detail: "no lease"}
	publishAs(requests.PhaseBlocked, "image qits/x: no lease")
	b.err = context.DeadlineExceeded
	if _, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err == nil {
		t.Fatal("a builder that did not answer passed")
	}
}

// qits-3886: a release image asks the memory its plan declares for its
// buildkit builds (a java-service's native "build image": NativeImageBuildMB,
// what release-steps.yml's memory: says, or an app's "export sourcemaps").
func TestAnImageAsksTheBuildMemoryItsPlanDeclares(t *testing.T) {
	parallel(t)
	for _, c := range []struct {
		name, yml, steps, image string
		want                    int
	}{
		{"java-service", "archetype: java-service\n", "", "qits/x", checkout.NativeImageBuildMB},
		{"declared", "archetype: go-service\n", "memory:\n  build/build image: 7000\n", "qits/x", 7000},
		// qits-4025: an app's source-map export builds the same Dockerfile.
		{"app", "archetype: app\n", "", "qits/x", dsl.SourcemapsMB},
		// qits-5522: the platform's Dockerfile only copies the finished app.
		{"app without a Dockerfile", "archetype: app\n", "", "qits/x", checkout.DefaultImageBuildMB},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.s.Releases = tagReads{gitGithost: f.gh}
			r := f.open(requests.Pending)
			yml := c.yml + "artifacts:\n  - { type: docker, name: " + c.image
			if c.name == "app" {
				yml += ", build: { dockerfile: docker/Dockerfile }"
			}
			yml += " }\n"
			if strings.HasPrefix(c.name, "app") {
				yml += "  - { type: docs, name: \"@sourcemaps/x\" }\n"
			}
			if c.name == "app" {
				f.repo.Commit(r.FoldBranch, "docker/Dockerfile", "FROM scratch\n")
			}
			f.repo.Commit(r.FoldBranch, ".config/qits/release.yml", yml)
			if c.steps != "" {
				f.repo.Commit(r.FoldBranch, ".config/qits/release-steps.yml", c.steps)
			}
			sha := f.fold(r, requests.Released, nil)
			rel := f.released(r, sha, false)
			gitserver.Git(t, f.repo.Bare(), "tag", relVersion, sha)
			b := &fakeImages{state: checkout.ImageState{State: checkout.ImageBuilding, Detail: "lease 7"}}
			f.s.Builds = b
			if _, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
				t.Fatal(err)
			}
			if len(b.builds) != 1 || b.builds[0].MemoryMB != c.want {
				t.Fatalf("%+v, want %d MB", b.builds, c.want)
			}
		})
	}
}

// qits-projects-daemon's agent image (qits-3756) is built from
// docker/Dockerfile.projects with DAEMON_IMAGE the daemon image of the same
// release, and only once that image is BUILT (pushed), whatever order
// release.yml declares the two in; its build: map names the daemon image.
func TestTheProjectAgentImageLayersTheDaemonImageBuiltBeforeIt(t *testing.T) {
	f := newFixture(t)
	f.s.Releases = tagReads{gitGithost: f.gh}
	r := f.open(requests.Pending)
	f.repo.Commit(r.FoldBranch, ".config/qits/release.yml", "artifacts:\n"+
		"  - { type: docker, name: qits/project-agent, build: { dockerfile: docker/Dockerfile.projects, args: { DAEMON_IMAGE: '${IMAGE:qits/projects-daemon}' } } }\n"+
		"  - { type: docker, name: qits/projects-daemon }\n")
	f.repo.Commit(r.FoldBranch, "docker/Dockerfile", "FROM scratch\n")
	sha := f.fold(r, requests.Released, map[string]string{"docker/Dockerfile.projects": "FROM scratch\n"})
	rel := f.released(r, sha, true)
	b := &fakeImages{state: checkout.ImageState{State: checkout.ImageBuilding, Detail: "lease 7"}}
	f.s.Builds = b
	out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
	if err != nil || out.State != requests.PhasePending || !strings.Contains(out.Detail, "the image qits/projects-daemon is building") {
		t.Fatalf("%+v %v", out, err)
	}
	if len(b.builds) != 1 || b.builds[0].Name != "qits/projects-daemon" {
		t.Fatalf("the agent image was asked for before its daemon image was built: %+v", b.builds)
	}
	b.builds = nil
	b.state = checkout.ImageState{State: checkout.ImageBuilt}
	out, err = f.s.Publish(f.ctx, r, rel, release.Plan{})
	if err != nil || out.State != requests.PhasePassed || len(out.Published) != 2 {
		t.Fatalf("%+v %v", out, err)
	}
	if len(b.builds) != 2 || b.builds[0].Name != "qits/projects-daemon" || b.builds[1].Name != "qits/project-agent" {
		t.Fatalf("%+v", b.builds)
	}
	daemon, agent := b.builds[0], b.builds[1]
	if daemon.Dockerfile != "Dockerfile" || daemon.DockerfileDir != "docker" || daemon.BuildArgs["DAEMON_IMAGE"] != "" {
		t.Fatalf("the daemon image is built as any other: %+v", daemon)
	}
	want := "registry.qits.example.org/qits/projects-daemon:" + relVersion
	if agent.DockerfileDir != "docker" || agent.Dockerfile != "Dockerfile.projects" || agent.Target != "" ||
		agent.BuildArgs["DAEMON_IMAGE"] != want || len(agent.BuildArgs) != 1 || agent.Version != relVersion {
		t.Fatalf("agent build %+v, want docker/Dockerfile.projects with DAEMON_IMAGE=%s", agent, want)
	}
}

// SystemImageBuilds checks out the release worktree first, starts a
// platform-owned IMAGE_BUILD lease with push=true and registry push auth,
// polls idempotently, ends the lease and revokes its push token on exit, and
// starts a fresh lease after Republish.
func TestSystemImageBuildsPushesAndAdoptsAndCleansUp(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.s.Releases = tagReads{gitGithost: f.gh}
	f.s.Builds = &checkout.SystemImageBuilds{
		System: f.sys, Credentials: f.creds, Platform: f.s.Platform,
		Image: f.s.ToolsImage, Pin: f.s.PinImage, Holdings: f.held,
	}
	r := f.open(requests.Pending)
	f.repo.Commit(r.FoldBranch, ".config/qits/release.yml", "artifacts:\n  - { type: docker, name: qits/x }\n")
	f.repo.Commit(r.FoldBranch, "docker/Dockerfile", "FROM scratch\n")
	sha := f.fold(r, requests.Released, nil)
	rel := f.released(r, sha, false)
	gitserver.Git(t, f.repo.Bare(), "tag", relVersion, sha)

	// Drive Publish until the release worktree is checked out and the
	// IMAGE_BUILD lease starts.
	var imgLease system.StepLease
	var imgLeaseID string
	f.until("IMAGE_BUILD lease starts", func() bool {
		out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
		if err != nil {
			t.Fatal(err)
		}
		if out.State != requests.PhasePending {
			t.Fatalf("unexpected publish state while waiting for IMAGE_BUILD: %+v", out)
		}
		for _, l := range f.sys.leaseList() {
			if l.ImageBuild != nil {
				imgLease = l
				break
			}
		}
		if imgLease.ImageBuild == nil {
			return false
		}
		f.sys.mu.Lock()
		for id, ls := range f.sys.leases {
			if ls.OwnerRef == imgLease.OwnerRef {
				imgLeaseID = id
				break
			}
		}
		f.sys.mu.Unlock()
		return imgLeaseID != ""
	})

	// Verify IMAGE_BUILD lease payload and push registry auth JSON.
	ib := imgLease.ImageBuild
	wantRef := "registry.qits.example.org/qits/x:" + relVersion
	// qits-3952: from the git host at the release commit, not the worktree.
	if !ib.Push || ib.Image != wantRef || ib.Worktree != "" || imgLease.Env[checkout.GitShaEnv] != sha ||
		ib.DockerfileDir != "docker" || ib.Dockerfile != "Dockerfile" {
		t.Fatalf("unexpected ImageBuild spec: %+v", ib)
	}
	if ib.BuildArgs["QITS_DOMAIN"] != "example.org" || ib.BuildArgs["GONOSUMDB"] != "qits.example.org" {
		t.Fatalf("unexpected BuildArgs: %+v", ib.BuildArgs)
	}
	// qits-3886: the lease reserves the build's memory, which qits-system
	// holds against the release memory and the target's shared builder.
	if imgLease.MemoryMB != checkout.DefaultImageBuildMB {
		t.Fatalf("the IMAGE_BUILD lease asks %d MB, want %d", imgLease.MemoryMB, checkout.DefaultImageBuildMB)
	}
	var authDoc struct {
		Auths map[string]struct {
			Auth string `json:"auth"`
		} `json:"auths"`
	}
	if err := json.Unmarshal([]byte(imgLease.Env["QITS_IMAGE_BUILD_REGISTRY_AUTH"]), &authDoc); err != nil {
		t.Fatalf("invalid QITS_IMAGE_BUILD_REGISTRY_AUTH: %v", err)
	}
	decoded, err := base64.StdEncoding.DecodeString(authDoc.Auths["registry.qits.example.org"].Auth)
	if err != nil || !strings.HasPrefix(string(decoded), "token:") {
		t.Fatalf("unexpected push auth: %q %v", string(decoded), err)
	}

	// Polling again while RUNNING adopts the existing lease without starting a second.
	f.sys.mu.Lock()
	f.sys.leases[imgLeaseID].State = system.Running
	f.sys.mu.Unlock()
	if out, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil || out.State != requests.PhasePending {
		t.Fatalf("expected pending while running: %+v %v", out, err)
	}
	imgCount := 0
	for _, l := range f.sys.leaseList() {
		if l.ImageBuild != nil {
			imgCount++
		}
	}
	if imgCount != 1 {
		t.Fatalf("started %d IMAGE_BUILD leases, want 1", imgCount)
	}

	// Simulate non-zero exit: Publish fails, lease ends, and push token is revoked.
	code1 := 1
	f.sys.mu.Lock()
	f.sys.leases[imgLeaseID].State = system.Exited
	f.sys.leases[imgLeaseID].ExitCode = &code1
	f.sys.logs[imgLeaseID] = "2026-12-11T09:00:00Z ERROR: Dockerfile RUN failed\n"
	f.sys.mu.Unlock()
	if out, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil || out.State != requests.PhaseFailed || !strings.Contains(out.Detail, "Dockerfile RUN failed") {
		t.Fatalf("expected failed publish with log tail: %+v %v", out, err)
	}
	if f.creds.liveCount() != 0 {
		t.Fatalf("push token leaked after failed image build: %d live", f.creds.liveCount())
	}

	// Republish bumps the worktree generation so a retry starts a fresh IMAGE_BUILD lease.
	if err := f.s.Republish(f.ctx, r.ID, relVersion); err != nil {
		t.Fatal(err)
	}
	var secondID string
	f.until("second IMAGE_BUILD lease starts", func() bool {
		out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
		if err != nil {
			t.Fatal(err)
		}
		if out.State != requests.PhasePending {
			t.Fatalf("unexpected state during republish: %+v", out)
		}
		f.sys.mu.Lock()
		for id, ls := range f.sys.leases {
			if ls.SlotType == "IMAGE_BUILD" && id != imgLeaseID {
				secondID = id
				break
			}
		}
		f.sys.mu.Unlock()
		return secondID != ""
	})
	code0 := 0
	f.sys.mu.Lock()
	f.sys.leases[secondID].State = system.Exited
	f.sys.leases[secondID].ExitCode = &code0
	f.sys.leases[secondID].Digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	f.sys.mu.Unlock()
	// qits-3884: the publish artifacts step runs only once the image is
	// built, so the phase passes after the passes that run it.
	out := f.publishUntil(r, rel)
	if out.State != requests.PhasePassed || len(out.Published) != 1 || out.Published[0].Type != "docker" || out.Published[0].Name != "qits/x" {
		t.Fatalf("expected passed publish with docker artifact: %+v\n%s", out, f.describe())
	}
	if f.creds.liveCount() != 0 {
		t.Fatalf("push token leaked after successful image build: %d live", f.creds.liveCount())
	}
	// Asking Publish again stays idempotent and starts no third lease.
	if again, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil || again.State != requests.PhasePassed {
		t.Fatalf("second Publish after success: %+v %v", again, err)
	}
}

// When release.yml declares both a docker image (handled by SystemImageBuilds)
// and a contract/package artifact, manifest() must still Bind tag digests so
// stage artifacts receives a valid manifest and ParseManifest accepts it.
func TestSystemImageBuildsBindsManifestWithDockerAndPacts(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.s.Releases = tagReads{gitGithost: f.gh}
	f.s.Builds = &checkout.SystemImageBuilds{
		System: f.sys, Credentials: f.creds, Platform: f.s.Platform,
		Image: f.s.ToolsImage, Pin: f.s.PinImage, Holdings: f.held,
	}
	r := f.open(requests.Pending)
	f.repo.Commit(r.FoldBranch, ".config/qits/release.yml",
		"artifacts:\n  - { type: docker, name: qits/x }\ncontracts:\n  application: qits-x\n  pacts:\n    qits-idp-service: { packages: [maven] }\n")
	f.repo.Commit(r.FoldBranch, "docker/Dockerfile", "FROM scratch\n")
	f.repo.Commit(r.FoldBranch, "pacts/qits-x_qits-idp-service.json", `{"consumer":{"name":"qits-x"},"provider":{"name":"qits-idp-service"},"interactions":[]}`)
	sha := f.fold(r, requests.Released, nil)
	rel := f.released(r, sha, false)
	gitserver.Git(t, f.repo.Bare(), "tag", relVersion, sha)

	var stageManifest, apkCode string
	f.until("stage artifacts lease receives bound manifest", func() bool {
		if _, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
			t.Fatal(err)
		}
		for _, l := range f.sys.leaseList() {
			if raw := l.Env[publish.EnvManifest]; raw != "" {
				stageManifest, apkCode = raw, l.Env[apkversion.Env]
				return true
			}
		}
		return false
	})
	// qits-4186: a release worktree's step is told the release's versionCode.
	if want, _ := apkversion.FromCalver(relVersion); apkCode != strconv.FormatInt(want, 10) {
		t.Fatalf("the release step is told %s=%q, want %d", apkversion.Env, apkCode, want)
	}
	m, err := publish.ParseManifest(stageManifest)
	if err != nil {
		t.Fatalf("ParseManifest failed on stage manifest: %v\nraw: %s", err, stageManifest)
	}
	if len(m.Artifacts) != 1 || m.Artifacts[0].ContractKind != publish.ContractKindPacts || len(m.Artifacts[0].Tag) != 1 {
		t.Fatalf("expected 1 bound pact artifact, got: %+v", m.Artifacts)
	}
}

type binaryRejectingGithost struct {
	*gitGithost
}

func (g binaryRejectingGithost) File(ctx context.Context, repoID, rev, path string) (string, error) {
	if strings.HasSuffix(path, ".bin") {
		return "", fmt.Errorf("githost: %s at %s is binary", path, rev)
	}
	return g.gitGithost.File(ctx, repoID, rev, path)
}

func (g binaryRejectingGithost) Raw(_ context.Context, repoID, rev, path string) ([]byte, error) {
	if err := g.fail(); err != nil {
		return nil, err
	}
	cmd := exec.Command("git", "-C", g.repo.Bare(), "show", rev+":"+path)
	cmd.Env = gitserver.Env(g.t)
	out, err := cmd.Output()
	if err != nil {
		return nil, githost.ErrNotFound
	}
	return out, nil
}

// Binding a Go module's manifest must read raw bytes so binary files inside
// the module (such as testdata/*.bin) do not trip githost's text-only File API.
func TestPublishManifestBindsBinaryFilesViaRaw(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.s.Githost = binaryRejectingGithost{gitGithost: f.gh}
	f.s.Releases = tagReads{gitGithost: f.gh}
	r := f.open(requests.Pending)
	f.repo.Commit(r.FoldBranch, ".config/qits/release.yml", goRelease)
	f.repo.Commit(r.FoldBranch, "golib/go.mod", "module qits.example.org/qits-x\n\ngo 1.27\n")
	binPayload := string([]byte{0x00, 0x01, 0x02, 0xff, 'o', 'k'})
	sha := f.fold(r, requests.Released, map[string]string{
		"golib/x.go":                "package x\n",
		"golib/testdata/client.bin": binPayload,
	})
	rel := f.released(r, sha, true)

	var stageManifest string
	f.until("stage artifacts lease receives bound manifest with binary file", func() bool {
		if _, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
			t.Fatal(err)
		}
		for _, l := range f.sys.leaseList() {
			if raw := l.Env[publish.EnvManifest]; raw != "" {
				stageManifest = raw
				return true
			}
		}
		return false
	})
	m, err := publish.ParseManifest(stageManifest)
	if err != nil {
		t.Fatalf("ParseManifest failed: %v", err)
	}
	wantSum := sha256.Sum256([]byte(binPayload))
	if got := m.Artifacts[0].Tag["testdata/client.bin"]; got != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("binary file digest = %q, want %x", got, wantSum)
	}
}

// qits-3934: an image-only release whose Dockerfile names an upstream runs
// the platform's stage and publish steps, and the publish step (the one
// holding the token) is told the image's SBOM, keyed by the image's name;
// the image is built before it (qits-3884).
func TestAnImageOnlyReleaseTellsThePublishStepItsSbom(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.s.Releases = tagReads{gitGithost: f.gh}
	f.s.Builds = &checkout.SystemImageBuilds{
		System: f.sys, Credentials: f.creds, Platform: f.s.Platform,
		Image: f.s.ToolsImage, Pin: f.s.PinImage, Holdings: f.held,
	}
	// The store is not reachable from a test: the shim stands in for the
	// publish step and answers its summary.
	f.sys.shim = t.TempDir()
	shim := "#!/bin/sh\nif [ \"$1\" = publish-artifacts ]; then\n" +
		"  test -n \"$QITS_TOKEN\" || exit 7\n" +
		"  echo \"$QITS_STEP_NONCE \"'qits-release-publish: {\"artifacts\":[]}'\n" +
		"  exit 0\nfi\nexec " + filepath.Join(binDir(t), "qits-release-service") + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(f.sys.shim, "qits-release-service"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	r := f.open(requests.Pending)
	f.repo.Commit(r.FoldBranch, ".config/qits/release.yml", "artifacts:\n  - { type: docker, name: qits/x }\n")
	f.repo.Commit(r.FoldBranch, "docker/Dockerfile", "FROM alpine:3.20\n")
	sha := f.fold(r, requests.Released, nil)
	rel := f.released(r, sha, true)
	// qits-3884: the image is built first, and the publish step runs once
	// it is BUILT.
	imageID := f.untilImageLease(r, rel, "")
	code0 := 0
	f.sys.set(imageID, system.Exited, &code0, false)
	var manifest string
	f.until("the publish step starts after the image is built", func() bool {
		if _, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
			t.Fatal(err)
		}
		for _, l := range f.sys.leaseList() {
			if strings.Contains(l.Env["QITS_RELEASE_STEP"], "publish-artifacts") {
				manifest = l.Env[publish.EnvManifest]
			}
		}
		return manifest != ""
	})
	m, err := publish.ParseManifest(manifest)
	if err != nil {
		t.Fatalf("the publish step was told no manifest: %v\n%s", err, f.describe())
	}
	if len(m.Artifacts) != 0 || len(m.Images) != 1 || m.Images[0].Name != "qits/x" ||
		!strings.Contains(string(m.Images[0].Sbom), `"purl":"pkg:docker/alpine@3.20"`) ||
		!strings.Contains(string(m.Images[0].Sbom), `"purl":"pkg:docker/qits/x@`+relVersion+`"`) {
		t.Fatalf("%+v %s", m, m.Images)
	}
}

// tagList answers the githost's tags as told.
type tagList struct {
	tagReads
	tags []githost.Tag
	err  error
}

func (g tagList) TagList(context.Context, string) ([]githost.Tag, error) { return g.tags, g.err }

// The publish step is told the repository's release tags as the githost
// lists them when it is asked for (qits-4831). While the list cannot be
// read, or lacks the release's own tag, the step waits: neither is taken
// for a tag that is gone, nor for one that stands.
func TestThePublishStepIsToldTheReleaseTags(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	reads := tagReads{gitGithost: f.gh}
	f.s.Releases = reads
	r := f.open(requests.Pending)
	sha := goFold(f, r)
	rel := f.released(r, sha, true)
	f.until("the stage step runs", func() bool {
		if _, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
			t.Fatal(err)
		}
		return f.publishManifest("stage-artifacts") != ""
	})
	if m, err := publish.ParseManifest(f.publishManifest("stage-artifacts")); err != nil || m.Tags != nil {
		t.Fatalf("the stage step is told %v %v", m.Tags, err)
	}
	// From here the passes alone drive the steps.
	for _, c := range []struct {
		says string
		list tagList
	}{
		{"connection refused", tagList{err: errors.New("connection refused")}},
		{"do not list " + relVersion, tagList{tags: []githost.Tag{{Name: "2026.1201.1"}}}},
	} {
		f.s.Releases = tagList{tagReads: reads, tags: c.list.tags, err: c.list.err}
		f.until("the publish step waits: "+c.says, func() bool {
			return strings.Contains(f.describe(), "Waiting for the githost to read what the step needs") && strings.Contains(f.describe(), c.says)
		})
		for range 3 {
			f.pass()
		}
		if f.publishManifest("publish-artifacts") != "" {
			t.Fatalf("the publish step ran without the tags%s", f.describe())
		}
	}
	f.s.Releases = tagList{tagReads: reads, tags: []githost.Tag{{Name: "2026.1201.1"}, {Name: "not-a-release"}, {Name: relVersion, CommitSha: sha}}}
	f.until("the publish step runs", func() bool { return f.publishManifest("publish-artifacts") != "" })
	m, err := publish.ParseManifest(f.publishManifest("publish-artifacts"))
	if err != nil || strings.Join(m.Tags, " ") != "2026.1201.1 "+relVersion {
		t.Fatalf("told %v %v", m.Tags, err)
	}
}

// publishManifest is the manifest the lease of the platform's step was
// told, "" when it has none yet.
func (f *fixture) publishManifest(step string) string {
	for _, l := range f.sys.leaseList() {
		if strings.Contains(l.Env["QITS_RELEASE_STEP"], step) {
			return l.Env[publish.EnvManifest]
		}
	}
	return ""
}

// A release's publish step is told what its earlier attempts left on
// record: a run of the same release worktree that exited 0, and the uploads
// a failed run's log tail records under its nonce. Another worktree's
// (another version's) runs are not this release's.
func TestEarlierPublishAttemptsOnRecord(t *testing.T) {
	f := newFixture(t)
	r := f.open(requests.Pending)
	sha := f.repo.Commit(r.FoldBranch, "f", "1\n")
	at := time.Now().UTC()
	tree := func(name string) store.ReleaseWorktree {
		w, err := f.q.InsertWorktree(f.ctx, store.InsertWorktreeParams{RequestID: r.ID, Kind: apigen.ReleaseWorktreeKindRelease.String(), Name: name, Path: "/workspace/" + name, Branch: r.FoldBranch, UpdatedAt: at})
		if err != nil {
			t.Fatal(err)
		}
		if w, err = f.q.MoveWorktree(f.ctx, store.MoveWorktreeParams{ID: w.ID, WantedSha: &sha, UpdatedAt: at}); err != nil {
			t.Fatal(err)
		}
		return w
	}
	pub := func(w store.ReleaseWorktree, state string, exit *int32, nonce, tail string) store.ReleaseStepRun {
		run, err := f.q.InsertStepRun(f.ctx, store.InsertStepRunParams{RequestID: r.ID, WorktreeID: w.ID, Generation: w.Generation, Position: 2,
			Phase: "publish", Step: "publish artifacts", Owner: "platform", Sha: sha, Digest: "d", State: state, CreatedAt: at})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.DB.Exec(f.ctx, "update release_step_run set exit_code = $1, nonce = nullif($2, ''), log_tail = nullif($3, '') where id = $4", exit, nonce, tail, run.ID); err != nil {
			t.Fatal(err)
		}
		return run
	}
	zero, one := int32(0), int32(1)
	nonce := strings.Repeat("ab", 16)
	digest := "sha256:" + strings.Repeat("5", 64)
	stored := `qits-release-stored: {"type":"daemon","name":"qits-demo-daemon","version":"` + relVersion + `","digest":"` + digest + `"}`

	rel, other := tree(relVersion), tree("2026.1201.999999")
	// Another version's completed publish is no record of this one's.
	pub(other, apigen.ReleaseStepStateSucceeded.String(), &zero, "", "")
	retry := pub(rel, apigen.ReleaseStepStateQueued.String(), nil, "", "")
	if e, err := checkout.EarlierPublishes(f.s, f.ctx, rel, retry); err != nil || !e.Empty() {
		t.Fatalf("a record where none is: %+v %v", e, err)
	}
	// A failed run's tail: only the line bound to its nonce counts.
	pub(rel, apigen.ReleaseStepStateFailed.String(), &one, nonce, "2026-12-13T23:45:30Z "+nonce+" "+stored+"\n"+strings.Replace(stored, digest, "sha256:"+strings.Repeat("6", 64), 1)+"\n")
	e, err := checkout.EarlierPublishes(f.s, f.ctx, rel, retry)
	if err != nil || e.Completed || len(e.Stored) != 1 || e.Stored[0].Digest != digest || e.Stored[0].Name != "qits-demo-daemon" {
		t.Fatalf("%+v %v", e, err)
	}
	// A run that exited 0 whose log went unread (the runner dropped) still
	// completed the publish.
	pub(rel, apigen.ReleaseStepStateFailed.String(), &zero, nonce, "")
	if e, err := checkout.EarlierPublishes(f.s, f.ctx, rel, retry); err != nil || !e.Completed || len(e.Stored) != 1 {
		t.Fatalf("%+v %v", e, err)
	}
}

// bootstrapShim stands a shim in for the step binary: the commands named
// in fail exit 1 as a release-tools binary that cannot speak the service's
// stage/publish protocol would; a publish step that does not fail answers
// its summary (the store is not reachable from a test); everything else
// runs the real binary.
func (f *fixture) bootstrapShim(t *testing.T, fail ...string) {
	t.Helper()
	f.sys.shim = t.TempDir()
	shim := "#!/bin/sh\n"
	for _, c := range fail {
		shim += "if [ \"$1\" = " + c + " ]; then echo 'stale release-tools: unknown protocol' >&2; exit 1; fi\n"
	}
	shim += "if [ \"$1\" = publish-artifacts ]; then\n" +
		"  test -n \"$QITS_TOKEN\" || exit 7\n" +
		"  echo \"$QITS_STEP_NONCE \"'qits-release-publish: {\"artifacts\":[]}'\n" +
		"  exit 0\nfi\nexec " + filepath.Join(binDir(t), "qits-release-service") + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(f.sys.shim, "qits-release-service"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
}

// bootstrapRelease releases a qits-build-images-oci-shaped tag:
// docker artifacts only, release-tools among them, each Dockerfile where
// the image build reads it. It drives the publish phase until it settles,
// letting every image build that starts succeed, whichever order the
// images and the stage and publish steps run in. It answers the manifest
// the publish step was told ("" when it never started), the phase's last
// outcome and the images whose build ran, by name.
func (f *fixture) bootstrapRelease(t *testing.T) (store.ReleaseRequest, string, requests.PublishOutcome, map[string]bool) {
	t.Helper()
	f.sys.run = true
	f.s.Releases = tagReads{gitGithost: f.gh}
	f.s.Builds = &checkout.SystemImageBuilds{
		System: f.sys, Credentials: f.creds, Platform: f.s.Platform,
		Image: f.s.ToolsImage, Pin: f.s.PinImage, Holdings: f.held,
	}
	r := f.open(requests.Pending)
	f.repo.Commit(r.FoldBranch, ".config/qits/release.yml", "artifacts:\n"+
		"  - { type: docker, name: qits/build-images/ci-slot, build: { dockerfile: ci-slot/Dockerfile, target: ci-slot, latest: true } }\n"+
		"  - { type: docker, name: qits/build-images/release-tools, build: { dockerfile: release-tools.Dockerfile, latest: true, args: { CI_SLOT_IMAGE: '${IMAGE:qits/build-images/ci-slot}' } } }\n")
	f.repo.Commit(r.FoldBranch, "ci-slot/Dockerfile", "FROM debian:12\n")
	f.repo.Commit(r.FoldBranch, "release-tools.Dockerfile", "ARG CI_SLOT_IMAGE\nFROM alpine:3.20 AS qits-release\nFROM ${CI_SLOT_IMAGE}\n")
	sha := f.fold(r, requests.Released, nil)
	rel := f.released(r, sha, true)
	var manifest string
	var out requests.PublishOutcome
	built := map[string]bool{}
	code0 := 0
	f.until("the publish phase settles", func() bool {
		var err error
		if out, err = f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
			t.Fatal(err)
		}
		for _, l := range f.sys.leaseList() {
			if strings.Contains(l.Env["QITS_RELEASE_STEP"], "publish-artifacts") {
				manifest = l.Env[publish.EnvManifest]
			}
		}
		// Every image build that started succeeds.
		f.sys.mu.Lock()
		for i, l := range f.sys.started {
			if l.ImageBuild == nil {
				continue
			}
			for _, name := range []string{"qits/build-images/ci-slot", "qits/build-images/release-tools"} {
				if strings.Contains(l.ImageBuild.Image, "/"+name+":") {
					built[name] = true
				}
			}
			if lease := f.sys.leases[f.sys.order[i]]; lease.State != system.Exited {
				lease.State, lease.ExitCode = system.Exited, &code0
			}
		}
		f.sys.mu.Unlock()
		return out.State != requests.PhasePending
	})
	return r, manifest, out, built
}

// assertImagesBuilt checks that the phase passed with both images built.
func (f *fixture) assertImagesBuilt(out requests.PublishOutcome, built map[string]bool) {
	f.t.Helper()
	if out.State != requests.PhasePassed || !built["qits/build-images/ci-slot"] || !built["qits/build-images/release-tools"] {
		f.t.Fatalf("%+v, images built %v\n%s", out, built, f.describe())
	}
}

// qits-3941: a qits-build-images-oci release (docker artifacts only,
// release-tools among them) runs its stage and publish steps, and the
// publish step is told an SBOM for each image it builds; the images are
// built and the phase passes.
func TestABootstrapReleaseSubmitsAnSbomForEachImage(t *testing.T) {
	f := newFixtureOf(t, checkout.BootstrapRepository)
	f.bootstrapShim(t)
	r, manifest, out, built := f.bootstrapRelease(t)
	f.assertImagesBuilt(out, built)
	for _, step := range []string{dsl.StageArtifactsStep, dsl.PublishArtifactsStep} {
		if st := f.stateOf(r.ID, apigen.ReleaseWorktreeKindRelease.String(), step); st != apigen.ReleaseStepStateSucceeded.String() {
			t.Fatalf("%s is %s, want it run\n%s", step, st, f.describe())
		}
	}
	m, err := publish.ParseManifest(manifest)
	if err != nil {
		t.Fatalf("the publish step was told no manifest: %v\n%s", err, f.describe())
	}
	sboms := map[string]string{}
	for _, img := range m.Images {
		sboms[img.Name] = string(img.Sbom)
	}
	if len(m.Artifacts) != 0 || len(m.Images) != 2 || len(sboms) != 2 ||
		!strings.Contains(sboms["qits/build-images/ci-slot"], `"purl":"pkg:docker/debian@12"`) ||
		!strings.Contains(sboms["qits/build-images/release-tools"], `"purl":"pkg:docker/qits/build-images/release-tools@`+relVersion+`"`) {
		t.Fatalf("%+v %v", m, sboms)
	}
}

// qits-3941, the deadlock 025808b closed: a qits-build-images-oci release
// whose release-tools cannot run the stage step (a stale binary) skips the
// stage and publish steps instead of failing, and builds its images, so
// the release-tools that can is built.
func TestABootstrapReleaseWhoseStageFailsStillBuildsItsImages(t *testing.T) {
	f := newFixtureOf(t, checkout.BootstrapRepository)
	f.bootstrapShim(t, "stage-artifacts")
	r, _, out, built := f.bootstrapRelease(t)
	f.assertImagesBuilt(out, built)
	if st := f.step(r.ID, apigen.ReleaseWorktreeKindRelease.String(), dsl.StageArtifactsStep); st.State.String() != apigen.ReleaseStepStateSkipped.String() || !strings.HasPrefix(detail(st.Detail), checkout.BootstrapSkipNote) {
		t.Fatalf("stage-artifacts is %s (%s), want skipped softly\n%s", st.State, detail(st.Detail), f.describe())
	}
	if st := f.stateOf(r.ID, apigen.ReleaseWorktreeKindRelease.String(), dsl.PublishArtifactsStep); st != apigen.ReleaseStepStateSkipped.String() {
		t.Fatalf("publish-artifacts is %s, want skipped\n%s", st, f.describe())
	}
}

// The same when it is the publish step the stale binary cannot run,
// whether it runs before the images or waits for them (qits-3884).
func TestABootstrapReleaseWhosePublishFailsStillBuildsItsImages(t *testing.T) {
	f := newFixtureOf(t, checkout.BootstrapRepository)
	f.bootstrapShim(t, "publish-artifacts")
	r, _, out, built := f.bootstrapRelease(t)
	f.assertImagesBuilt(out, built)
	if st := f.stateOf(r.ID, apigen.ReleaseWorktreeKindRelease.String(), dsl.StageArtifactsStep); st != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("stage-artifacts is %s\n%s", st, f.describe())
	}
	if st := f.step(r.ID, apigen.ReleaseWorktreeKindRelease.String(), dsl.PublishArtifactsStep); st.State.String() != apigen.ReleaseStepStateSkipped.String() || !strings.HasPrefix(detail(st.Detail), checkout.BootstrapSkipNote) {
		t.Fatalf("publish-artifacts is %s (%s), want skipped softly\n%s", st.State, detail(st.Detail), f.describe())
	}
}

// Only the bootstrap repository: any other repository's image-only release
// whose publish step fails fails its publish phase, whatever its images did.
func TestAnotherRepositorysFailedPublishStillFailsTheRelease(t *testing.T) {
	f := newFixture(t)
	f.bootstrapShim(t, "publish-artifacts")
	r, _, out, _ := f.bootstrapRelease(t)
	if out.State != requests.PhaseFailed || !strings.Contains(out.Detail, "publish artifacts failed") {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
	if st := f.stateOf(r.ID, apigen.ReleaseWorktreeKindRelease.String(), dsl.PublishArtifactsStep); st != apigen.ReleaseStepStateFailed.String() {
		t.Fatalf("publish-artifacts is %s\n%s", st, f.describe())
	}
}

// Nor is another repository's failed stage step skipped: the phase fails.
func TestAnotherRepositorysFailedStageStillFailsTheRelease(t *testing.T) {
	f := newFixture(t)
	f.bootstrapShim(t, "stage-artifacts")
	r, _, out, _ := f.bootstrapRelease(t)
	if out.State != requests.PhaseFailed {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
	if st := f.stateOf(r.ID, apigen.ReleaseWorktreeKindRelease.String(), dsl.StageArtifactsStep); st != apigen.ReleaseStepStateFailed.String() {
		t.Fatalf("stage-artifacts is %s\n%s", st, f.describe())
	}
}

// The manifest names the request's project by its slug (qits-5116), which a
// docs site is published under, and none where the request holds none: never
// the project's id.
func TestTheManifestNamesTheProjectOfTheRequest(t *testing.T) {
	f := newFixture(t)
	f.s.Releases = tagReads{gitGithost: f.gh}
	r := f.open(requests.Pending)
	sha := f.fold(r, requests.Released, nil)
	rel := f.released(r, sha, true)

	blank := " "
	for _, c := range []struct {
		name string
		slug *string
		want string
	}{
		{"the request's slug", r.ProjectSlug, "qits"},
		{"no slug", nil, ""},
		{"a blank slug", &blank, ""},
	} {
		r.ProjectSlug = c.slug
		m, _, _, err := checkout.Manifest(f.s, f.ctx, r, rel)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if m.ProjectSlug != c.want {
			t.Errorf("%s: the manifest names the project %q, want %q", c.name, m.ProjectSlug, c.want)
		}
	}
}

// A daemon whose release.yml declares sbom: .sbom/sbom.json, and whose
// publish failed at staging because the SBOM export wrote out/sbom.json
// (qword-rr-8, qprod-rr-8: qits-3879), publishes on a PUBLISH rerun: the
// rerun moves the release worktree, so its steps are planned anew from
// the tag's release.yml by the running service, and the export writes
// into the declared directory, where staging reads it.
func TestADaemonSbomPublishFailurePublishesOnARerun(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.s.Releases = tagReads{gitGithost: f.gh}
	f.s.Builds = &checkout.SystemImageBuilds{
		System: f.sys, Credentials: f.creds, Platform: f.s.Platform,
		Image: f.s.ToolsImage, Pin: f.s.PinImage, Holdings: f.held,
	}
	f.sys.shim = t.TempDir()
	shim := "#!/bin/sh\nif [ \"$1\" = publish-artifacts ]; then\n" +
		"  test -n \"$QITS_TOKEN\" || exit 7\n" +
		"  d=\"$QITS_WORKTREE/../../state/release/" + relVersion + "\"; ls \"$d\"/*.bin \"$d\"/*.sbom.json >/dev/null || exit 8\n" +
		"  echo \"$QITS_STEP_NONCE \"'qits-release-publish: {\"artifacts\":[{\"id\":\"a1\",\"type\":\"daemon\",\"name\":\"qits-x-daemon\",\"version\":\"" + relVersion + "\",\"outcome\":\"published\"}]}'\n" +
		"  exit 0\nfi\nexec " + filepath.Join(binDir(t), "qits-release-service") + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(f.sys.shim, "qits-release-service"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	r := f.open(requests.Pending)
	f.repo.Commit(r.FoldBranch, ".config/qits/release.yml", "artifacts:\n  - { type: docker, name: qits/x, sbom: .sbom/sbom.json }\n  - { type: daemon, name: qits-x-daemon, sbom: .sbom/sbom.json }\n")
	f.repo.Commit(r.FoldBranch, "docker/Dockerfile", "FROM scratch\n")
	rel := f.released(r, f.fold(r, requests.Released, nil), true)

	// The fake runner ends each export lease as buildkit would, writing
	// into its output directory; sbomDir, when set, stands in for the
	// fixed out/ the SBOM export wrote before qits-3879.
	done := map[string]bool{}
	var sbomDirs []string
	export := func(sbomDir string) func() bool {
		return func() bool {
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
				if ib.Push {
					l.Digest = "sha256:" + strings.Repeat("0", 64)
					continue
				}
				dir, file, body := ib.OutputDir, "qits-x-daemon", "\x7fELF"
				if ib.Target == "sbom" {
					sbomDirs = append(sbomDirs, ib.OutputDir)
					file, body = "sbom.json", `{"bomFormat":"CycloneDX","specVersion":"1.6"}`
					if sbomDir != "" {
						dir = sbomDir
					}
				}
				target := filepath.Join(f.sys.volume, ib.Worktree, dir)
				if err := os.MkdirAll(target, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(target, file), []byte(body), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			f.sys.mu.Unlock()
			return out.State != requests.PhasePending
		}
	}

	// As released before the fix: the SBOM lands in out/, staging fails.
	f.until("the publish phase fails at staging", export("out"))
	if out, _ := f.s.Publish(f.ctx, r, rel, release.Plan{}); out.State != requests.PhaseFailed || !strings.Contains(out.Detail, "the release directory has no .sbom/sbom.json") {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
	_ = os.RemoveAll(filepath.Join(f.sys.volume, "rel", relVersion, "out", "sbom.json"))

	// The PUBLISH rerun: every step runs again, the export into .sbom.
	if err := f.s.Republish(f.ctx, r.ID, relVersion); err != nil {
		t.Fatal(err)
	}
	f.until("the rerun's publish phase ends", export(""))
	out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
	if err != nil || out.State != requests.PhasePassed || len(out.Published) != 2 || out.Published[0].Type != "daemon" || out.Published[0].Name != "qits-x-daemon" || out.Published[1].Name != "qits/x" {
		t.Fatalf("%+v %v\n%s", out, err, f.describe())
	}
	if len(sbomDirs) != 2 || sbomDirs[0] != ".sbom" || sbomDirs[1] != ".sbom" {
		t.Fatalf("the SBOM exports wrote into %v, want .sbom both times", sbomDirs)
	}
}

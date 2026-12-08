package checkout_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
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
	w := f.worktree(r.ID, checkout.KindRelease)
	if w.Path != "/workspace/rel/"+relVersion {
		t.Fatalf("%+v", w)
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
// store that is not reachable is such a failure.
func TestAPublishStepThatFails(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.s.Releases = tagReads{gitGithost: f.gh}
	r := f.open(requests.Pending)
	rel := f.released(r, goFold(f, r), true)
	out := f.publishUntil(r, rel)
	if out.State != requests.PhaseFailed || !strings.Contains(out.Detail, "publish/publish artifacts failed") {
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
	if err != nil || out.State != requests.PhaseBlocked || !strings.Contains(out.Detail, "step build image: an image is built") || len(f.sys.leaseList()) != 0 {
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

package dsl

import (
	"os"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// shallowStore is a volume as the release commit step leaves it where it met
// an empty store and no node mirror (qits-5087): the release commit and what
// the githost sent for a depth of 2. main has moved on since the fold, and
// holds a MiB below it that the fold holds no more.
func shallowStore(t *testing.T) (v *volume, srv *gitserver.Server, repo *gitserver.Repo, release string) {
	t.Helper()
	srv = gitserver.New(t)
	repo = srv.Repo(t, "qits", "qits-x")
	big(t, repo, "main", "blob")
	repo.Remove("main", "blob")
	repo.Commit("main", "migrations/V1__a.sql", "select 1;\n")
	for _, n := range []string{"1", "2", "3"} {
		repo.Commit(fold, "f", n+"\n")
	}
	repo.Commit("main", "other", "of another release\n")
	release = repo.Commit(fold, "version", "1\n")

	v = newVolume(t, srv)
	v.git("", "init", "--quiet", "--bare", "--template=", v.root+"/git")
	v.git("/workspace/git", "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--depth=2", "file://"+repo.Bare(),
		"+refs/heads/"+fold+":refs/qits/release/fold")
	v.git("/workspace/git", "update-ref", "refs/heads/"+fold, release)
	return v, srv, repo, release
}

func (v *volume) releaseCheckout(url, sha string) (string, int) {
	v.t.Helper()
	return v.run(platformFileStep(Checkout, "checkout", "checkout.sh", checkoutTimeout), map[string]string{
		"QITS_CI_REPOSITORY_URL": url, "QITS_CI_BRANCH": fold, "QITS_CI_SHA": sha, "QITS_WORKTREE": "/workspace/rel/2026.1224.1",
		"QITS_VERSION": "2026.1224.1", "QITS_CI_PROJECT_ID": borrowProject, "QITS_CI_REPO_NAME": "qits-x"})
}

// The release's checkout works on the shallow store and downloads no
// history: main comes as its files alone. The migration check and the clone
// the SBOM steps make work there. The next checkout of another worktree
// completes the store, so a fold's steps see the whole history as ever.
func TestAReleaseWorksOnAShallowStore(t *testing.T) {
	t.Parallel()
	v, srv, repo, release := shallowStore(t)
	if err := os.WriteFile(v.root+"/git/shallow.lock", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	n := len(srv.Served())
	if out, code := v.releaseCheckout(repo.URL, release); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if got := bytesSince(srv, n); got > 100<<10 {
		t.Fatalf("the release's checkout downloaded %d bytes, the history", got)
	}
	if got := v.git("/workspace/rel/2026.1224.1", "rev-parse", "HEAD"); got != release {
		t.Fatalf("at %s", got)
	}
	if got := v.git("/workspace/git", "rev-parse", "refs/qits/migration-check-main"); got != repo.Head("main") {
		t.Fatalf("main is at %s", got)
	}
	in := map[string]string{"QITS_CI_REPOSITORY_URL": repo.URL, "QITS_WORKTREE": "/workspace/rel/2026.1224.1", "QITS_VERSION": "2026.1224.1"}
	if out, code := v.run(platformFileStep(Checkout, "check migration versions", "migration-versions.sh", checkTimeout), in); code != 0 ||
		!strings.Contains(out, "1 lineages") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	clone := t.TempDir() + "/tree"
	v.git("", "clone", "--quiet", "--no-tags", "--depth", "1", "file://"+v.root+"/rel/2026.1224.1", clone)
	if got := v.git(clone, "rev-parse", "HEAD"); got != release {
		t.Fatalf("the clone is at %s", got)
	}

	sha := repo.Commit(fold, "f", "a new fold\n")
	if out, code := v.checkout(repo.URL, fold, sha, "/workspace/fold"); code != 0 || !strings.Contains(out, "fetching the history too") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if v.git("/workspace/fold", "rev-list", "HEAD") != gitserver.Git(t, repo.Bare(), "rev-list", sha) {
		t.Fatal("the fold's history is not whole")
	}
	v.git("/workspace/git", "fsck", "--connectivity-only")
	v.noToken()
}

// A checkout that sees the node mirror borrows it for a shallow store too:
// for the release, and for the fold that completes the history.
func TestAShallowStoreBorrowsTheNodeMirror(t *testing.T) {
	t.Parallel()
	v, srv, repo, release := shallowStore(t)
	v.borrowing(newNodeGit(t, repo))
	n := len(srv.Served())
	if out, code := v.releaseCheckout(repo.URL, release); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	sha := repo.Commit(fold, "f", "a new fold\n")
	if out, code := v.checkoutOf(repo.URL, fold, sha, "/workspace/fold"); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if v.git("/workspace/fold", "rev-list", "HEAD") != gitserver.Git(t, repo.Bare(), "rev-list", sha) {
		t.Fatal("the fold's history is not whole")
	}
	t.Logf("the githost sent %d bytes", bytesSince(srv, n))

	// Where a store borrowed before it was cut, and the mirror is gone, both
	// are fetched: the borrowed objects and the history.
	v, _, repo, _ = shallowStore(t)
	write(t, v.root+"/git/objects/info/alternates", NodeGitObjects(borrowProject, "qits-x")+"\n", 0o644)
	if out, code := v.checkoutOf(repo.URL, fold, repo.Head(fold), "/workspace/fold"); code != 0 || !strings.Contains(out, "fetches what it borrowed") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if v.git("/workspace/fold", "rev-list", "HEAD") != gitserver.Git(t, repo.Bare(), "rev-list", fold) {
		t.Fatal("the fold's history is not whole")
	}
	v.git("/workspace/git", "fsck", "--connectivity-only")
}

package checkout_test

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// imageLeaseOf publishes until the release's first image lease starts, and
// answers it with the release commit.
func imageLeaseOf(t *testing.T, f *fixture, files map[string]string) (store.ReleaseRequest, system.StepLease, string) {
	t.Helper()
	f.sys.run = true
	f.s.Releases = tagReads{gitGithost: f.gh}
	f.s.Builds = f.storedBuilds()
	r := f.open(requests.Pending)
	f.repo.Commit(r.FoldBranch, ".config/qits/release.yml", "artifacts:\n  - { type: docker, name: qits/a }\n")
	f.repo.Commit(r.FoldBranch, "docker/Dockerfile", "FROM scratch\n")
	for path, content := range files {
		f.repo.Commit(r.FoldBranch, path, content)
	}
	sha := f.fold(r, requests.Released, nil)
	rel := f.released(r, sha, false)
	gitserver.Git(t, f.repo.Bare(), "tag", relVersion, sha)
	f.until("the image's lease starts", func() bool {
		if _, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
			t.Fatal(err)
		}
		return len(f.imageLeases()) > 0
	})
	return r, f.imageLeases()[0], sha
}

// qits-3952: a release's image builds from the git host at the release
// commit. The lease names the repository, so qits-system does not pin it to
// the request's volume; it names no worktree. The address, the commit and
// the lease's own token are in its spec, beside the registry auth. All the
// rest is what a worktree build had: context, Dockerfile, args, cache, push.
func TestAReleaseImageBuildsFromGitAtTheReleaseCommit(t *testing.T) {
	f := newFixture(t)
	r, l, sha := imageLeaseOf(t, f, nil)
	wantURL, err := f.s.Platform.RepositoryURL(*r.ProjectSlug, *r.RepoName)
	if err != nil {
		t.Fatal(err)
	}
	ib := l.ImageBuild
	if l.Repository != *r.RepoName || l.ProjectID != r.ProjectID || ib.Worktree != "" || ib.Context != "." ||
		ib.DockerfileDir != "docker" || ib.Dockerfile != "Dockerfile" || !ib.Push ||
		!strings.HasSuffix(ib.Image, "/qits/a:"+relVersion) || !ib.CacheInline || ib.BuildArgs["QITS_DOMAIN"] == "" {
		t.Fatalf("%+v\n%+v", l, ib)
	}
	if l.WorkKey != "" {
		t.Fatalf("a from-git lease carries no work key, or qits-system pins it to the volume: %+v", l)
	}
	if l.Env[checkout.GitURLEnv] != wantURL || l.Env[checkout.GitShaEnv] != sha || l.Env[checkout.GitTokenEnv] == "" {
		t.Fatalf("git context %q %q, want %q %q", l.Env[checkout.GitURLEnv], l.Env[checkout.GitShaEnv], wantURL, sha)
	}
	if l.Env["QITS_IMAGE_BUILD_REGISTRY_AUTH"] == "" {
		t.Fatalf("no registry auth: %+v", l.Env)
	}
}

// A commit with submodules builds from the worktree: the submodules, and
// what the release's steps built in them, are only there.
func TestAReleaseWithSubmodulesStillBuildsItsImageFromTheWorktree(t *testing.T) {
	f := newFixture(t)
	_, l, _ := imageLeaseOf(t, f, map[string]string{".gitmodules": "[submodule \"webui\"]\n\tpath = webui\n\turl = ../webui.git\n"})
	if l.Repository != "" || l.ImageBuild.Worktree != "rel/"+relVersion || l.Env[checkout.GitShaEnv] != "" {
		t.Fatalf("%+v\n%+v", l, l.ImageBuild)
	}
}

// A qits-system from before qits-3952 refuses a repository on an image
// build. The build then starts from the worktree, as it did before.
func TestAQitsSystemThatRefusesGitBuildsGetsTheWorktreeBuild(t *testing.T) {
	f := newFixture(t)
	f.sys.refuseGit = true
	_, l, _ := imageLeaseOf(t, f, nil)
	if l.Repository != "" || l.ImageBuild.Worktree != "rel/"+relVersion ||
		l.Env[checkout.GitURLEnv] != "" || l.Env[checkout.GitShaEnv] != "" || l.Env[checkout.GitTokenEnv] != "" {
		t.Fatalf("%+v\n%+v", l, l.ImageBuild)
	}
	if l.Env["QITS_IMAGE_BUILD_REGISTRY_AUTH"] == "" {
		t.Fatalf("no registry auth: %+v", l.Env)
	}
	if !strings.HasPrefix(l.WorkKey, "rel-") {
		t.Fatalf("the worktree build needs the request's volume, got work key %q: %+v", l.WorkKey, l)
	}
}

// An export writes into the worktree, so it never builds from git; a check
// and the push do.
func TestAnExportBuildsFromTheWorktreeAndACheckFromGit(t *testing.T) {
	f := newFixture(t)
	r := f.open(requests.Pending)
	b := f.imageBuild(r, "qits/x")
	b.Sha, b.GitURL, b.RepoName = strings.Repeat("a", 40), "https://githost.example.org/git/p/x", "x"
	check := b
	check.Check, check.Target = "check", "check"
	export := b
	export.Target, export.OutputDir = "sbom", "out"
	f.build(f.storedBuilds(), check, checkout.ImageBuilding)
	f.build(f.storedBuilds(), export, checkout.ImageBuilding)
	ls := f.imageLeases()
	if len(ls) != 2 {
		t.Fatalf("%d leases", len(ls))
	}
	if ls[0].Repository != "x" || ls[0].ImageBuild.Worktree != "" || ls[0].Env[checkout.GitShaEnv] != b.Sha || ls[0].WorkKey != "" {
		t.Fatalf("check: %+v %+v", ls[0], ls[0].ImageBuild)
	}
	if ls[1].Repository != "" || ls[1].ImageBuild.Worktree != b.Worktree || ls[1].Env[checkout.GitShaEnv] != "" || ls[1].WorkKey != b.WorkKey {
		t.Fatalf("export: %+v %+v", ls[1], ls[1].ImageBuild)
	}
}

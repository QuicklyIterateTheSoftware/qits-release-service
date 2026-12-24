package checkout_test

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// renamed renames the fixture's repository on the githost and stores it, as
// requests.Service does when it hears of it.
func (f *fixture) renamed(name string) {
	f.t.Helper()
	f.repo.Rename(name)
	if _, err := f.q.RenameRequests(f.ctx, store.RenameRequestsParams{RepoID: "repo-1", Name: name}); err != nil {
		f.t.Fatal(err)
	}
}

// A rename while a build runs (qits-5157) neither ends nor restarts it, and
// it turns green. Its events have the new name from then on.
func TestARenameLeavesARunningBuildAlone(t *testing.T) {
	f := newFixture(t)
	r, sha := f.building()
	build := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	f.sys.set(*build.LeaseID, system.Running, nil, false)
	f.pass()
	f.renamed("qits-y")
	leases := len(f.sys.leaseList())
	f.pass()
	f.pass()
	if s := f.run(build); s.State != apigen.ReleaseStepStateRunning.String() || s.Attempt != 1 || *s.LeaseID != *build.LeaseID || len(f.sys.leaseList()) != leases {
		t.Fatalf("the build after the rename: %+v, %d leases more", s, len(f.sys.leaseList())-leases)
	}
	f.built(r.ID)
	if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictGreen {
		t.Fatalf("%+v", v)
	}
	f.bus.mu.Lock()
	defer f.bus.mu.Unlock()
	last := ""
	for _, e := range f.bus.events {
		if c, ok := e.Payload.(events.StepChanged); ok {
			last = c.RepoName
		}
	}
	if last != "qits-y" {
		t.Fatalf("the last step event says %q", last)
	}
}

// The steps after a rename fetch by the new name into the store and the
// worktrees made under the old one: nothing on the volume keeps the address.
// The steps run for real, and the old address is gone.
func TestAPushAfterARenameIsCheckedOutByTheNewName(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.repo.Commit("ticket/qits-1", "a.go", "package a\n")
	r := f.open(requests.Pending, "ticket/qits-1")
	f.fold(r, requests.Folded, map[string]string{"a.go": "package a\n"})
	f.until("the first checkout is ready", f.all(r.ID, checkout.Ready))
	before := len(f.sys.leaseList())

	f.renamed("qits-y")
	f.repo.Commit("ticket/qits-1", "a.go", "package a // 2\n")
	f.fold(f.request(r.ID), requests.Folded, map[string]string{"a.go": "package a // 2\n"})
	f.until("the second checkout is ready", func() bool {
		return f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()).Generation == 2 && f.all(r.ID, checkout.Ready)()
	})
	later := f.sys.leaseList()[before:]
	if len(later) == 0 {
		t.Fatal("no step ran after the rename")
	}
	for _, l := range later {
		if l.Repository != "qits-y" || l.Env["QITS_CI_REPO_NAME"] != "qits-y" || !strings.HasSuffix(l.Env["QITS_CI_REPOSITORY_URL"], "/git/qits/qits-y") {
			t.Fatalf("a step after the rename is told %s %s %s", l.Repository, l.Env["QITS_CI_REPO_NAME"], l.Env["QITS_CI_REPOSITORY_URL"])
		}
	}
}

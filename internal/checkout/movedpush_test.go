package checkout_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// pushing is a release at nodes-control whose image the preparer of target-1 pushes.
type pushing struct {
	*fixture
	n   *atNodesControl
	r   store.ReleaseRequest
	rel store.ReleaseRelease
}

func newPushing(t *testing.T) *pushing {
	t.Helper()
	p := &pushing{fixture: newFixture(t)}
	p.r, p.rel = imageAndPackageRelease(t, p.fixture)
	p.n = p.useNodes(20000)
	dir := fakeBuilder(t, p.n.boxes, false, 0)
	p.runner()
	hold := filepath.Join(dir, "push-hold")
	write(t, hold, "")
	t.Cleanup(func() { _ = os.Remove(hold) })
	p.n.until("the preparer pushes the image", func() bool {
		if _, err := p.s.Publish(p.ctx, p.r, p.rel, release.Plan{}); err != nil {
			t.Fatal(err)
		}
		return len(builds(t, dir, "push-started")) == 1
	})
	return p
}

// runner has the steps and images of p.s run at nodes-control, by way of p.broken.
func (p *pushing) runner() {
	p.broken = &brokenTarget{Target: p.n, fail: map[string]int{}}
	p.s.UsePipeline(p.n.home.Places(), p.broken, 2)
	p.s.Releases, p.s.Builds = tagReads{gitGithost: p.gh}, ownBuilds(p.fixture)
}

// build is the stored image build from before the move.
func (p *pushing) build() store.ReleaseImageBuild {
	p.t.Helper()
	b, err := p.q.GetImageBuild(p.ctx, checkout.ImageBuildOwnerRef(checkout.ImageBuild{RequestID: p.r.ID, Version: p.rel.Version, Generation: 1, Name: "qits/x"}))
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		p.t.Fatal(err)
	}
	return b
}

// state is what the preparer of target-1 says of command ref.
func (p *pushing) state(ref string) string {
	p.t.Helper()
	st, err := p.n.State(p.ctx, "preparer-target-1", ref)
	if err != nil {
		p.t.Fatal(err)
	}
	return st.State
}

// A new process ends the push of a request that moved, in the preparer it runs in, though the
// request's volume names another node or none by now (qits-5444).
func TestThePushOfARequestThatMovedIsEndedAfterARestart(t *testing.T) {
	p := newPushing(t)
	ref, token := *p.build().LeaseID, *p.build().CredentialID
	if st := p.state(ref); st != target.ExecRunning {
		t.Fatalf("the push is %s before the move", st)
	}
	if err := checkout.MoveAnew(p.s, p.ctx, p.r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.s.DB.Exec(p.ctx, "update release_volume set target_id = null where request_id = $1", p.r.ID); err != nil {
		t.Fatal(err)
	}
	p.restart()
	p.runner()
	p.pass()
	if st := p.state(ref); st != target.ExecCancelled {
		t.Fatalf("the push is %s", st)
	}
	if b := p.build(); b.State != checkout.ImageFailed {
		t.Fatalf("%+v", b)
	}
	live, _ := p.creds.List(p.ctx)
	for _, l := range live {
		if l.TokenID == token {
			t.Fatal("the push's token is live")
		}
	}
}

// A push that cannot be ended yet keeps its build, and the next pass ends it.
func TestAMovedPushThatCannotBeEndedIsEndedLater(t *testing.T) {
	p := newPushing(t)
	ref := *p.build().LeaseID
	if err := checkout.MoveAnew(p.s, p.ctx, p.r.ID); err != nil {
		t.Fatal(err)
	}
	p.broken.breakNext("Cancel", 1)
	p.pass()
	if b := p.build(); b.State != checkout.ImageBuilding || p.state(ref) != target.ExecRunning {
		t.Fatalf("%+v, the push is %s", b, p.state(ref))
	}
	p.pass()
	if b := p.build(); b.State != checkout.ImageFailed || p.state(ref) != target.ExecCancelled {
		t.Fatalf("%+v, the push is %s", b, p.state(ref))
	}
}

// A node that is not on the list of nodes for releases gets no request, not even with force: nothing
// would hold it there, and its work was thrown away for nothing (qits-6002).
func TestARequestIsNotMovedToANodeThatIsNotListed(t *testing.T) {
	f := newFixture(t)
	n := f.useNodes(20000)
	n.list("target-1")
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	n.until("the request is ready", f.all(r.ID, checkout.Ready))
	refused := func(when string) {
		t.Helper()
		for _, force := range []bool{false, true} {
			_, err := f.s.Relocate(f.ctx, r.ID, "target-2", force, n.home)
			if !errors.Is(err, checkout.ErrNotMovable) || !strings.Contains(err.Error(), "target-2 is not on the list of nodes for releases") {
				t.Errorf("%s, force %v: %v", when, force, err)
			}
		}
	}
	refused("another node is listed")
	n.list()
	refused("no node is listed")
	for range 3 {
		n.look()
		f.pass()
	}
	if on := n.nodeOf(r.ID); on != "target-1" || !f.all(r.ID, checkout.Ready)() {
		t.Errorf("it is on %q\n%s", on, f.describe())
	}
	n.list("target-1", "target-2")
	if got, err := f.s.Relocate(f.ctx, r.ID, "target-2", true, n.home); err != nil || got.To != "target-2" {
		t.Errorf("once it is listed: %+v %v", got, err)
	}
}

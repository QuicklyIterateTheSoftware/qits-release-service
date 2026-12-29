package checkout_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// pushing is a release whose image the preparer pushes until hold is removed,
// on a target whose preparers' image can be made to wait for a newer one.
type pushing struct {
	*fixture
	st   *syncingTarget
	r    store.ReleaseRequest
	rel  store.ReleaseRelease
	dir  string
	hold string
}

func newPushing(t *testing.T) *pushing {
	t.Helper()
	p := &pushing{fixture: newFixture(t)}
	p.r, p.rel = imageAndPackageRelease(t, p.fixture)
	tgt := ownPipeline(t, p.fixture)
	p.dir = fakeBuilder(t, tgt, false, 0)
	p.st = &syncingTarget{Target: p.broken}
	p.s.UsePipeline(p.st, 2)
	p.s.Builds = ownBuilds(p.fixture)
	p.hold = filepath.Join(p.dir, "push-hold")
	write(t, p.hold, "")
	t.Cleanup(func() { _ = os.Remove(p.hold) })
	p.until("the preparer pushes the image", func() bool {
		p.publish()
		return p.pushes() == 1
	})
	return p
}

// publish asks the publish phase once, as the release pass does.
func (p *pushing) publish() requests.PublishOutcome {
	p.t.Helper()
	out, err := p.s.Publish(p.ctx, p.r, p.rel, release.Plan{})
	if err != nil {
		p.t.Fatal(err)
	}
	return out
}

// passes makes n passes, and asks the publish phase after each.
func (p *pushing) passes(n int) {
	for range n {
		p.pass()
		p.publish()
	}
}

// replica is another process on the same database and target.
func (p *pushing) replica() *checkout.Service {
	p.restart()
	p.s.UsePipeline(p.st, 2)
	p.s.Releases, p.s.Builds = tagReads{gitGithost: p.gh}, ownBuilds(p.fixture)
	return p.s
}

// preparer is the one preparer's id, and state what it says of command ref.
func (p *pushing) preparer() string {
	p.t.Helper()
	cs, err := p.tgt.Preparers(p.ctx)
	if err != nil || len(cs) != 1 {
		p.t.Fatal(cs, err)
	}
	return cs[0].ID
}

func (p *pushing) state(ref string) string {
	p.t.Helper()
	st, err := p.tgt.State(p.ctx, p.preparer(), ref)
	if err != nil {
		p.t.Fatal(err)
	}
	return st.State
}

func (p *pushing) pushes() int { return len(builds(p.t, p.dir, "push-started")) }

// newer has a newer preparer image wait.
func (p *pushing) newer() {
	p.st.mu.Lock()
	defer p.st.mu.Unlock()
	p.st.pending, p.st.synced = true, 0
}

func (p *pushing) replaced() bool {
	p.st.mu.Lock()
	defer p.st.mu.Unlock()
	return p.st.synced == 1
}

// build is the stored image build of the release's move generation, empty
// when there is none.
func (p *pushing) build(generation int64) store.ReleaseImageBuild {
	p.t.Helper()
	b, err := p.q.GetImageBuild(p.ctx, checkout.ImageBuildOwnerRef(checkout.ImageBuild{RequestID: p.r.ID, Version: p.rel.Version, Generation: generation, Name: "qits/x"}))
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		p.t.Fatal(err)
	}
	return b
}

// qits-5444, the reproduction: a request moves while the preparer pushes its
// image, and a newer preparer image waits. Its build starts anew under the
// worktree's next move, so nobody reads the end of the first push any more:
// it stayed among the preparers' commands for ever, and no preparer was
// replaced and no preparer command of any request started.
func TestThePushOfARequestThatMovedHoldsNoPreparer(t *testing.T) {
	p := newPushing(t)
	old := p.build(1)
	if err := checkout.MoveAnew(p.s, p.ctx, p.r.ID); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(p.hold)
	p.newer()
	p.passes(20)
	if !p.replaced() {
		t.Fatalf("the preparers wait for the push of a request that moved\n%s", p.describe())
	}
	if b := p.build(1); b.State != checkout.ImageFailed || !strings.Contains(b.Detail, "moved") {
		t.Fatalf("the first build is %+v, was %+v", b, old)
	}
	p.until("the image is pushed from where the request is now", func() bool {
		p.publish()
		return p.build(2).State == checkout.ImageBuilt
	})
}

// A new process ends the push too, in the preparer it runs in, though the
// request's volume names another node or none by now.
func TestThePushOfARequestThatMovedIsEndedAfterARestart(t *testing.T) {
	p := newPushing(t)
	ref, token := *p.build(1).LeaseID, *p.build(1).CredentialID
	if err := checkout.MoveAnew(p.s, p.ctx, p.r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.s.DB.Exec(p.ctx, "update release_volume set target_id = null where request_id = $1", p.r.ID); err != nil {
		t.Fatal(err)
	}
	p.replica()
	p.pass()
	if st := p.state(ref); st != target.ExecCancelled {
		t.Fatalf("the push is %s", st)
	}
	if b := p.build(1); b.State != checkout.ImageFailed {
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
	ref := *p.build(1).LeaseID
	if err := checkout.MoveAnew(p.s, p.ctx, p.r.ID); err != nil {
		t.Fatal(err)
	}
	p.broken.breakNext("Cancel", 1)
	p.pass()
	if b := p.build(1); b.State != checkout.ImageBuilding || p.state(ref) != target.ExecRunning {
		t.Fatalf("%+v, the push is %s", b, p.state(ref))
	}
	p.pass()
	if b := p.build(1); b.State != checkout.ImageFailed || p.state(ref) != target.ExecCancelled {
		t.Fatalf("%+v, the push is %s", b, p.state(ref))
	}
}

// A push that runs is not cut off by the replacement: not by the process that
// started it, nor by one that just started, nor while both pass in turns. The
// steps that wait say what for. Once it ended, the preparers are replaced.
func TestAPushThatRunsIsNotCutOffByANewerPreparer(t *testing.T) {
	p := newPushing(t)
	p.newer()
	p.passes(3)
	other, _ := p.folded()
	p.until("another request waits for the update", p.stepIs(other.ID, "checkout", apigen.ReleaseStepStateLeased.String()))
	if d := detail(p.step(other.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout").Detail); !strings.Contains(d, "the push of the image qits/x of "+p.r.QualifiedID+" on target-1") {
		t.Fatalf("the step waits and says %q", d)
	}
	first := p.s
	second := p.replica()
	for range 3 {
		p.s = second
		p.passes(1)
		p.s = first
		p.passes(1)
	}
	if p.replaced() || p.state(*p.build(1).LeaseID) != target.ExecRunning {
		t.Fatal("the preparers were replaced under a push that runs")
	}
	// The first process reads the end; the second replaces the preparers.
	_ = os.Remove(p.hold)
	p.until("the image is built", func() bool { p.publish(); return p.build(1).State == checkout.ImageBuilt })
	p.s = second
	p.passes(2)
	if !p.replaced() {
		t.Fatal("the preparers wait for a push that ended")
	}
}

// The same for a step's command, seen by a process that did not start it.
func TestAStepThatRunsIsNotCutOffAfterARestart(t *testing.T) {
	f := newFixture(t)
	release := f.heldChecks()
	f.usePipeline(4)
	mirrored(f)
	r, _ := f.folded()
	f.until("the parity check runs in the preparer", f.stepIs(r.ID, dsl.PactParityStep, apigen.ReleaseStepStateRunning.String()))
	f.restart()
	st := &syncingTarget{Target: f.broken, pending: true}
	f.s.UsePipeline(st, 4)
	for range 5 {
		f.pass()
	}
	st.mu.Lock()
	synced := st.synced
	st.mu.Unlock()
	if synced != 0 {
		t.Fatal("the preparers were replaced under a step that runs")
	}
	release()
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	f.until("the preparers are replaced", func() bool { st.mu.Lock(); defer st.mu.Unlock(); return st.synced == 1 })
}

// A command its target no longer knows, one nobody reads the end of, one whose
// state is not answered, and one past its time limit hold the replacement up
// for a bounded time only.
func TestAStalePushHoldsNoPreparerForLong(t *testing.T) {
	parallel(t)
	for name, c := range map[string]struct {
		stale func(p *pushing, ref string)
		// waits is how long it still counts, on the fixture's clock.
		waits time.Duration
	}{
		"lost": {stale: func(p *pushing, ref string) { p.tgt.LoseCommand(p.preparer(), ref) }},
		"ended and not read": {waits: 2 * time.Minute, stale: func(p *pushing, ref string) {
			_ = os.Remove(p.hold)
			for p.state(ref) == target.ExecRunning {
				time.Sleep(10 * time.Millisecond)
			}
		}},
		"not answered":   {waits: 5 * time.Minute, stale: func(p *pushing, _ string) { p.broken.breakNext("State", 1<<20) }},
		"past its limit": {waits: 35 * time.Minute, stale: func(*pushing, string) {}},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPushing(t)
			clk := p.clock()
			clk.add(-time.Minute)
			c.stale(p, *p.build(1).LeaseID)
			p.newer()
			// The publish phase is not asked: nobody reads the push.
			p.pass()
			if c.waits == 0 != p.replaced() {
				t.Fatalf("replaced: %v", p.replaced())
			}
			if c.waits == 0 {
				return
			}
			clk.add(c.waits - 30*time.Second)
			p.pass()
			if p.replaced() {
				t.Fatal("replaced too early")
			}
			clk.add(time.Minute)
			p.pass()
			if !p.replaced() {
				t.Fatal("the preparers still wait")
			}
		})
	}
}

// A replacement that waits longer than a few minutes is logged once, with the
// command, its request and its node.
func TestAPreparerUpdateThatWaitsLongIsLoggedOnce(t *testing.T) {
	p := newPushing(t)
	clk := p.clock()
	out := p.warnings()
	lines := func() []string {
		var got []string
		for _, l := range strings.Split(out.text(), "\n") {
			if strings.Contains(l, "the preparers wait to be replaced") {
				got = append(got, l)
			}
		}
		return got
	}
	p.newer()
	p.passes(2)
	clk.add(4 * time.Minute)
	p.passes(2)
	if got := lines(); len(got) != 0 {
		t.Fatalf("logged after 4 minutes: %v", got)
	}
	for range 4 {
		clk.add(time.Minute)
		p.passes(2)
	}
	got := lines()
	if len(got) != 1 {
		t.Fatalf("logged %d times: %v", len(got), got)
	}
	for _, want := range []string{"level=WARN", *p.build(1).LeaseID, "the push of the image qits/x", "request=" + p.r.QualifiedID, "node=target-1"} {
		if !strings.Contains(got[0], want) {
			t.Fatalf("%q does not name %q", got[0], want)
		}
	}
}

// A pass that runs while a command is on its way to its start, as the release
// pass starts a push beside it, does not replace the preparer under it.
func TestACommandOnItsWayToItsStartIsNotCutOff(t *testing.T) {
	f := newFixture(t)
	f.usePipeline(4)
	st := &syncingTarget{Target: f.broken}
	f.s.UsePipeline(st, 4)
	r, _ := f.folded()
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	synced := func() int { st.mu.Lock(); defer st.mu.Unlock(); return st.synced }
	entered := false
	f.broken.before = func() {
		if entered {
			return
		}
		entered = true
		st.mu.Lock()
		st.pending = true
		st.mu.Unlock()
		f.pass()
		if synced() != 0 {
			t.Error("the preparer was replaced under a command that starts")
		}
	}
	l := system.StepLease{OwnerRef: "step-999999-1", WorkKey: f.view(r.ID).Volume.WorkKey, TargetID: "target-1",
		Place: apigen.ReleaseStepPlacePreparer.String(), Env: map[string]string{"QITS_RELEASE_STEP": "true"}}
	if _, err := checkout.Pipeline(f.s).StartStep(f.ctx, l); err != nil || !entered {
		t.Fatal(err, entered)
	}
	f.pass()
	if synced() != 1 {
		t.Fatal("the preparer was not replaced afterwards")
	}
}

// text is what was logged.
func (w *warnings) text() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

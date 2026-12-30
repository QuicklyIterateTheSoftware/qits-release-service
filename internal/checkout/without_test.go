package checkout_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/target/targettest"
)

// Releases on listed nodes while qits-system is silent (qits-5960).

// maybeSilent is qits-system, which gives no answer to anything while n.silent.
type maybeSilent struct {
	firstHome
	n *atNodesControl
}

func (n *atNodesControl) answer(op string) error {
	if n.silent.Load() {
		return system.Unreachable(op)
	}
	return nil
}

func (m maybeSilent) HoldVolume(ctx context.Context, key string, requires []string) (system.Volume, error) {
	return m.HoldVolumeOn(ctx, key, "", false, requires)
}

func (m maybeSilent) HoldVolumeOn(ctx context.Context, key, on string, force bool, requires []string) (system.Volume, error) {
	if err := m.n.answer("hold"); err != nil {
		return system.Volume{}, err
	}
	return m.firstHome.HoldVolumeOn(ctx, key, on, force, requires)
}

func (m maybeSilent) Room(ctx context.Context, image bool) ([]system.Room, error) {
	if err := m.n.answer("room"); err != nil {
		return nil, err
	}
	return m.firstHome.Room(ctx, image)
}

func (m maybeSilent) ReleaseVolume(ctx context.Context, key string) error {
	if err := m.n.answer("release"); err != nil {
		return err
	}
	return m.firstHome.ReleaseVolume(ctx, key)
}

func (m maybeSilent) StartStep(ctx context.Context, l system.StepLease) (system.Lease, error) {
	if err := m.n.answer("start"); err != nil {
		return system.Lease{}, err
	}
	return m.firstHome.StartStep(ctx, l)
}

func (m maybeSilent) FindStep(ctx context.Context, ref string) (system.Lease, bool, error) {
	if err := m.n.answer("find"); err != nil {
		return system.Lease{}, false, err
	}
	return m.firstHome.FindStep(ctx, ref)
}

func (m maybeSilent) OwnLeases(ctx context.Context) ([]system.Lease, error) {
	if err := m.n.answer("list"); err != nil {
		return nil, err
	}
	return m.firstHome.OwnLeases(ctx)
}

func (m maybeSilent) Step(ctx context.Context, id string) (system.Lease, bool, error) {
	if err := m.n.answer("read"); err != nil {
		return system.Lease{}, false, err
	}
	return m.firstHome.Step(ctx, id)
}

func (m maybeSilent) EndStep(ctx context.Context, id, why string) error {
	if err := m.n.answer("end"); err != nil {
		return err
	}
	return m.firstHome.EndStep(ctx, id, why)
}

func (m maybeSilent) ReleaseTargets(ctx context.Context) ([]system.ReleaseTarget, error) {
	if err := m.n.answer("targets"); err != nil {
		return nil, err
	}
	return m.firstHome.ReleaseTargets(ctx)
}

// silentLeases are its leases.
type silentLeases struct {
	*targettest.Fake
	n *atNodesControl
}

func (l silentLeases) Start(ctx context.Context, s target.Spec) (target.Container, error) {
	if err := l.n.answer("start"); err != nil {
		return target.Container{}, err
	}
	return l.Fake.Start(ctx, s)
}

func (l silentLeases) Get(ctx context.Context, id string) (target.Container, error) {
	if err := l.n.answer("get"); err != nil {
		return target.Container{}, err
	}
	return l.Fake.Get(ctx, id)
}

func (l silentLeases) Resize(ctx context.Context, id string, mb int) (target.Container, error) {
	if err := l.n.answer("resize"); err != nil {
		return target.Container{}, err
	}
	return l.Fake.Resize(ctx, id, mb)
}

func (l silentLeases) End(ctx context.Context, id, why string) error {
	if err := l.n.answer("end"); err != nil {
		return err
	}
	return l.Fake.End(ctx, id, why)
}

func (l silentLeases) Preparer(ctx context.Context, node string) (target.Container, error) {
	if err := l.n.answer("preparer"); err != nil {
		return target.Container{}, err
	}
	return l.Fake.Preparer(ctx, node)
}

func (l silentLeases) Preparers(ctx context.Context) ([]target.Container, error) {
	if err := l.n.answer("preparers"); err != nil {
		return nil, err
	}
	return l.Fake.Preparers(ctx)
}

// A request in a lease waits while qits-system is silent, on the node it has, and goes on once
// it answers; one on a listed node takes no notice, and moves to another listed node.
func TestOnlyLeasesWaitForQitsSystem(t *testing.T) {
	f := newFixture(t)
	n := f.useNodes(20000)
	n.list()
	gate := filepath.Join(t.TempDir(), "go")
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("while [ ! -f "+gate+" ]; do sleep 0.05; done"))
	leased, _ := f.folded()
	n.until("the first one runs in a lease", f.stepIs(leased.ID, "fetch", apigen.ReleaseStepStateRunning.String()))
	n.list("target-1", "target-2")
	n.silent.Store(true)
	here, _ := f.folded()
	n.until("the second one runs", f.stepIs(here.ID, "fetch", apigen.ReleaseStepStateRunning.String()))
	// Only what may have a lease is looked for there.
	unstarted := func(id string) string {
		return fmt.Sprintf("step-%d-1", f.step(id, apigen.ReleaseWorktreeKindFold.String(), "build").ID)
	}
	if _, found, err := f.s.System.FindStep(f.ctx, unstarted(here.ID)); found || err != nil {
		t.Errorf("a step on a listed node: %v, %v", found, err)
	}
	if _, _, err := f.s.System.FindStep(f.ctx, unstarted(leased.ID)); err == nil {
		t.Error("a step in a lease is not found, though nobody said so")
	}
	first := n.nodeOf(here.ID)
	n.away(first)
	other := "target-2"
	if first == other {
		other = "target-1"
	}
	n.until("the second one runs elsewhere", func() bool {
		return n.nodeOf(here.ID) == other && f.stepIs(here.ID, "fetch", apigen.ReleaseStepStateRunning.String())()
	})
	touch(t, gate)
	n.until("the second one is ready", f.all(here.ID, checkout.Ready))
	for range 30 {
		n.clock.add(10 * time.Second)
		n.look()
		f.pass()
	}
	v := f.view(leased.ID).Volume
	if on := n.nodeOf(leased.ID); on != "target-1" || v.State.String() != apigen.ReleaseVolumeStateHeld.String() || f.all(leased.ID, checkout.Ready)() {
		t.Errorf("the first one on %q: %+v\n%s", on, v, f.describe())
	}
	n.silent.Store(false)
	n.until("the first one is ready", func() bool { n.clock.add(time.Second); return f.all(leased.ID, checkout.Ready)() })
	if len(f.sys.holds) != 1 {
		t.Errorf("qits-system held %q", f.sys.holds)
	}
}

// A step in a lease that waits for memory makes no request move while nobody says what its node
// has: also not to a listed node with room.
func TestALeasedRequestDoesNotMoveOnAGuess(t *testing.T) {
	f := newFixture(t)
	n := f.useNodes(20000)
	n.list()
	n.boxes.Capacity = 4000
	gate := filepath.Join(t.TempDir(), "go")
	steps := strings.Replace(stepsWith("while [ ! -f "+gate+" ]; do sleep 0.05; done"), "memory: 100", "memory: 1500", 1)
	f.repo.Commit("main", ".config/qits/release-steps.yml", steps)
	r, _ := f.folded()
	n.until("fetch runs", f.stepIs(r.ID, "fetch", apigen.ReleaseStepStateRunning.String()))
	if on := n.nodeOf(r.ID); on != "target-1" {
		t.Fatalf("it runs on %q", on)
	}
	n.boxes.Take(3950)
	touch(t, gate)
	n.until("build waits", func() bool {
		return f.stepIs(r.ID, "build", apigen.ReleaseStepStateLeased.String())() &&
			strings.Contains(detail(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build").Detail), "memory")
	})
	n.list("target-2")
	n.silent.Store(true)
	for range 90 {
		n.clock.add(10 * time.Second)
		n.look()
		f.pass()
	}
	if on := n.nodeOf(r.ID); on != "target-1" {
		t.Errorf("it moved to %q", on)
	}
	var to *string
	if err := f.s.DB.QueryRow(f.ctx, "select move_to from release_volume where request_id = $1", r.ID).Scan(&to); err != nil || to != nil {
		t.Errorf("it is to move to %v, %v: %s", to, err, detail(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build").Detail))
	}
}

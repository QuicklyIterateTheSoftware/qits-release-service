package checkout_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/target/targettest"
)

// qits-4219: a container keeps the release memory it holds while no other
// ask waits on its target, so the next command that fits under it starts
// at once. On the workstation on 2026-12-19, 9 steps with 20 s of work took
// 73 s, each waiting for a growth after its predecessor's memory went back,
// with 25 GB free; the preparer's limit changed 126 times in 10 minutes.

// preparerOf is the target's preparer.
func preparerOf(t *testing.T, tgt *targettest.Fake) target.Container {
	t.Helper()
	cs, err := tgt.Preparers(context.Background())
	if err != nil || len(cs) != 1 {
		t.Fatalf("preparers: %+v %v", cs, err)
	}
	return cs[0]
}

// containerOfKey is the newest request container made for workKey.
func containerOfKey(t *testing.T, tgt *targettest.Fake, workKey string) target.Container {
	t.Helper()
	specs, cs := tgt.Specs(), tgt.Requests()
	for i := len(specs) - 1; i >= 0; i-- {
		if specs[i].WorkKey == workKey && i < len(cs) {
			return cs[i]
		}
	}
	t.Fatalf("no container for %s: %+v", workKey, specs)
	return target.Container{}
}

// growsAfterShrink counts the asks that grow a container after an ask
// already shrank it: each is a growth the command waited for.
func growsAfterShrink(asks []int) int {
	n, shrank := 0, false
	for i := 1; i < len(asks); i++ {
		switch {
		case asks[i] < asks[i-1]:
			shrank = true
		case asks[i] > asks[i-1] && shrank:
			n++
		}
	}
	return n
}

// foldStep is the newest run of a step of the fold; false while there is
// no fold worktree, or no such step, yet.
func (f *fixture) foldStep(id, name string) (checkout.StepView, bool) {
	for _, w := range f.view(id).Worktrees {
		if w.Kind.String() == apigen.ReleaseWorktreeKindFold.String() {
			for _, s := range f.steps(id) {
				if s.WorktreeID == w.ID && s.Step == name {
					return s, true
				}
			}
		}
	}
	return checkout.StepView{}, false
}

// leasedUnsaid is a step that asked for its lease and says nothing of what
// it waits for: the queue shows it as "Waiting for a target with room for
// it." ("" when there is none).
func (f *fixture) leasedUnsaid(id string) string {
	for _, s := range f.steps(id) {
		if s.State.String() == apigen.ReleaseStepStateLeased.String() && detail(s.Detail) == "" {
			return s.Step
		}
	}
	return ""
}

// Three steps in one container on a target with room: the container grows
// for the biggest once and keeps it, and the steps after it start at
// once. Every step that started when it asked is RUNNING after that pass,
// never LEASED with nothing said.
func TestConsecutiveCommandsInOneContainerGrowItOnce(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	f.repo.Commit("main", ".config/qits/release-steps.yml", "build:\n"+
		"  - name: a\n    memory: 3000\n    script: 'true'\n"+
		"  - name: b\n    memory: 2000\n    script: 'true'\n"+
		"  - name: c\n    memory: 3000\n    script: 'true'\n")
	r, _ := f.folded()
	f.until("the request is ready", func() bool {
		if s := f.leasedUnsaid(r.ID); s != "" {
			t.Fatalf("%s asked for its lease and says nothing of what it waits for:%s", s, f.describe())
		}
		return f.all(r.ID, checkout.Ready)()
	})
	f.until("every container gives its memory back", idle(tgt))
	cs := requestContainers(tgt)
	if len(cs) != 1 {
		t.Fatalf("request containers: %+v", cs)
	}
	asks := asksOf(f.broken.resizes(), cs[0].ID)
	if n := growsAfterShrink(asks); n != 0 {
		t.Fatalf("the container shrank and grew again %d times: %v", n, asks)
	}
	grows := 0
	for i, mb := range asks {
		if i == 0 || mb > asks[i-1] {
			grows++
		}
	}
	// a grows it to 3000; b and c fit.
	if grows != 1 || asks[len(asks)-1] != 0 {
		t.Fatalf("the container's asks: %v", asks)
	}
}

// The preparer keeps its memory between the checkout steps of a request
// on a target with room, and gives it back once nothing runs or waits in it.
func TestThePreparerKeepsItsMemoryBetweenCommandsOnAFreeTarget(t *testing.T) {
	f, tgt, id := pipelined(t, 4, "true")
	f.until("the request is ready", f.all(id, checkout.Ready))
	f.until("every container gives its memory back", idle(tgt))
	asks := asksOf(f.broken.resizes(), preparerOf(t, tgt).ID)
	if len(asks) < 2 || growsAfterShrink(asks) != 0 || asks[len(asks)-1] != 0 {
		t.Fatalf("the preparer was resized in turn between its commands: %v", asks)
	}
}

// Kept memory goes back on the next pass once another ask waits on the
// target, down to what still runs.
func TestKeptMemoryGoesBackOnTheNextPassOnceAnAskWaits(t *testing.T) {
	f, tgt, id := pipelinedAfter(t, 2, "while [ ! -f /workspace/go ]; do sleep 0.05; done")
	f.until("the fetch runs", f.stepIs(id, "fetch", apigen.ReleaseStepStateRunning.String()))
	// fetch declares 1 MB, and runs under the 1000 the step before it held.
	c := requestContainers(tgt)[0]
	if c.RequestedMB != 1000 || c.GrantedMB != 1000 {
		t.Fatalf("the container did not keep its memory: %+v", c)
	}
	f.pass()
	if c := requestContainers(tgt)[0]; c.RequestedMB != 1000 {
		t.Fatalf("a pass with no ask waiting gave the memory back: %+v", c)
	}
	// The preparer asks for more than is free.
	tgt.Capacity = 1500
	if p, err := tgt.Resize(f.ctx, preparerOf(t, tgt).ID, 1400); err != nil || p.GrantedMB != 0 {
		t.Fatalf("the preparer does not wait: %+v %v", p, err)
	}
	f.pass()
	if c := requestContainers(tgt)[0]; c.RequestedMB != 1 || c.State != target.Running {
		t.Fatalf("the kept memory was not given back: %+v", c)
	}
	if err := os.WriteFile(filepath.Join(f.sys.volume, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.until("the request is ready", f.all(id, checkout.Ready))
}

// While another request waits for memory on the target, a finished
// command's memory goes back at once, as before: the next step of its
// request asks again, behind the waiting one.
func TestAFinishedCommandGivesItsMemoryBackWhileAnotherRequestWaits(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(4)
	ownVolumes(t, tgt)
	f.repo.Commit("main", ".config/qits/release-steps.yml", "build:\n"+
		"  - name: a\n    memory: 2000\n    timeout: 60\n    script: 'while [ ! -f /workspace/go ]; do sleep 0.05; done'\n"+
		"  - name: b\n    memory: 100\n    timeout: 60\n    script: 'while [ ! -f /workspace/go2 ]; do sleep 0.05; done'\n")
	first, _ := f.folded()
	f.until("a runs in the first request", f.stepIs(first.ID, "a", apigen.ReleaseStepStateRunning.String()))
	tgt.Capacity = 3000
	second, _ := f.folded()
	f.untilLong("a of the second request waits for memory", func() bool {
		s, ok := f.foldStep(second.ID, "a")
		return ok && s.State.String() == apigen.ReleaseStepStateLeased.String() && strings.Contains(detail(s.Detail), "MB of release memory")
	})
	firstKey, secondKey := f.view(first.ID).Volume.WorkKey, f.view(second.ID).Volume.WorkKey
	touch := func(key, name string) {
		if err := os.WriteFile(filepath.Join(tgt.Volume(key), name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	touch(firstKey, "go")
	f.until("b runs in the first request", f.stepIs(first.ID, "b", apigen.ReleaseStepStateRunning.String()))
	if c := containerOfKey(t, tgt, firstKey); c.RequestedMB != 100 {
		t.Fatalf("the first request kept its memory while the second waited: %+v", c)
	}
	f.until("a runs in the second request", f.stepIs(second.ID, "a", apigen.ReleaseStepStateRunning.String()))
	touch(firstKey, "go2")
	touch(secondKey, "go")
	touch(secondKey, "go2")
	f.untilLong("both requests are ready", func() bool {
		return f.all(first.ID, checkout.Ready)() && f.all(second.ID, checkout.Ready)()
	})
	if most := tgt.MostTaken(); most > 3000 {
		t.Fatalf("%d MB held of 3000", most)
	}
}

// A request whose build waits at a gate keeps no memory: its container
// gives back what its dependency step held at once, not after its idle
// time.
func TestARequestAtAGateKeepsNoMemory(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	g := f.s.Gates.(*gates)
	g.mu.Lock()
	g.hold = "the approval is missing"
	g.mu.Unlock()
	r, _ := f.folded()
	f.until("the build waits at the gate", func() bool {
		s, ok := f.foldStep(r.ID, firstOfBuild)
		return ok && strings.Contains(detail(s.Detail), "the approval is missing")
	})
	f.pass()
	cs := requestContainers(tgt)
	if len(cs) != 1 || cs[0].State == target.Ended || cs[0].RequestedMB != 0 || cs[0].GrantedMB != 0 {
		t.Fatalf("a request at a gate kept memory: %+v", cs)
	}
	if asks := asksOf(f.broken.resizes(), cs[0].ID); len(asks) < 2 || asks[0] != dsl.FixedLimitMB {
		t.Fatalf("its dependency step held no memory: %v", asks)
	}
}

// applyingTarget is a target whose runner applies a resize one barrier
// pass late, as qits-system's runner does seconds after the grant: a
// container counts as granted only what its limit is now (qits-3945), and
// a limit above the grant, a shrink still to come, counts as none
// (qits-3983: qits-system answers no limit then). HeldMB is the grant. A
// shrink is applied only while shrinks is set. While keeps is set, the
// runner answers a shrink with the larger limit it keeps, which counts as
// the grant (qits-4348). Run records the limit each command started under.
type applyingTarget struct {
	target.Target
	fake    *targettest.Fake
	mu      sync.Mutex
	applied map[string]int
	shrinks bool
	keeps   bool
	starts  []appliedStart
}

// appliedStart is a command, the limit its container had when it started,
// and the grant.
type appliedStart struct {
	container, exec string
	limit, held     int
}

func (a *applyingTarget) view(c target.Container) target.Container {
	a.mu.Lock()
	defer a.mu.Unlock()
	limit := a.applied[c.ID]
	c.HeldMB = c.GrantedMB
	if limit > c.GrantedMB && !a.keeps {
		limit = 0
	}
	c.GrantedMB = min(c.GrantedMB, limit)
	return c
}

func (a *applyingTarget) Get(ctx context.Context, id string) (target.Container, error) {
	c, err := a.Target.Get(ctx, id)
	if err != nil {
		return c, err
	}
	return a.view(c), nil
}

func (a *applyingTarget) Start(ctx context.Context, spec target.Spec) (target.Container, error) {
	c, err := a.Target.Start(ctx, spec)
	if err != nil {
		return c, err
	}
	return a.view(c), nil
}

func (a *applyingTarget) Preparer(ctx context.Context, id string) (target.Container, error) {
	c, err := a.Target.Preparer(ctx, id)
	if err != nil {
		return c, err
	}
	return a.view(c), nil
}

func (a *applyingTarget) Resize(ctx context.Context, id string, mb int) (target.Container, error) {
	c, err := a.Target.Resize(ctx, id, mb)
	if err != nil {
		return c, err
	}
	return a.view(c), nil
}

// Preparers is read once a barrier pass: the runner applies every grant
// then, and the pass reads the limits as they are.
func (a *applyingTarget) Preparers(ctx context.Context) ([]target.Container, error) {
	a.mu.Lock()
	for _, c := range a.fake.Containers() {
		if c.GrantedMB > a.applied[c.ID] || a.shrinks {
			a.applied[c.ID] = c.GrantedMB
		}
	}
	a.mu.Unlock()
	cs, err := a.Target.Preparers(ctx)
	for i := range cs {
		cs[i] = a.view(cs[i])
	}
	return cs, err
}

func (a *applyingTarget) Run(ctx context.Context, id string, e target.Exec) (target.ExecState, error) {
	c, err := a.Target.Get(ctx, id)
	if err != nil {
		return target.ExecState{}, err
	}
	a.mu.Lock()
	a.starts = append(a.starts, appliedStart{container: id, exec: e.ID, limit: a.applied[id], held: c.GrantedMB})
	a.mu.Unlock()
	return a.Target.Run(ctx, id, e)
}

// No command starts under a limit its runner has not applied (qits-3945)
// or under one a shrink still has to bring down (qits-3983), kept memory
// or not: a request at a gate gives its container's memory back, and
// once the gate opens its build waits for that shrink to be applied
// before it starts.
func TestNoCommandStartsUnderAnUnappliedOrShrinkingLimit(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	at := &applyingTarget{Target: tgt, fake: tgt, applied: map[string]int{}}
	f.broken.Target = at
	// The dependency step holds 3000 MB; the build needs 1000.
	f.repo.Commit("main", ".config/qits/release-steps.yml", "dependencies:\n"+
		"  - name: fetch\n    key: [deps.txt]\n    memory: 3000\n    script: 'true'\n"+
		"build:\n  - name: build\n    memory: 1000\n    script: 'true'\n")
	g := f.s.Gates.(*gates)
	g.mu.Lock()
	g.hold = "the approval is missing"
	g.mu.Unlock()
	r, _ := f.folded()
	f.until("the build waits at the gate", func() bool {
		s, ok := f.foldStep(r.ID, firstOfBuild)
		return ok && strings.Contains(detail(s.Detail), "the approval is missing")
	})
	f.pass()
	c := requestContainers(tgt)[0]
	if c.GrantedMB != 0 {
		t.Fatalf("a request at a gate kept memory: %+v", c)
	}
	// Its runner still limits it to the 3000 MB: a shrink to come.
	at.mu.Lock()
	limit := at.applied[c.ID]
	at.mu.Unlock()
	if got, _ := at.Get(f.ctx, c.ID); got.GrantedMB != 0 || got.HeldMB != 0 || limit != 3000 {
		t.Fatalf("no shrink to come: %+v, limited to %d MB", got, limit)
	}
	g.mu.Lock()
	g.hold = ""
	g.mu.Unlock()
	f.until("the build is asked for", f.stepIs(r.ID, "build", apigen.ReleaseStepStateLeased.String()))
	for range 5 {
		f.pass()
	}
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build"); s.State.String() != apigen.ReleaseStepStateLeased.String() ||
		!strings.Contains(detail(s.Detail), "1000 MB of release memory") {
		t.Fatalf("the build did not wait for the shrink to be applied: %+v", s)
	}
	at.mu.Lock()
	at.shrinks = true
	at.mu.Unlock()
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	need := map[string]int{}
	for _, s := range f.steps(r.ID) {
		if s.LeaseID != nil {
			mb := 0
			if s.MemoryMb != nil {
				mb = int(*s.MemoryMb)
			}
			if mb == 0 {
				mb = dsl.FixedLimitMB
			}
			need[*s.LeaseID] = mb
		}
	}
	at.mu.Lock()
	defer at.mu.Unlock()
	if len(at.starts) == 0 {
		t.Fatal("no command started")
	}
	for _, s := range at.starts {
		if mb, ok := need[s.exec]; ok && (s.limit < mb || s.limit > s.held) {
			t.Fatalf("%s started under a limit of %d MB, granted %d, needing %d: %+v", s.exec, s.limit, s.held, mb, at.starts)
		}
	}
}

// A step that needs less than the limit its runner keeps starts under it
// (qits-4348: the shrink may never come, and the step waited for it without
// a time limit); one that needs more waits until the container has grown.
func TestAStepStartsUnderALimitItsRunnerKeepsAndABiggerOneWaitsForItsGrowth(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	at := &applyingTarget{Target: tgt, fake: tgt, applied: map[string]int{}, keeps: true}
	f.broken.Target = at
	f.repo.Commit("main", ".config/qits/release-steps.yml", "dependencies:\n"+
		"  - name: fetch\n    key: [deps.txt]\n    memory: 3000\n    script: 'true'\n"+
		"build:\n  - name: small\n    memory: 1500\n    script: 'true'\n"+
		"  - name: big\n    memory: 4000\n    script: 'true'\n")
	g := f.s.Gates.(*gates)
	g.mu.Lock()
	g.hold = "the approval is missing"
	g.mu.Unlock()
	r, _ := f.folded()
	f.until("the build waits at the gate", func() bool {
		s, ok := f.foldStep(r.ID, firstOfBuild)
		return ok && strings.Contains(detail(s.Detail), "the approval is missing")
	})
	f.pass()
	c := requestContainers(tgt)[0]
	at.mu.Lock()
	limit := at.applied[c.ID]
	at.mu.Unlock()
	if c.GrantedMB != 0 || limit != 3000 {
		t.Fatalf("no shrink kept: %+v, limited to %d MB", c, limit)
	}
	g.mu.Lock()
	g.hold = ""
	g.mu.Unlock()
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	started := map[string]appliedStart{}
	at.mu.Lock()
	for _, s := range at.starts {
		started[s.exec] = s
	}
	at.mu.Unlock()
	for name, want := range map[string]int{"small": 3000, "big": 4000} {
		step, ok := f.foldStep(r.ID, name)
		if !ok || step.LeaseID == nil {
			t.Fatalf("no step %s: %+v", name, step)
		}
		if s, ok := started[*step.LeaseID]; !ok || s.limit != want {
			t.Fatalf("%s started under %+v, want a limit of %d MB", name, s, want)
		}
	}
}

// A container whose command waits to grow it, while it keeps memory no
// command uses, gives that back once another ask waits on the target:
// held and waiting, two containers could each wait for the other's kept
// memory for good. Its command asks again from what runs.
func TestAContainerWaitingToGrowGivesBackWhatItKeepsOnceAnotherAskWaits(t *testing.T) {
	f, tgt, id := pipelinedAfter(t, 2, "while [ ! -f /workspace/go ]; do sleep 0.05; done")
	f.until("the fetch runs", f.stepIs(id, "fetch", apigen.ReleaseStepStateRunning.String()))
	ctr := requestContainers(tgt)[0]
	if ctr.GrantedMB != 1000 {
		t.Fatalf("the container did not keep its memory: %+v", ctr)
	}
	tgt.Capacity = 2000
	tgt.Take(800)
	// A command of 1500 MB waits to grow it, keeping the 1000 MB.
	spec := tgt.Specs()[0]
	other := system.StepLease{OwnerRef: "step-999999-1", WorkKey: spec.WorkKey, ProjectID: spec.ProjectID,
		Image: spec.Image, User: spec.User, Env: map[string]string{"QITS_RELEASE_STEP": "true"}, MemoryMB: 1500,
		Place: apigen.ReleaseStepPlaceContainer.String(), TimeoutSeconds: 60}
	if l, err := checkout.Pipeline(f.s).StartStep(f.ctx, other); err != nil || l.State != system.Queued {
		t.Fatalf("%+v %v", l, err)
	}
	if c := requestContainers(tgt)[0]; c.RequestedMB != 1501 || c.GrantedMB != 1000 {
		t.Fatalf("the command does not wait to grow the container: %+v", c)
	}
	// The preparer asks for more than is free.
	if p, err := tgt.Resize(f.ctx, preparerOf(t, tgt).ID, 500); err != nil || p.GrantedMB != 0 {
		t.Fatalf("the preparer does not wait: %+v %v", p, err)
	}
	if err := checkout.Barriers(f.s, f.ctx); err != nil {
		t.Fatal(err)
	}
	if c := requestContainers(tgt)[0]; c.RequestedMB != 1 || c.GrantedMB != 1 {
		t.Fatalf("the waiting container kept memory no command uses: %+v", c)
	}
	if err := checkout.Pipeline(f.s).EndStep(f.ctx, other.OwnerRef, "the test is done with it"); err != nil {
		t.Fatal(err)
	}
	tgt.Take(-800)
	if err := os.WriteFile(filepath.Join(f.sys.volume, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.until("the request is ready", f.all(id, checkout.Ready))
}

package checkout_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/target/targettest"
)

// qits-3950: a target's release memory is one budget for the preparer and
// every request container. Each holds memory only while a command runs in
// it; a command that does not fit waits, in order; nothing deadlocks.

// bigSteps is a steps file of 3000 to 6000 MB steps.
const bigSteps = "build:\n" +
	"  - name: compile\n    memory: 3000\n    script: 'true'\n" +
	"  - name: test\n    memory: 6000\n    script: 'true'\n" +
	"  - name: package\n    memory: 4000\n    script: 'true'\n"

// idle says whether every live container, the preparer too, holds no
// release memory and asks for none.
func idle(tgt *targettest.Fake) func() bool {
	return func() bool {
		for _, c := range tgt.Containers() {
			if c.State != target.Ended && (c.RequestedMB != 0 || c.GrantedMB != 0) {
				return false
			}
		}
		return true
	}
}

// ownVolumes gives every request a volume of its own on tgt.
func ownVolumes(t *testing.T, tgt *targettest.Fake) {
	base := t.TempDir()
	tgt.Volume = func(workKey string) string {
		d := filepath.Join(base, workKey)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		return d
	}
}

// untilLong is until with room for many requests.
func (f *fixture) untilLong(what string, cond func() bool) {
	f.t.Helper()
	deadline := time.Now().Add(4 * time.Minute)
	for !cond() {
		if time.Now().After(deadline) {
			f.t.Fatalf("never: %s\ncontainers: %+v\nsteps: %s", what, f.tgt.Containers(), f.describe())
		}
		f.pass()
		time.Sleep(20 * time.Millisecond)
	}
}

// 2026-12-15: one target with 10000 MB, its preparer and 22 request
// containers, each wanting its checkout and 3000 to 6000 MB steps. All of
// it ends, one after another where it must; the target never holds more
// than its budget; and idle containers hold nothing.
func TestTodaysTwentyTwoRequestsRunInTurnOnTenThousandMegabytes(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(4)
	tgt.Capacity = 10000
	ownVolumes(t, tgt)
	f.repo.Commit("main", ".config/qits/release-steps.yml", bigSteps)
	var ids []string
	for range 22 {
		r, _ := f.folded()
		ids = append(ids, r.ID)
	}
	f.untilLong("all 22 requests are ready", func() bool {
		for _, id := range ids {
			for _, s := range f.steps(id) {
				if s.State.String() == apigen.ReleaseStepStateFailed.String() {
					t.Fatalf("%s failed: %s", s.Step, detail(s.Detail))
				}
			}
			if !f.all(id, checkout.Ready)() {
				return false
			}
		}
		return true
	})
	if most := tgt.MostTaken(); most > 10000 || most < 6000 {
		t.Fatalf("the containers held %d MB at most of 10000", most)
	}
	f.untilLong("every container gives its memory back", idle(tgt))
}

// On the laptop (13000 MB) a 6000 MB step runs beside a checkout; a step
// of 14000 MB never fits, and waits with a detail that says so.
func TestOnTheLaptopASixGigabyteStepRunsAndFourteenNeverFits(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	tgt.Capacity = 13000
	ownVolumes(t, tgt)
	f.repo.Commit("main", ".config/qits/release-steps.yml",
		"build:\n  - name: test\n    memory: 6000\n    script: 'sleep 0.3'\n")
	first, _ := f.folded()
	second, _ := f.folded()
	f.until("both are ready", func() bool { return f.all(first.ID, checkout.Ready)() && f.all(second.ID, checkout.Ready)() })
	if most := tgt.MostTaken(); most > 13000 {
		t.Fatalf("%d MB held of 13000", most)
	}

	f.repo.Commit("main", ".config/qits/release-steps.yml",
		"build:\n  - name: huge\n    memory: 14000\n    script: 'true'\n")
	r, _ := f.folded()
	f.until("the huge step waits, and says why", func() bool {
		for _, s := range f.steps(r.ID) {
			if s.Step == "huge" && strings.Contains(detail(s.Detail), "never fits") &&
				strings.Contains(detail(s.Detail), "13000 MB") {
				return true
			}
		}
		return false
	})
	for _, s := range f.steps(r.ID) {
		if s.Step == "huge" && s.State.String() == apigen.ReleaseStepStateFailed.String() {
			t.Fatalf("the step that never fits failed instead of waiting: %+v", s)
		}
	}
	f.until("nothing holds memory for it", idle(tgt))
}

// A restarted process gives a preparer back the memory nothing runs
// under: none is left holding a big limit (qits-3950).
func TestARestartGivesBackThePreparersIdleMemory(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "true")
	f.until("the request is ready", f.all(id, checkout.Ready))
	var prep target.Container
	for _, c := range tgt.Containers() {
		if c.State != target.Ended && len(tgt.Requests()) > 0 && c.ID != tgt.Requests()[0].ID {
			prep = c
		}
	}
	if prep.ID == "" {
		t.Fatal("no preparer")
	}
	// As a process that died between a command's end and its give-back
	// leaves it.
	if c, err := tgt.Resize(f.ctx, prep.ID, 6000); err != nil || c.GrantedMB != 6000 {
		t.Fatalf("%+v %v", c, err)
	}
	f.restart()
	f.until("the preparer holds nothing", idle(tgt))
}

// An older qits-system keeps the preparer's memory fixed and refuses to
// resize it: its commands still run (qits-3950 deploys before it).
func TestAFixedPreparerStillRunsItsCommands(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "true")
	tgt.FixedPreparer = true
	f.until("the request is ready", f.all(id, checkout.Ready))
}

// A request no release target has room for waits unprovisioned, without
// backing off and without counting a failed attempt. The oldest waiting
// request is asked for first, and no younger one while every target is
// busy, so the next free place goes to the request that opened first
// (qits-3950).
func TestAVolumeWaitsWhileEveryTargetIsBusyOldestFirst(t *testing.T) {
	f := newFixture(t)
	f.clock()
	f.sys.holdErr = system.ErrTargetsBusy
	first, _ := f.folded()
	second, _ := f.folded()
	f.pass()
	f.pass()
	v := f.view(first.ID).Volume
	if v.State.String() != apigen.ReleaseVolumeStateCommissioning.String() || v.Attempts != 0 || !strings.Contains(detail(v.Detail), "waits for a place") {
		t.Fatalf("%+v", v)
	}
	want := []string{"rel-qx-rr-1", "rel-qx-rr-1"}
	if !slices.Equal(f.sys.holds, want) {
		t.Fatalf("asked %v, not %v: a younger request was asked while every target was busy", f.sys.holds, want)
	}
	f.sys.holdErr = nil
	f.pass()
	if !slices.Equal(f.sys.holds[2:], []string{"rel-qx-rr-1", "rel-qx-rr-2"}) {
		t.Fatalf("asked %v", f.sys.holds)
	}
	for _, id := range []string{first.ID, second.ID} {
		if v := f.view(id).Volume; v.State.String() != apigen.ReleaseVolumeStateHeld.String() || v.Detail != nil {
			t.Fatalf("%+v", v)
		}
	}
}

// The core rule (qits-3601, qits-3950): a request that started first runs
// to its end before any request that started after it takes the memory its
// steps need. Three requests on 10000 MB, each with two 6000 MB steps: only
// one such step fits at once, and the gaps between a request's steps are
// its own (qits-system's run keeps, KeepMB).
//
// A run keeps max(its peak, KeepMB): until a request first asked for its
// 6000 MB it keeps 4000, and a later request's 6000 fits beside that. So
// each request starts (its container) before the next, and the first asks
// for its compile before the others fold. Folded at once, the second's
// checkout could end first and take the memory (qits-3976: 3 runs in 30
// with -cpu=1). The same holds when a request ends: the next one must have
// asked for its compile by then, or the one after it, asking already,
// takes the memory beside the next one's 4000 (1 run in 200 with -cpu=1).
func TestARequestThatStartedFirstRunsToItsEndFirst(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(4)
	tgt.Capacity, tgt.KeepMB = 10000, 4000
	ownVolumes(t, tgt)
	c := f.clock()
	// The fake keeps max(peak, KeepMB) for every live container, where
	// qits-system keeps only for a run that asks to grow: a container idle
	// at the floor keeps nothing there. Its request's container ends at a
	// short idle cap here (qits-4250), as it ended at the old idle end.
	f.s.IdleCap = 2 * time.Minute
	f.repo.Commit("main", ".config/qits/release-steps.yml", "build:\n"+
		"  - name: compile\n    memory: 6000\n    script: 'sleep 0.2'\n"+
		"  - name: test\n    memory: 6000\n    script: 'sleep 0.2'\n")
	var ids []string
	for i := range 3 {
		r, _ := f.folded()
		ids = append(ids, r.ID)
		f.until("request "+r.ID+" starts", func() bool { return tgt.Starts() == i+1 })
		if i == 0 {
			f.until("the first request asks for its compile", func() bool {
				return f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "compile").StartedAt != nil
			})
		}
	}
	untouched := func(id string) {
		t.Helper()
		for _, name := range []string{"compile", "test"} {
			if s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), name); s.StartedAt != nil || s.State.String() == apigen.ReleaseStepStateSucceeded.String() {
				t.Fatalf("%s of a request that started later ran before the first ended: %+v", name, s)
			}
		}
	}
	// asks says whether the container of the n-th request (its order of
	// start) waits at the target for a step's 6000 MB.
	asks := func(n int) func() bool {
		return func() bool {
			cs := tgt.Requests()
			return len(cs) > n && cs[n].RequestedMB >= 6000 && cs[n].GrantedMB < cs[n].RequestedMB
		}
	}
	for i, id := range ids {
		f.until("request "+id+" is ready", f.all(id, checkout.Ready))
		for _, later := range ids[i+1:] {
			untouched(later)
		}
		if i+1 < len(ids) {
			f.until("request "+ids[i+1]+" asks for its compile", asks(i+1))
		}
		// Its container ends once it idled for the cap: its run keeps
		// nothing more.
		c.add(3 * time.Minute)
	}
	if most := tgt.MostTaken(); most > 10000 {
		t.Fatalf("%d MB held of 10000", most)
	}
}

// setPriority sets every source of request id to priority.
func (f *fixture) setPriority(id, priority string) {
	f.t.Helper()
	f.sqlExec("update release_request_source set priority = $1 where request_id = $2", priority, id)
}

// opened is a folded request whose sources ask priority.
func (f *fixture) opened(priority string) string {
	f.t.Helper()
	branch := fmt.Sprintf("feature/%s-%d", strings.ToLower(priority), f.n+1)
	f.repo.Commit(branch, "feature.txt", branch)
	r := f.open(requests.Pending, branch)
	f.setPriority(r.ID, priority)
	f.fold(r, requests.Folded, nil)
	return r.ID
}

// A step's lease carries its request's priority, read from its sources
// as it is asked (qits-3950): before, every lease went at 0.
func TestAStepLeaseCarriesItsRequestsPriority(t *testing.T) {
	f := newFixture(t)
	id := f.opened("BLOCKING")
	f.until("a step is asked for", func() bool {
		f.sys.mu.Lock()
		defer f.sys.mu.Unlock()
		return len(f.sys.started) > 0
	})
	f.sys.mu.Lock()
	got := f.sys.started[0]
	f.sys.mu.Unlock()
	if got.Priority != 5 {
		t.Fatalf("the lease of a BLOCKING request went at priority %d, not 5", got.Priority)
	}
	if f.view(id).Volume.State.String() != apigen.ReleaseVolumeStateHeld.String() {
		t.Fatal("no volume")
	}
}

// While every release target is busy, the request asked for next is the
// one of the highest priority, then the oldest: a BLOCKING request opened
// after three LOWEST ones is admitted first, and a priority change
// re-ranks at once (qits-3950).
func TestABlockingRequestIsAdmittedFirst(t *testing.T) {
	f := newFixture(t)
	f.clock()
	f.sys.holdErr = system.ErrTargetsBusy
	var lowest []string
	for range 3 {
		lowest = append(lowest, f.opened("LOWEST"))
	}
	blocking := f.opened("BLOCKING")
	f.pass()
	f.pass()
	keyOf := func(id string) string { return f.view(id).Volume.WorkKey }
	if want := []string{keyOf(blocking), keyOf(blocking)}; !slices.Equal(f.sys.holds, want) {
		t.Fatalf("asked %v, not %v", f.sys.holds, want)
	}
	// The second LOWEST one moves to HIGH, the BLOCKING one down to LOW.
	f.setPriority(lowest[1], "HIGH")
	f.setPriority(blocking, "LOW")
	f.pass()
	if last := f.sys.holds[len(f.sys.holds)-1]; last != keyOf(lowest[1]) {
		t.Fatalf("asked %s after the change, not %s", last, keyOf(lowest[1]))
	}
	f.sys.holdErr = nil
	f.pass()
	for _, id := range append(lowest, blocking) {
		if v := f.view(id).Volume; v.State.String() != apigen.ReleaseVolumeStateHeld.String() {
			t.Fatalf("%+v", v)
		}
	}
}

// ranInOrder passes until the target was given as many compile and test
// commands as want names ("<request id> <step>"), and fails as soon as one
// of them is not the wanted one. It reads the order the target was given
// them in: a step's StartedAt is the test's clock, which stands still.
func (f *fixture) ranInOrder(want ...string) {
	f.t.Helper()
	ids := map[string]string{}
	for i := 1; i <= f.n; i++ {
		id := fmt.Sprintf("req-%d", i)
		ids[f.view(id).Volume.WorkKey] = id
	}
	f.until(fmt.Sprintf("the steps run in the order %v", want), func() bool {
		var got []string
		for _, ran := range f.tgt.Ran() {
			for _, step := range []string{"compile", "test"} {
				if strings.Contains(ran.Script, ": run "+step) {
					got = append(got, ids[ran.WorkKey]+" "+step)
				}
			}
		}
		if n := min(len(got), len(want)); !slices.Equal(got[:n], want[:n]) || len(got) > len(want) {
			f.t.Fatalf("the steps ran in the order %v, not %v", got, want)
		}
		return len(got) == len(want)
	})
}

// Three LOWEST requests on 10000 MB, with 6000 MB steps; the first runs
// its compile. A BLOCKING one opens: that compile is not stopped, but the
// LOWEST ones keep nothing back from it, so its steps run before the
// LOWEST ones' later steps. A priority change re-ranks the work already
// asked for (qits-3950).
//
// The first compile runs until the test opens its gate, so every other
// request asks for its memory while it runs, however fast the machine is
// (qits-4795: with a compile of 0.5 s, a fast machine had the BLOCKING one
// ask in time and a slow one did not, and the test only ended on the slow
// one).
func TestABlockingRequestGoesBeforeLowerOnesButNeverStopsAStartedOne(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(4)
	tgt.Capacity, tgt.KeepMB = 10000, 4000
	ownVolumes(t, tgt)
	c := f.clock()
	// The fake keeps max(peak, KeepMB) for every live container, where
	// qits-system keeps only for a run that asks to grow: a container idle
	// at the floor keeps nothing there. Its request's container ends at a
	// short idle cap here (qits-4250), as it ended at the old idle end: so
	// the clock moves past the cap each time a request is ready, or what
	// that request keeps holds the next one up for good.
	f.s.IdleCap = 2 * time.Minute
	gate := filepath.Join(t.TempDir(), "go")
	f.repo.Commit("main", ".config/qits/release-steps.yml", "build:\n"+
		"  - name: compile\n    memory: 6000\n    script: ': run compile; while [ ! -f "+gate+" ]; do sleep 0.05; done'\n"+
		"  - name: test\n    memory: 6000\n    script: ': run test'\n")
	// asks says whether request id's compile waits for its 6000 MB.
	asks := func(id string) func() bool {
		return func() bool {
			return f.stepIs(id, "compile", apigen.ReleaseStepStateLeased.String())() &&
				strings.Contains(detail(f.step(id, apigen.ReleaseWorktreeKindFold.String(), "compile").Detail), "waits for 6000 MB")
		}
	}
	// The first one runs before the others open: opened at once, another's
	// compile could take the memory first.
	first := f.opened("LOWEST")
	f.until("the first LOWEST one runs a step", f.stepIs(first, "compile", apigen.ReleaseStepStateRunning.String()))
	second := f.opened("LOWEST")
	f.until("the second LOWEST one asks for its compile", asks(second))
	third := f.opened("LOWEST")
	f.until("the third LOWEST one asks for its compile", asks(third))
	blocking := f.opened("BLOCKING")
	f.until("the BLOCKING one asks for its compile", asks(blocking))
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.ranInOrder(first+" compile", blocking+" compile", blocking+" test")
	// The compile that ran was never stopped.
	if s := f.step(first, apigen.ReleaseWorktreeKindFold.String(), "compile"); s.Attempt != 1 || s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("the started step was stopped: %+v", s)
	}
	f.until("the BLOCKING one is ready", f.all(blocking, checkout.Ready))
	// The third LOWEST one moves to HIGHER: it goes before the others.
	f.setPriority(third, "HIGHER")
	key := f.view(third).Volume.WorkKey
	f.until("its container is re-ranked", func() bool { return tgt.PriorityOf(key) == 4 })
	c.add(3 * time.Minute)
	f.until("the re-ranked one is ready", f.all(third, checkout.Ready))
	c.add(3 * time.Minute)
	f.until("the first LOWEST one is ready", f.all(first, checkout.Ready))
	c.add(3 * time.Minute)
	f.until("the second LOWEST one is ready", f.all(second, checkout.Ready))
	f.ranInOrder(first+" compile", blocking+" compile", blocking+" test",
		third+" compile", third+" test", first+" test", second+" compile", second+" test")
	if most := tgt.MostTaken(); most > 10000 {
		t.Fatalf("%d MB held of 10000", most)
	}
}

// A request's priority changes while its container ends (qits-3950): the
// re-rank finds no live container and makes none. Before, re-ranking
// asked for the container again, and a lease that was gone came back as a
// new one without its project, repository or environment.
func TestReRankingAContainerThatIsGoneMakesNoContainer(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	ownVolumes(t, tgt)
	f.clock()
	id := f.opened("LOWEST")
	f.until("the request is ready", f.all(id, checkout.Ready))
	key := f.view(id).Volume.WorkKey
	starts := tgt.Starts()
	rerankHooks.Store(f.broken, func(containerID string) {
		if err := tgt.End(f.ctx, containerID, "a race"); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(func() { rerankHooks.Delete(f.broken) })
	f.setPriority(id, "BLOCKING")
	f.until("the re-rank is asked", func() bool { return tgt.Reranks() > 0 })
	f.pass()
	f.pass()
	if got := tgt.Starts(); got != starts {
		t.Fatalf("re-ranking made %d containers", got-starts)
	}
	if got := tgt.PriorityOf(key); got != 0 {
		t.Fatalf("an ended container's request moved to %d", got)
	}
}

// rerankHooks run before a re-rank reaches a test's target: a test ends
// the container there, as a race would (qits-3950).
var rerankHooks sync.Map // *brokenTarget -> func(containerID string)

// Rerank passes a re-rank to the target when it is a Ranker.
func (b *brokenTarget) Rerank(ctx context.Context, containerID string, priority int) (bool, error) {
	if hook, ok := rerankHooks.Load(b); ok {
		hook.(func(string))(containerID)
	}
	r, ok := b.Target.(target.Ranker)
	if !ok {
		return false, target.ErrFixed
	}
	return r.Rerank(ctx, containerID, priority)
}

// laggingResizeTarget wraps a target.Target to emulate qits-3983's
// memory_generation lag: whenever Resize changes a container's RequestedMB,
// GrantedMB reads as 0 until settle() is called without another Resize on that
// container. With the old c.RequestedMB != want check, two concurrent pending
// commands with different memory sizes ping-ponged Resize every pass so
// settle() could never confirm a generation (qits-4151).
type laggingResizeTarget struct {
	target.Target
	mu        sync.Mutex
	unsettled map[string]int
	resizes   map[string][]int
}

func newLaggingResizeTarget(inner target.Target) *laggingResizeTarget {
	return &laggingResizeTarget{
		Target:    inner,
		unsettled: map[string]int{},
		resizes:   map[string][]int{},
	}
}

func (l *laggingResizeTarget) mask(c target.Container) target.Container {
	l.mu.Lock()
	defer l.mu.Unlock()
	if gen, ok := l.unsettled[c.ID]; ok && gen > 0 {
		c.GrantedMB = 0
	}
	return c
}

func (l *laggingResizeTarget) Get(ctx context.Context, id string) (target.Container, error) {
	c, err := l.Target.Get(ctx, id)
	if err != nil {
		return c, err
	}
	return l.mask(c), nil
}

func (l *laggingResizeTarget) Preparer(ctx context.Context, targetID string) (target.Container, error) {
	c, err := l.Target.Preparer(ctx, targetID)
	if err != nil {
		return c, err
	}
	return l.mask(c), nil
}

func (l *laggingResizeTarget) Resize(ctx context.Context, id string, mb int) (target.Container, error) {
	c, err := l.Target.Resize(ctx, id, mb)
	if err != nil {
		return c, err
	}
	l.mu.Lock()
	l.unsettled[id]++
	l.resizes[id] = append(l.resizes[id], mb)
	l.mu.Unlock()
	c.GrantedMB = 0
	return c, nil
}

// settle confirms every container whose memory_generation did not move since
// the snapshot snap.
func (l *laggingResizeTarget) snapshot() map[string]int {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string]int, len(l.unsettled))
	for k, v := range l.unsettled {
		out[k] = v
	}
	return out
}

func (l *laggingResizeTarget) settleUnchanged(before map[string]int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, gen := range l.unsettled {
		if gen > 0 && before[id] == gen {
			l.unsettled[id] = 0
		}
	}
}

// 2026-12-18 (qits-4151): two concurrent pending steps on the same request
// container with different memory demands (960 MB vs 320 MB) must not shrink
// each other's Resize while waiting for the runner to confirm memory_generation.
func TestConcurrentPendingStepsDoNotShrinkEachOthersResize(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(4)
	ownVolumes(t, tgt)
	lag := newLaggingResizeTarget(f.broken.Target)
	f.broken.Target = lag

	// Give two automations, each at a commit of its own, different dependency step sizes (320 MB vs
	// 960 MB) so both become LEASED on the same request container at the same
	// time, directly reproducing the 2026-12-18 resize livelock.
	f.repo.Commit("ticket/qits-a", ".config/qits/release-steps.yml",
		"dependencies:\n  - name: deps\n    key: [deps.txt]\n    memory: 320\n    script: 'true'\n"+
			"build:\n  - name: build\n    memory: 320\n    script: 'true'\n")
	f.repo.Commit("ticket/qits-b", ".config/qits/release-steps.yml",
		"dependencies:\n  - name: deps\n    key: [deps.txt]\n    memory: 960\n    script: 'true'\n"+
			"build:\n  - name: build\n    memory: 1536\n    script: 'true'\n")
	r := f.open(requests.Pending, "ticket/qits-a", "ticket/qits-b")
	f.fold(r, requests.Folded, map[string]string{
		".config/qits/release-steps.yml": "dependencies:\n  - name: deps\n    key: [deps.txt]\n    memory: 640\n    script: 'true'\n" +
			"build:\n  - name: build\n    memory: 1536\n    script: 'true'\n",
	})
	f.automate(r.ID, "auto-a", f.repo.Head("ticket/qits-a"))
	f.automate(r.ID, "auto-b", f.repo.Head("ticket/qits-b"))

	// Drive passes; between passes, settle only containers whose generation
	// stayed stable across a full pass (matching a real runner catching up
	// only when Resize stops oscillating).
	deadline := time.Now().Add(30 * time.Second)
	for !f.all(r.ID, checkout.Ready)() {
		for _, s := range f.steps(r.ID) {
			if s.State.String() == apigen.ReleaseStepStateFailed.String() {
				t.Fatalf("step %s failed: %s", s.Step, detail(s.Detail))
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("request livelocked under lagging resize confirmation\nresizes: %+v\nsteps: %s", lag.resizes, f.describe())
		}
		snap := lag.snapshot()
		f.pass()
		lag.settleUnchanged(snap)
		time.Sleep(10 * time.Millisecond)
	}
	if len(lag.resizes) == 0 {
		t.Fatalf("expected resizes to be exercised")
	}
}

// depsOf is a steps file whose dependency step, run in the request's
// container, declares mb.
func depsOf(mb int) string {
	return fmt.Sprintf("dependencies:\n  - name: fetch\n    key: [deps.txt]\n    memory: %d\n    script: 'true'\n"+
		"build:\n  - name: build\n    memory: 100\n    script: 'true'\n", mb)
}

// asksOf are the MB of the resizes sent for container id.
func asksOf(calls []resizeCall, id string) []int {
	var out []int
	for _, c := range calls {
		if c.id == id {
			out = append(out, c.mb)
		}
	}
	return out
}

// Two commands that wait for memory in one container never take turns
// setting its ask to their own figure: the ask only grows, and pass after
// pass sends no resize at all. Before, each waiting command set the ask
// to its own figure on every pass, no limit was applied long enough for
// either to start, and each resize woke the next pass at once (qits-4153:
// from 2026-12-18 04:00Z no release step ran, and qits-release resized
// its containers 3 times a second). Once nothing runs, the passes send no
// resize either: the container already asks for what it holds.
func TestCommandsWaitingInOneContainerDoNotResizeItInTurn(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	tgt.Capacity = 2500
	f.repo.Commit("main", ".config/qits/release-steps.yml", depsOf(2100))
	f.repo.Commit("ticket/qits-1", ".config/qits/release-steps.yml", depsOf(2200))
	// The request's container waits for a target until both worktrees
	// are checked out, so both dependency steps wait in it at once.
	tgt.Queue = true
	r := f.open(requests.Pending, "ticket/qits-1")
	f.fold(r, requests.Folded, nil)
	f.automate(r.ID, "openapi", f.repo.Head("ticket/qits-1"))
	waits := func(what string) func() bool {
		return func() bool {
			if len(f.view(r.ID).Worktrees) != 2 {
				return false
			}
			for _, kind := range []string{apigen.ReleaseWorktreeKindFold.String(), apigen.ReleaseWorktreeKindAutomation.String()} {
				s := f.step(r.ID, kind, "fetch")
				if s.State.String() != apigen.ReleaseStepStateLeased.String() || !strings.Contains(detail(s.Detail), what) {
					return false
				}
			}
			return true
		}
	}
	f.until("both dependency steps wait for the container", waits("waits for a target"))
	f.until("the preparer holds nothing", idle(tgt))
	// 2000 MB free: neither dependency step fits.
	tgt.Take(500)
	tgt.Release()
	f.until("both dependency steps wait for memory", waits("MB of release memory"))
	cs := requestContainers(tgt)
	if len(cs) != 1 {
		t.Fatalf("request containers: %+v", cs)
	}
	id := cs[0].ID
	before := len(asksOf(f.broken.resizes(), id))
	for range 10 {
		f.pass()
	}
	asks := asksOf(f.broken.resizes(), id)
	if len(asks) != before || len(asks) > 2 {
		t.Fatalf("the waiting commands resized their container %d times, %d of them in 10 passes: %v",
			len(asks), len(asks)-before, asks)
	}
	for i := 1; i < len(asks); i++ {
		if asks[i] < asks[i-1] {
			t.Fatalf("a waiting command lowered its container's ask: %v", asks)
		}
	}

	tgt.Take(-500)
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	f.until("every container gives its memory back", idle(tgt))
	sent := len(f.broken.resizes())
	for range 5 {
		f.pass()
	}
	if calls := f.broken.resizes(); len(calls) != sent {
		t.Fatalf("passes over containers that hold what they ask resized them: %v", calls[sent:])
	}
}

package checkout_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// loseNode drops the node of request id mid-step (qits-3962): qits-system
// loses its volume with it, and every request container ends with its
// commands lost. The node's volume directory goes with it: the new one
// starts empty, and holds go, so the fetch passes there.
func (f *fixture) loseNode(id string) {
	f.t.Helper()
	key := f.view(id).Volume.WorkKey
	f.sys.lose(key)
	for _, c := range f.tgt.Requests() {
		f.tgt.Lose(c.ID)
	}
	fresh := f.t.TempDir()
	if err := os.WriteFile(filepath.Join(fresh, "go"), nil, 0o600); err != nil {
		f.t.Fatal(err)
	}
	f.sys.mu.Lock()
	f.sys.volume = fresh
	f.sys.mu.Unlock()
}

// A node that drops mid-build: the request moves to another node, its fold
// is checked out again there, and every step runs again from the first,
// as no output of the lost volume is kept. No step counts the loss as an
// attempt, and no command runs twice.
func TestANodeThatDropsMidBuildMovesTheRequest(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "while [ ! -f /workspace/go ]; do sleep 0.05; done")
	f.until("fetch runs", f.stepIs(id, "fetch", apigen.ReleaseStepStateRunning.String()))
	before := f.worktree(id, apigen.ReleaseWorktreeKindFold.String()).Generation
	f.loseNode(id)
	f.until("the request is ready", f.all(id, checkout.Ready))

	v := f.view(id).Volume
	if v.State.String() != apigen.ReleaseVolumeStateHeld.String() || v.TargetName == nil || *v.TargetName != "target-2" {
		t.Fatalf("the volume is not held on the online node: %+v", v)
	}
	f.sys.mu.Lock()
	releases, holds := len(f.sys.releases), len(f.sys.holds)
	f.sys.mu.Unlock()
	if releases != 1 || holds != 2 {
		t.Fatalf("purged %d, held %d times", releases, holds)
	}
	w := f.worktree(id, apigen.ReleaseWorktreeKindFold.String())
	if w.Generation <= before {
		t.Fatalf("the fold did not move: %d", w.Generation)
	}
	ran := 0
	for _, s := range f.steps(id) {
		if s.Generation != w.Generation {
			continue
		}
		// None counts the loss as an attempt. A check of the commit may be
		// kept (it read the commit, not the volume); what fills the volume
		// runs anew in the new one.
		if s.Attempt > 1 || s.State.String() != apigen.ReleaseStepStateSucceeded.String() && s.State.String() != apigen.ReleaseStepStateSkipped.String() {
			t.Fatalf("step %s: %s attempt %d %s\n%s", s.Step, s.State, s.Attempt, detail(s.Detail), f.describe())
		}
		if s.Step == "checkout" || s.Step == "fetch" || s.Step == "build" {
			if s.State.String() != apigen.ReleaseStepStateSucceeded.String() || strings.HasPrefix(detail(s.Detail), "Kept") {
				t.Fatalf("step %s did not run anew: %s %s\n%s", s.Step, s.State, detail(s.Detail), f.describe())
			}
			ran++
		}
	}
	if ran != 3 {
		t.Fatalf("%d of checkout, fetch, build ran anew\n%s", ran, f.describe())
	}
	seen := map[string]bool{}
	for _, r := range tgt.Ran() {
		key := r.ContainerID + "/" + r.ExecID
		if seen[key] {
			t.Fatalf("exec %s ran twice", key)
		}
		seen[key] = true
	}
}

// A volume lost while the request waits for its next step is found by the
// periodic ask: the request moves before any step is counted lost.
func TestALostVolumeIsFoundWithoutALostStep(t *testing.T) {
	f, _, id := pipelined(t, 2, "true")
	c := f.clock()
	f.until("the request is ready", f.all(id, checkout.Ready))
	key := f.view(id).Volume.WorkKey
	f.sys.lose(key)
	c.add(time.Minute)
	f.pass()
	v := f.view(id).Volume
	if v.State.String() == apigen.ReleaseVolumeStateHeld.String() && (v.TargetName == nil || *v.TargetName != "target-2") {
		t.Fatalf("the lost volume is still taken as held: %+v", v)
	}
	f.until("held on target-2", f.heldOnTarget2(id))
	// A done fold keeps its verdict: nothing of it runs again.
	if w := f.worktree(id, apigen.ReleaseWorktreeKindFold.String()); w.State.String() != checkout.Ready {
		t.Fatalf("%+v", w)
	}
}

// qits-4940: qits-system holds a volume and does not name its target. No step
// runs before the target is known, the hold is asked again, and it stays the
// one volume of the request.
func TestAVolumeWhoseTargetIsNotNamedIsAskedForAgain(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	f.sys.unnamed = 2
	r, _ := f.folded()
	for want := 1; want >= 0; want-- {
		f.pass()
		v := f.view(r.ID).Volume
		if v.State.String() != apigen.ReleaseVolumeStateCommissioning.String() || v.TargetName != nil || !strings.Contains(detail(v.Detail), "its node is not known yet") {
			t.Fatalf("%+v %s", v, detail(v.Detail))
		}
		if n := len(f.sys.leaseList()); n != 0 {
			t.Fatalf("%d leases", n)
		}
		if f.sys.unnamed != want {
			t.Fatalf("%d", f.sys.unnamed)
		}
		c.add(10 * time.Minute)
	}
	f.pass()
	v := f.view(r.ID).Volume
	if v.State.String() != apigen.ReleaseVolumeStateHeld.String() || v.TargetName == nil || *v.TargetName != "target-1" {
		t.Fatalf("%+v", v)
	}
	if len(f.sys.holds) != 1 || len(f.sys.releases) != 0 {
		t.Fatalf("held %v, purged %v", f.sys.holds, f.sys.releases)
	}

	// A request that ends before its volume's target is known leaves none.
	f.sys.unnamed = 1
	gone, _ := f.folded()
	f.pass()
	key := f.view(gone.ID).Volume.WorkKey
	if !slices.Contains(f.sys.holds, key) {
		t.Fatalf("%v", f.sys.holds)
	}
	f.setState(gone.ID, requests.Withdrawn, nil)
	c.add(10 * time.Minute)
	f.pass()
	if !slices.Contains(f.sys.releases, key) {
		t.Fatalf("%s is left behind: %v", key, f.sys.releases)
	}
}

// qits-4940: the periodic ask moves no request while the answer names no
// target, nor for one answer that names another; a second one says it is so.
func TestAHeldVolumeIsNotMovedOnAnUnclearAnswer(t *testing.T) {
	f, _, id := pipelined(t, 2, "true")
	c := f.clock()
	f.until("the request is ready", f.all(id, checkout.Ready))
	ask := func(unnamed, astray int) string {
		t.Helper()
		f.sys.mu.Lock()
		f.sys.unnamed, f.sys.astray, f.sys.checks = unnamed, astray, nil
		f.sys.mu.Unlock()
		c.add(time.Minute)
		f.pass()
		f.sys.mu.Lock()
		defer f.sys.mu.Unlock()
		if len(f.sys.checks) == 0 {
			t.Fatal("not asked")
		}
		return strings.Join(f.sys.releases, " ")
	}
	for _, unclear := range [][2]int{{1, 0}, {0, 1}, {0, 0}} {
		if purged := ask(unclear[0], unclear[1]); purged != "" {
			t.Fatalf("%v: purged %s", unclear, purged)
		}
	}
	if v := f.view(id).Volume; v.State.String() != apigen.ReleaseVolumeStateHeld.String() || *v.TargetName != "target-1" {
		t.Fatalf("%+v", v)
	}
	ask(0, 2)
	c.add(time.Minute)
	f.pass()
	f.sys.mu.Lock()
	defer f.sys.mu.Unlock()
	if len(f.sys.releases) != 1 {
		t.Fatalf("a volume that is elsewhere is not held anew: %v", f.sys.releases)
	}
}

// heldOnTarget2 says whether request id's volume is held anew, on the
// online target.
func (f *fixture) heldOnTarget2(id string) func() bool {
	return func() bool {
		v := f.view(id).Volume
		return v.State.String() == apigen.ReleaseVolumeStateHeld.String() && v.TargetName != nil && *v.TargetName == "target-2"
	}
}

// A volume lost after the release published: neither the publish nor its
// image runs again, even when the release worktree moves again on the new
// volume; the phase passes with what was published.
func TestAPassedPublishIsNotRepeatedOnANewVolume(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	r, rel := imageAndPackageRelease(t, f)
	id := f.untilImageLease(r, rel, "")
	code0 := 0
	f.sys.set(id, system.Exited, &code0, false)
	if out := f.publishUntil(r, rel); out.State != requests.PhasePassed {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
	publishes, images := f.publishLeases(), len(f.imageLeases())
	f.sys.lose(f.view(r.ID).Volume.WorkKey)
	c.add(time.Minute)
	f.until("held on target-2", f.heldOnTarget2(r.ID))
	// Its worktree moves again on the new volume, as a rerun moves it.
	if err := f.s.Republish(f.ctx, r.ID, rel.Version); err != nil {
		t.Fatal(err)
	}
	out := f.publishUntil(r, rel)
	if out.State != requests.PhasePassed || len(out.Published) != 2 {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
	if f.publishLeases() != publishes || len(f.imageLeases()) != images {
		t.Fatalf("published %d→%d, images %d→%d\n%s", publishes, f.publishLeases(), images, len(f.imageLeases()), f.describe())
	}
	if st := f.publishStep(r); st.State.String() != apigen.ReleaseStepStateSkipped.String() || !strings.Contains(detail(st.Detail), "published at this commit already") {
		t.Fatalf("%+v\n%s", st, f.describe())
	}
}

// A node that drops while the release publishes: the release worktree
// moves to the new volume and runs again; its image, built and pushed
// already, is not built again, and the publish runs once more and passes.
func TestABuiltImageIsNotBuiltAgainOnANewVolume(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	r, rel := imageAndPackageRelease(t, f)
	// The publish waits until the node is gone.
	gate := filepath.Join(t.TempDir(), "go")
	shim := "#!/bin/sh\nif [ \"$1\" = publish-artifacts ]; then\n" +
		"  while [ ! -f " + gate + " ]; do sleep 0.05; done\n" +
		"  echo \"$QITS_STEP_NONCE \"'qits-release-publish: {\"artifacts\":[{\"id\":\"a1\",\"type\":\"go\",\"name\":\"qits-x\",\"version\":\"" + relGo + "\",\"outcome\":\"published\"}]}'\n" +
		"  exit 0\nfi\nexec " + filepath.Join(binDir(t), "qits-release-service") + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(f.sys.shim, "qits-release-service"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	id := f.untilImageLease(r, rel, "")
	code0 := 0
	f.sys.set(id, system.Exited, &code0, false)
	f.until("the publish runs", func() bool {
		if _, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
			t.Fatal(err)
		}
		return f.publishStep(r).State.String() == apigen.ReleaseStepStateRunning.String()
	})
	publishes, images := f.publishLeases(), len(f.imageLeases())
	f.sys.lose(f.view(r.ID).Volume.WorkKey)
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c.add(time.Minute)
	out := f.publishUntil(r, rel)
	if out.State != requests.PhasePassed || len(out.Published) != 2 {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
	if !f.heldOnTarget2(r.ID)() {
		t.Fatalf("%+v", f.view(r.ID).Volume)
	}
	if len(f.imageLeases()) != images || f.publishLeases() != publishes+1 {
		t.Fatalf("images %d→%d, publishes %d→%d\n%s", images, len(f.imageLeases()), publishes, f.publishLeases(), f.describe())
	}
	if st := f.publishStep(r); st.State.String() != apigen.ReleaseStepStateSucceeded.String() || st.Attempt > 1 {
		t.Fatalf("%+v\n%s", st, f.describe())
	}
}

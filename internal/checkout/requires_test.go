package checkout_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// qits-4173: a repository whose release.yml says requires: [kvm] asks it
// on every RELEASE lease of its request: each step's lease without the
// pipeline runner, and the request's container with it.
func TestRequiresGoesOnEveryLeaseOfTheRequest(t *testing.T) {
	parallel(t)
	t.Run("step leases", func(t *testing.T) {
		f := newFixture(t)
		f.sys.reportsOn(map[string][]string{"target-1": {"kvm"}})
		f.repo.Commit("main", ".config/qits/release.yml", "requires: [kvm]\n"+releaseYML)
		r := f.open(requests.Pending)
		f.fold(r, requests.Folded, nil)
		f.until("a step lease is asked for", func() bool { return len(f.sys.leaseList()) > 0 })
		got := f.sys.leaseList()
		if len(got) == 0 {
			t.Fatal("no lease was asked for")
		}
		for _, l := range got {
			if !slices.Equal(l.Requires, []string{"kvm"}) {
				t.Fatalf("a step lease without requires: %+v", l)
			}
		}
	})
	t.Run("the request's container", func(t *testing.T) {
		f := newFixture(t)
		tgt := f.usePipeline(2)
		f.sys.reportsOn(map[string][]string{"target-1": {"kvm"}})
		f.repo.Commit("main", ".config/qits/release.yml", "requires: [kvm]\n"+releaseYML)
		r := f.open(requests.Pending)
		f.fold(r, requests.Folded, nil)
		f.until("the worktree is ready", f.all(r.ID, checkout.Ready))
		specs := tgt.Specs()
		if len(specs) == 0 {
			t.Fatal("no container was asked for")
		}
		for _, s := range specs {
			if !slices.Equal(s.Requires, []string{"kvm"}) {
				t.Fatalf("a container without requires: %+v", s)
			}
		}
	})
	t.Run("none declared", func(t *testing.T) {
		f := newFixture(t)
		r := f.open(requests.Pending)
		f.fold(r, requests.Folded, nil)
		f.until("a step lease is asked for", func() bool { return len(f.sys.leaseList()) > 0 })
		for _, l := range f.sys.leaseList() {
			if l.Requires != nil {
				t.Fatalf("a step lease with requires: %+v", l)
			}
		}
	})
}

// reportsOn lets the fake's nodes report capabilities (qits-4173), in
// its holds and in its rooms.
func (f *fakeSystem) reportsOn(reports map[string][]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reports = reports
	if rooms := f.rooms; rooms != nil {
		f.rooms = func(imageBuild bool) []system.Room {
			out := rooms(imageBuild)
			for i := range out {
				out[i].Capabilities = reports[out[i].TargetID]
			}
			return out
		}
	}
}

// requiresOf is what the holds of key asked last.
func (f *fakeSystem) requiresOf(key string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requires[key]
}

// qits-4173: a request whose release.yml requires kvm asks its work
// volume only of a target that reports it. While none connected does, it
// waits unprovisioned, saying so, and asks no lease; once one does, it is
// held there and its steps run.
func TestARequestThatRequiresKvmWaitsForATargetThatReportsIt(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	f.repo.Commit("main", ".config/qits/release.yml", "requires: [kvm]\n"+releaseYML)
	r, _ := f.folded()
	f.pass()
	f.pass()
	v := f.view(r.ID).Volume
	want := "No connected release target reports kvm, which .config/qits/release.yml requires; this one waits for one."
	if v == nil || v.State.String() != apigen.ReleaseVolumeStateCommissioning.String() || v.Detail == nil || *v.Detail != want {
		t.Fatalf("%+v %s", v, detail(v.Detail))
	}
	if !slices.Equal(f.sys.requiresOf(v.WorkKey), []string{"kvm"}) {
		t.Fatalf("the hold asked %v", f.sys.requiresOf(v.WorkKey))
	}
	if n := len(f.sys.leaseList()); n != 0 {
		t.Fatalf("%d leases were asked for a request no target can run", n)
	}
	// It waits in the queue meanwhile (qits-4151): its release timer pauses.
	waits, err := f.q.QueueWaitsOf(f.ctx, []string{r.ID})
	if err != nil || len(waits) != 1 || waits[0].EndedAt != nil {
		t.Fatalf("%v %+v", err, waits)
	}
	f.sys.reportsOn(map[string][]string{"target-2": {"kvm"}})
	c.add(time.Minute)
	f.until("the volume is held", func() bool { return f.view(r.ID).Volume.State.String() == apigen.ReleaseVolumeStateHeld.String() })
	if got := f.view(r.ID).Volume.TargetName; got == nil || *got != "target-2" {
		t.Fatalf("held on %v", got)
	}
	f.until("a step lease is asked for", func() bool { return len(f.sys.leaseList()) > 0 })
}

// qits-4173: a request that requires nothing is not held up by one that
// waits for a target that reports kvm.
func TestARequestWaitingForKvmHoldsNoOtherUp(t *testing.T) {
	f := newFixture(t)
	f.clock()
	f.repo.Commit("main", ".config/qits/release.yml", "requires: [kvm]\n"+releaseYML)
	kvm, _ := f.folded()
	f.repo.Commit("main", ".config/qits/release.yml", releaseYML)
	plain, _ := f.folded()
	f.pass()
	f.pass()
	if v := f.view(kvm.ID).Volume; v.State.String() != apigen.ReleaseVolumeStateCommissioning.String() {
		t.Fatalf("%+v", v)
	}
	if v := f.view(plain.ID).Volume; v.State.String() != apigen.ReleaseVolumeStateHeld.String() {
		t.Fatalf("%+v %s", v, detail(v.Detail))
	}
}

// qits-4173: a move goes only to a node that reports what the request
// requires: one chosen by most room skips a node that does not, and one
// named that does not is refused, with force too.
func TestARequestThatRequiresKvmMovesOnlyToANodeThatReportsIt(t *testing.T) {
	f := newFixture(t)
	onNodes(t, f, 2)
	f.clock()
	f.sys.reportsOn(map[string][]string{"target-1": {"kvm"}, "target-3": {"kvm"}})
	f.repo.Commit("main", ".config/qits/release.yml", "requires: [kvm]\n"+releaseYML)
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	if got := f.view(r.ID).Volume.TargetName; got == nil || *got != "target-1" {
		t.Fatalf("held on %v", got)
	}
	for _, force := range []bool{false, true} {
		_, err := f.s.Relocate(f.ctx, r.ID, "laptop", force, names{})
		if !errors.Is(err, checkout.ErrNotMovable) || !strings.Contains(err.Error(), "laptop does not report kvm") {
			t.Fatalf("a move by name to a node without kvm (force %v): %v", force, err)
		}
	}
	// laptop and ws-proof have as much room; laptop would come first by name.
	got, err := f.s.Relocate(f.ctx, r.ID, "", false, names{})
	if err != nil || got.To != "ws-proof" {
		t.Fatalf("%+v, %v", got, err)
	}
	f.until("moved", func() bool {
		v := f.view(r.ID).Volume
		return v.State.String() == apigen.ReleaseVolumeStateHeld.String() && v.TargetName != nil && *v.TargetName == "target-3"
	})
	if !slices.Equal(f.sys.requiresOf(f.view(r.ID).Volume.WorkKey), []string{"kvm"}) {
		t.Fatal("the move's hold asked no requires")
	}
}

// kvmAndPlain opens a request that requires kvm and, behind it, n that
// require nothing.
func (f *fixture) kvmAndPlain(n int) (kvm string, plain []string) {
	f.t.Helper()
	f.repo.Commit("main", ".config/qits/release.yml", "requires: [kvm]\n"+releaseYML)
	r, _ := f.folded()
	f.repo.Commit("main", ".config/qits/release.yml", releaseYML)
	for range n {
		p, _ := f.folded()
		plain = append(plain, p.ID)
	}
	return r.ID, plain
}

// qits-4378: only the laptop (target-2) reports kvm, and it is full. The
// request that requires kvm waits for it, saying so, and holds up no request
// behind it that ws-proof has a place for. The laptop's next place is its own.
func TestARequestWaitingForAFullKvmNodeHoldsOnlyThatNodeUp(t *testing.T) {
	f := newFixture(t)
	onNodes(t, f, 2)
	f.clock()
	f.sys.reportsOn(map[string][]string{"target-2": {"kvm"}})
	f.sys.bound(on(0, 0, 1))
	kvm, plain := f.kvmAndPlain(2)
	f.pass()
	if at := f.heldOn(plain[0]); at != "target-3" {
		t.Fatalf("the request behind is on %q: %+v", at, f.view(plain[0]).Volume)
	}
	want := "Every release target that reports kvm runs as many requests as it can at once; this one waits for a place."
	if v := f.view(kvm).Volume; v.State.String() != apigen.ReleaseVolumeStateCommissioning.String() || detail(v.Detail) != want {
		t.Fatalf("%+v %s", v, detail(v.Detail))
	}
	if at := f.heldOn(plain[1]); at != "" {
		t.Fatalf("held on the full %s", at)
	}
	waits, err := f.q.QueueWaitsOf(f.ctx, []string{kvm, plain[1]})
	if err != nil || len(waits) != 2 || waits[0].EndedAt != nil || waits[1].EndedAt != nil {
		t.Fatalf("%v %+v", err, waits)
	}
	f.sys.bound(on(0, 1, 1))
	f.pass()
	if at := f.heldOn(kvm); at != "target-2" {
		t.Fatalf("the first request is not on its node: %+v", f.view(kvm).Volume)
	}
	if at := f.heldOn(plain[1]); at != "" {
		t.Fatalf("a request behind is on %s", at)
	}
}

// qits-5342: when a request behind one that waits is given its node here, it is the one with
// the least work for its size, as a hold that names no node takes, not the one with the most
// free memory.
func TestARequestBehindOneThatWaitsGoesWhereTheLeastWorkIs(t *testing.T) {
	f := newFixture(t)
	onNodes(t, f, 2)
	f.clock()
	f.sys.reportsOn(map[string][]string{"target-2": {"kvm"}})
	f.sys.bound(on(1, 0, 1))
	f.sys.rooms = func(bool) []system.Room {
		return []system.Room{
			{TargetID: "target-1", Name: "workstation", FreeMB: 25000, Work: 4, CPUs: 24},
			{TargetID: "target-2", Name: "laptop", FreeMB: 5000, CPUs: 12, Capabilities: []string{"kvm"}},
			{TargetID: "target-3", Name: "ws-proof", FreeMB: 17000, CPUs: 12},
		}
	}
	_, plain := f.kvmAndPlain(1)
	f.pass()
	if at := f.heldOn(plain[0]); at != "target-3" {
		t.Fatalf("the request behind is on %q: %+v", at, f.view(plain[0]).Volume)
	}
}

// qits-4378: a place that frees on the laptop within the pass, after the
// request that waits for it was refused, goes to no request behind it: not to
// one that could run anywhere, nor to one that requires kvm too.
func TestNoRequestBehindTakesThePlaceTheKvmRequestWaitsFor(t *testing.T) {
	f := newFixture(t)
	onNodes(t, f, 2)
	f.clock()
	f.sys.reportsOn(map[string][]string{"target-2": {"kvm"}})
	f.sys.bound(on(0, 0, 0))
	kvm, plain := f.kvmAndPlain(1)
	f.repo.Commit("main", ".config/qits/release.yml", "requires: [kvm]\n"+releaseYML)
	later, _ := f.folded()
	f.sys.mu.Lock()
	f.sys.refused = func() { f.sys.places = on(0, 1, 0) }
	f.sys.mu.Unlock()
	f.pass()
	for _, id := range []string{plain[0], later.ID} {
		if at := f.heldOn(id); at != "" {
			t.Fatalf("request %s, behind the one that waits, took the place on %s", id, at)
		}
	}
	f.pass()
	if at := f.heldOn(kvm); at != "target-2" {
		t.Fatalf("%+v", f.view(kvm).Volume)
	}
}

// qits-4378: while every node is full, a pass asks qits-system for one hold,
// and reads the room once more when a request that requires kvm is ahead of
// one that does not, however many wait.
func TestAFullPlatformIsNotAskedForEachWaitingRequest(t *testing.T) {
	parallel(t)
	for _, c := range []struct {
		name         string
		kvm, plain   int
		holds, rooms int
	}{{"none requires", 0, 5, 1, 0}, {"the first two require kvm", 2, 4, 1, 1}, {"all require kvm", 5, 0, 1, 0}} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			onNodes(t, f, 2)
			f.clock()
			f.sys.reportsOn(map[string][]string{"target-2": {"kvm"}})
			f.sys.bound(on(0, 0, 0))
			f.repo.Commit("main", ".config/qits/release.yml", "requires: [kvm]\n"+releaseYML)
			for range c.kvm {
				f.folded()
			}
			f.repo.Commit("main", ".config/qits/release.yml", releaseYML)
			for range c.plain {
				f.folded()
			}
			f.pass()
			f.sys.mu.Lock()
			f.sys.refusals, f.sys.roomReads = 0, 0
			f.sys.mu.Unlock()
			if err := checkout.Volumes(f.s, f.ctx); err != nil {
				t.Fatal(err)
			}
			f.sys.mu.Lock()
			defer f.sys.mu.Unlock()
			if f.sys.refusals != c.holds || f.sys.roomReads != c.rooms {
				t.Fatalf("%d holds and %d reads of the room, not %d and %d", f.sys.refusals, f.sys.roomReads, c.holds, c.rooms)
			}
		})
	}
}

package checkout_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// qits-4173: a repository whose release.yml says requires: [kvm] asks it
// on every RELEASE lease of its request: each step's lease without the
// pipeline runner, and the request's container with it.
func TestRequiresGoesOnEveryLeaseOfTheRequest(t *testing.T) {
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
	if v == nil || v.State != checkout.VolumeCommissioning || v.Detail == nil || *v.Detail != want {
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
	f.until("the volume is held", func() bool { return f.view(r.ID).Volume.State == checkout.VolumeHeld })
	if got := f.view(r.ID).Volume.TargetID; got == nil || *got != "target-2" {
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
	if v := f.view(kvm.ID).Volume; v.State != checkout.VolumeCommissioning {
		t.Fatalf("%+v", v)
	}
	if v := f.view(plain.ID).Volume; v.State != checkout.VolumeHeld {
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
	if got := f.view(r.ID).Volume.TargetID; got == nil || *got != "target-1" {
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
		return v.State == checkout.VolumeHeld && v.TargetID != nil && *v.TargetID == "target-3"
	})
	if !slices.Equal(f.sys.requiresOf(f.view(r.ID).Volume.WorkKey), []string{"kvm"}) {
		t.Fatal("the move's hold asked no requires")
	}
}

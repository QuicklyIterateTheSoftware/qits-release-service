package checkout_test

import (
	"slices"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// qits-4173: a repository whose release.yml says requires: [kvm] asks it
// on every RELEASE lease of its request: each step's lease without the
// pipeline runner, and the request's container with it.
func TestRequiresGoesOnEveryLeaseOfTheRequest(t *testing.T) {
	t.Run("step leases", func(t *testing.T) {
		f := newFixture(t)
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

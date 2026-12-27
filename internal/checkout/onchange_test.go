package checkout_test

import (
	"sync/atomic"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// The live streams (internal/feed) hear of every write a page shows, those
// that are no event on qits-events too, and of nothing when a pass changes
// nothing.
func TestEachWriteIsAChange(t *testing.T) {
	f := newFixture(t)
	var n atomic.Int64
	f.s.OnChange = func() { n.Add(1) }
	changes := func(what string, do func()) {
		t.Helper()
		n.Store(0)
		do()
		if n.Load() == 0 {
			t.Errorf("%s is no change", what)
		}
	}
	var id string
	changes("a volume, a plan and the first steps", func() { r, _ := f.building(); id = r.ID })
	changes("a step that asks for its lease again", func() {
		f.sys.set(f.leaseOf(f.step(id, fold, "build")), system.Ended, nil, false)
		f.until("the build step runs again", func() bool {
			s := f.step(id, fold, "build")
			return s.Attempt > 1 && s.LeaseID != nil
		})
	})
	n.Store(0)
	for range 3 {
		f.pass()
	}
	if got := n.Load(); got != 0 {
		t.Errorf("three passes over a step that waits were %d changes", got)
	}
	changes("a request withdrawn", func() { f.setState(id, requests.Withdrawn, nil); f.pass() })
}

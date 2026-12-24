package checkout_test

import (
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// waiting lets a lease wait at qits-system, saying for what.
func (f *fakeSystem) waiting(id, detail string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.leases[id]
	l.State, l.Detail = system.Queued, detail
}

// A step's lease that waits in the queue, for its turn, a target or room,
// is stored as a queue wait; a wait for its own provisioning ends it, and
// so does the grant (qits-3996).
func TestAStepsQueueWaitsAreStored(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	r, _ := f.folded()
	f.pass()
	f.pass()
	lease := f.leaseOf(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"))
	asked := c.now().Truncate(time.Microsecond)
	// Asked for and queued: it waits for its turn, then for room.
	c.add(30 * time.Minute)
	f.sys.waiting(lease, "no target has 2000 MB of release memory free")
	f.pass()
	c.add(5 * time.Minute)
	f.sys.waiting(lease, "the preparer is updating to a newer image; this step waits")
	f.pass()
	c.add(2 * time.Minute)
	f.sys.waiting(lease, "the target runs as many commands as it may; this one waits for its turn")
	f.pass()
	c.add(4 * time.Minute)
	f.sys.set(lease, system.Granted, nil, false)
	f.pass()
	waits, err := f.q.QueueWaitsOf(f.ctx, []string{r.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(waits) != 2 || waits[0].EndedAt == nil || waits[1].EndedAt == nil {
		t.Fatalf("%+v", waits)
	}
	first, second := waits[0], waits[1]
	if !first.StartedAt.Equal(asked) || first.EndedAt.Sub(first.StartedAt) != 35*time.Minute ||
		!second.StartedAt.Equal(asked.Add(37*time.Minute)) || second.EndedAt.Sub(second.StartedAt) != 4*time.Minute {
		t.Fatalf("asked %s: %+v %+v", asked, first, second)
	}
}

func TestWhatWaitsInTheQueue(t *testing.T) {
	for detail, want := range map[string]bool{
		"": true,
		"no target has 2000 MB of release memory free":                                   true,
		"no target has a free RELEASE slot":                                              true,
		"its container waits for a target":                                               true,
		"the preparer runs 2 commands; this one waits for its turn":                      true,
		"the target runs as many commands as it may; this one waits for its turn":        true,
		"target workstation is not connected":                                            true,
		"the preparer runs another command of this request; this one waits for its turn": false,
		"its container waits for 320 MB of release memory: waits to grow to 320 MB of release memory: target ws-proof has 11040 of 20000 MB of release memory free, but 17656 MB of it go first to what was asked before; this waits for 192": true,
		"its container waits for 960 MB of release memory: waits to grow to 960 MB of release memory: target workstation's CPUs are busy (load 25.0 on 24 cores); this waits for one to be free":                                              true,
		"target workstation's CPUs are busy (load 25.0 on 24 cores); this waits for one to be free":                                                                                                                                           true,
		"target workstation is in maintenance": true,
		"its node holds as many requests as it builds at once; the request moves to a node with a free place, or waits in the queue for one": true,
		"its container waits for 3000 MB of release memory":                         false,
		"the preparer is updating to a newer image; this step waits":                false,
		"the request's container runs another image; this step waits until it ends": false,
		"the target cannot start the command yet; it waits: no directory":           false,
	} {
		if got := checkout.InQueue(detail); got != want {
			t.Errorf("%q: %v, want %v", detail, got, want)
		}
	}
}

// A request waiting unprovisioned in the queue (initially when every target is
// busy, or behind another queued request) records a request-level queue wait
// that ends once a target holds its volume (qits-4151).
func TestUnprovisionedVolumeQueueWaitsAreStored(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	f.sys.holdErr = system.ErrTargetsBusy
	first, _ := f.folded()
	second, _ := f.folded()
	opened := c.now().Truncate(time.Microsecond)
	// First pass: first hits ErrTargetsBusy and second sits behind it; both
	// open a request-level queue wait.
	f.pass()
	c.add(12 * time.Minute)
	f.sys.holdErr = nil
	f.pass()

	waits, err := f.q.QueueWaitsOf(f.ctx, []string{first.ID, second.ID})
	if err != nil {
		t.Fatal(err)
	}
	var closed []time.Duration
	for _, w := range waits {
		if w.EndedAt != nil {
			if !w.StartedAt.Equal(opened) {
				t.Fatalf("opened %s: got %+v", opened, w)
			}
			closed = append(closed, w.EndedAt.Sub(w.StartedAt))
		}
	}
	if len(closed) != 2 || closed[0] != 12*time.Minute || closed[1] != 12*time.Minute {
		t.Fatalf("expected two 12m closed volume queue waits, got closed=%v all=%+v", closed, waits)
	}
}

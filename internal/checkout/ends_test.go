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
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// leftLeases puts leases of the request's volume qits-system still lists
// after its steps ended: its container's, EXITED, and a step's, FAILED.
func leftLeases(f *fixture, key string) []string {
	f.sys.add(system.Lease{ID: "container-1", OwnerRef: key + "-c1", WorkKey: key, State: system.Exited, SlotType: "RELEASE"})
	f.sys.add(system.Lease{ID: "step-left", OwnerRef: "step-999-1", WorkKey: key, State: system.Failed, SlotType: "RELEASE"})
	return []string{"container-1", "step-left"}
}

// untilReleased passes, the clock going on, until the request's volume is
// let go.
func (f *fixture) untilReleased(c *clock, id string) {
	f.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for f.view(id).Volume.State.String() != apigen.ReleaseVolumeStateReleased.String() {
		if time.Now().After(deadline) {
			ls, _ := f.sys.OwnLeases(f.ctx)
			f.t.Fatalf("the volume never went: %s\nleases: %+v\n%s", detail(f.view(id).Volume.Detail), ls, f.describe())
		}
		f.pass()
		c.add(time.Minute)
		time.Sleep(20 * time.Millisecond)
	}
}

// A withdrawn request ends every lease on its volume, whatever its owner
// ref and state, an EXITED container lease too, and its volume is purged
// (qits-3998: qlana-rr-50 kept its volume behind an EXITED lease).
func TestAWithdrawnRequestEndsEveryLeaseAndPurgesItsVolume(t *testing.T) {
	f := newFixture(t)
	f.usePipeline(2)
	c := f.clock()
	f.sys.inUse = true
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	key := f.view(r.ID).Volume.WorkKey
	left := leftLeases(f, key)
	f.setState(r.ID, requests.Withdrawn, nil)
	f.untilReleased(c, r.ID)
	for _, id := range left {
		if f.sys.ended[id] == "" {
			t.Fatalf("lease %s was not ended: %v", id, f.sys.ended)
		}
	}
}

// A REJECTED request with nothing of it to run lets its volume go: its
// leases end and the volume is purged, and its worktrees keep their
// verdicts (qits-3998). One whose step still runs keeps it until that step
// ended. A rerun holds a new volume, and the build runs there.
func TestARejectedRequestLetsItsVolumeGoUntilItRunsAgain(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	c := f.clock()
	f.sys.inUse = true
	gate := filepath.Join(t.TempDir(), "go")
	f.repo.Commit("main", ".config/qits/release-steps.yml", "build:\n"+
		"  - name: fetch\n    memory: 1\n    script: 'echo build-ran; while [ ! -f "+gate+" ]; do sleep 0.05; done'\n")
	r, _ := f.folded()
	f.until("fetch runs", f.stepIs(r.ID, "fetch", apigen.ReleaseStepStateRunning.String()))
	// Rejected while its step runs (an approver declined it): it keeps its
	// volume, and the step is not cut.
	f.setState(r.ID, requests.Rejected, nil)
	for range 3 {
		f.pass()
		c.add(time.Minute)
	}
	if v := f.view(r.ID).Volume; v.State.String() != apigen.ReleaseVolumeStateHeld.String() {
		t.Fatalf("a rejected request let its volume go while its step ran: %+v", v)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	key := f.view(r.ID).Volume.WorkKey
	left := leftLeases(f, key)
	f.untilReleased(c, r.ID)
	for _, id := range left {
		if f.sys.ended[id] == "" {
			t.Fatalf("lease %s was not ended: %v", id, f.sys.ended)
		}
	}
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); w.State.String() != checkout.Ready {
		t.Fatalf("the rejected request's fold lost its verdict: %+v", w)
	}
	// Nothing of it runs: the volume stays gone.
	for range 3 {
		f.pass()
		c.add(time.Minute)
	}
	if v := f.view(r.ID).Volume; v.State.String() != apigen.ReleaseVolumeStateReleased.String() {
		t.Fatalf("%+v", v)
	}
	// A rerun owes it a volume again, held anew, and the build runs there.
	holds := len(f.sys.holds)
	if err := f.s.Rerun(f.ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	f.until("held anew", func() bool {
		v := f.view(r.ID).Volume
		return v.State.String() == apigen.ReleaseVolumeStateHeld.String() && len(f.sys.holds) > holds
	})
	f.until("the fold is ready again", f.all(r.ID, checkout.Ready))
	runs := 0
	for _, x := range tgt.Ran() {
		if strings.Contains(x.Script, "build-ran") {
			runs++
		}
	}
	if runs != 2 {
		t.Fatalf("the build ran %d times, want 2 (once, then on the rerun)", runs)
	}
}

// qits-4285 criterion 3: every image layout of a request, and every push
// snapshot, lies on its own work volume (.qits-images and
// git/.qits-image-push), so they go when the request ends: WITHDRAWN,
// OBSOLETE or FINALIZED, its volume is purged, whatever an image left
// there, and a REJECTED one with nothing to run lets it go too
// (TestARejectedRequestLetsItsVolumeGoUntilItRunsAgain).
func TestEveryImageLayoutOfAnEndedRequestGoesWithItsVolume(t *testing.T) {
	parallel(t)
	for _, state := range []string{requests.Withdrawn, requests.Obsolete, requests.Finalized} {
		t.Run(state, func(t *testing.T) {
			f := newFixture(t)
			tgt := ownPipeline(t, f)
			c := f.clock()
			f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
			r, _ := f.folded()
			f.until("the request is ready", f.all(r.ID, checkout.Ready))
			key := f.view(r.ID).Volume.WorkKey
			root := tgt.Volume(key)
			for _, p := range []string{
				checkout.ImageLayout("img-0123456789abcdef") + "/index.json",
				checkout.ImageLayout("img-fedcba9876543210") + "/blobs/sha256/0123",
				"git/.qits-image-push/push.abc123/layout/index.json",
			} {
				write(t, filepath.Join(root, p), "{}")
			}
			f.setState(r.ID, state, nil)
			f.untilReleased(c, r.ID)
			if !slices.Contains(f.sys.releases, key) {
				t.Fatalf("the volume %s holding the image layouts was not purged: %v", key, f.sys.releases)
			}
		})
	}
}

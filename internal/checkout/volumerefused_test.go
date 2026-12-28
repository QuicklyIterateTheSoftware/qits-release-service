package checkout_test

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// refusedVolume is a request whose fold's checkout its preparer's step daemon
// cannot enter because the node does not bind the request's volume there, until the volume is purged or there is
// set. starved has the preparer wait for release memory.
type refusedVolume struct {
	*fixture
	c              *clock
	id             string
	starved, there atomic.Bool
	refusals       atomic.Int32
}

func newRefusedVolume(t *testing.T) *refusedVolume {
	t.Helper()
	f := newFixture(t)
	f.usePipeline(2)
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	v := &refusedVolume{fixture: f, c: f.clock()}
	f.broken.mu.Lock()
	f.broken.starved = v.starved.Load
	f.broken.unheld = func(string) bool {
		if v.there.Load() || v.purges() > 0 {
			return false
		}
		v.refusals.Add(1)
		return true
	}
	f.broken.mu.Unlock()
	r, _ := f.folded()
	v.id = r.ID
	f.until("the fold's checkout is refused", func() bool { return v.refusals.Load() > 0 })
	return v
}

func (v *refusedVolume) purges() int {
	v.sys.mu.Lock()
	defer v.sys.mu.Unlock()
	return len(v.sys.releases)
}

func (v *refusedVolume) says() string {
	return detail(v.step(v.id, apigen.ReleaseWorktreeKindFold.String(), "checkout").Detail)
}

const (
	saysRefused = "is not held on this target"
	saysMemory  = "of release memory"
)

// The live case (qits-4724, workstation on 2026-12-22 from 12:08:07Z): the
// step's text alternates every 10 s between its node's refusal and the wait
// for release memory. The volume is held anew after volumePatience all the
// same, also when the service restarts meanwhile, and not before.
func TestAVolumeRefusedUnderAChangingTextIsHeldAnew(t *testing.T) {
	v := newRefusedVolume(t)
	began, changes, last := v.c.now(), 0, v.says()
	for i := 1; v.purges() == 0; i++ {
		if v.c.now().Sub(began) > 6*time.Minute {
			t.Fatalf("not held anew after 6 minutes and %d changes of the text:%s", changes, v.describe())
		}
		v.c.add(10 * time.Second)
		v.starved.Store(i%2 == 1)
		if i == 12 {
			v.restart()
		}
		v.pass()
		if v.purges() == 0 {
			if s := v.says(); s != last {
				changes, last = changes+1, s
			}
		}
	}
	if took := v.c.now().Sub(began); took < checkout.VolumePatience {
		t.Fatalf("held anew after %s", took)
	}
	if changes < 6 {
		t.Fatalf("the text changed only %d times", changes)
	}
	v.starved.Store(false)
	v.until("the request is ready", v.all(v.id, checkout.Ready))
}

// A step refused before this version stored when: the refusal began when its
// text was stored, so the version that is deployed over it holds the volume
// anew as soon as the patience is over.
func TestARefusalFromBeforeTheColumnCountsFromItsText(t *testing.T) {
	v := newRefusedVolume(t)
	v.until("the step says so", func() bool { return strings.Contains(v.says(), saysRefused) })
	if _, err := v.s.DB.Exec(v.ctx, "update release_step_run set volume_refused_at = null"); err != nil {
		t.Fatal(err)
	}
	v.c.add(checkout.VolumePatience + time.Second)
	v.restart()
	v.until("the volume is held anew", func() bool { return v.purges() == 1 })
	v.until("the request is ready", v.all(v.id, checkout.Ready))
}

// A step refused once that then waits for release memory is not known to be
// refused still: its volume stays, however long the memory takes, and the
// time it was refused is forgotten once its command starts.
func TestAStepRefusedOnceThatWaitsForMemoryKeepsItsVolume(t *testing.T) {
	v := newRefusedVolume(t)
	v.there.Store(true)
	v.starved.Store(true)
	for range 40 {
		v.c.add(20 * time.Second)
		v.pass()
	}
	if v.purges() != 0 || !strings.Contains(v.says(), saysMemory) {
		t.Fatalf("%d purges:%s", v.purges(), v.describe())
	}
	run := v.step(v.id, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	if row, err := v.q.GetStepRun(v.ctx, run.ID); err != nil || row.VolumeRefusedAt == nil {
		t.Fatalf("%+v %v", row, err)
	}
	v.starved.Store(false)
	v.until("the request is ready", v.all(v.id, checkout.Ready))
	if row, err := v.q.GetStepRun(v.ctx, run.ID); err != nil || row.VolumeRefusedAt != nil || row.Attempt != 1 {
		t.Fatalf("%+v %v", row, err)
	}
	if v.purges() != 0 {
		t.Fatal("its volume was held anew")
	}
}

// A refused command is tried on every pass at first, as its node makes the
// directory within seconds, and then only now and then: it asks for no memory
// and no start in between.
func TestARefusedCommandIsTriedLessOften(t *testing.T) {
	parallel(t)
	t.Run("the volume comes within seconds", func(t *testing.T) {
		v := newRefusedVolume(t)
		for range 5 {
			v.c.add(2 * time.Second)
			v.pass()
		}
		if n := v.refusals.Load(); n < 6 {
			t.Fatalf("tried %d times", n)
		}
		v.there.Store(true)
		v.c.add(time.Second)
		v.pass()
		if s := v.step(v.id, apigen.ReleaseWorktreeKindFold.String(), "checkout"); s.StartedAt == nil {
			t.Fatalf("not started on the next pass: %+v", s)
		}
	})
	t.Run("the refusal lasts", func(t *testing.T) {
		v := newRefusedVolume(t)
		v.c.add(checkout.RefusedQuick)
		v.pass()
		before := v.refusals.Load()
		// The text stays the refusal between the tries, also with no memory.
		v.starved.Store(true)
		for range 9 {
			v.c.add(3 * time.Second)
			v.pass()
		}
		if n := v.refusals.Load() - before; n != 0 || !strings.Contains(v.says(), saysRefused) {
			t.Fatalf("tried %d times: %s", n, v.says())
		}
		v.starved.Store(false)
		v.there.Store(true)
		v.c.add(checkout.RefusedPause - 27*time.Second)
		v.pass()
		if s := v.step(v.id, apigen.ReleaseWorktreeKindFold.String(), "checkout"); s.StartedAt == nil {
			t.Fatalf("not started after the pause: %+v", s)
		}
	})
}

// volumeRefusedBy is daemontarget.Run's answer to a preparer step whose
// daemon does not find the request's directory (qits-5443).
func volumeRefusedBy(workKey string) error {
	return fmt.Errorf("%w: the step daemon refused step-1-1: %s", target.ErrNotReady, fmt.Sprintf(daemonproto.VolumeNotHeld, workKey))
}

// Only the node's refusal for the request's volume counts: no other refusal,
// and no other failure, holds a volume anew (the node mirror's:
// TestACommandWaitingForTheNodeMirrorNeverHoldsTheVolumeAnew).
func TestOnlyARefusalForTheVolumeCounts(t *testing.T) {
	for text, want := range map[string]bool{
		"Waiting: the target cannot start the command yet; it waits: " + volumeRefusedBy("rel-qsygs-rr-66").Error(): true,
		"Waiting: the target cannot start the command yet; it waits: " + target.ErrNotReady.Error() +
			": the step daemon refused step-1-1: " + fmt.Sprintf(daemonproto.VolumeNotHeld, "rel-a"): true,
		// The step daemon's refusal for the node mirror (qits-5518), also when
		// the runner's reason names the volume.
		"the step daemon refused step-1-1: " + daemonproto.MirrorWaits(mirrorOff):                                       false,
		"the step daemon refused step-1-1: " + daemonproto.MirrorWaits(fmt.Sprintf(daemonproto.VolumeNotHeld, "rel-a")): false,
		"the node mirror does not serve its artifacts yet; a release command reads through it only, so it waits":        false,
		"the work volume of rel-a is still being purged":                                                                false,
		"the runner cannot hand secrets as files":                                                                       false,
		"its container waits for 640 MB of release memory":                                                              false,
		"no running RELEASE lease l-1 on this target":                                                                   false,
		"the preparer runs another command of this request; this one waits":                                             false,
	} {
		if got := checkout.VolumeRefusal(text); got != want {
			t.Errorf("%q: %v", text, got)
		}
	}
}

package checkout_test

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
)

// workKey is the request's work key.
func (f *fixture) workKey(id string) string { return f.view(id).Volume.WorkKey }

// waitsOnItsVolume says whether a step of the request waits for a place
// while the request keeps its volume.
func (f *fixture) waitsOnItsVolume(id string) func() bool {
	return func() bool {
		if f.view(id).Volume.State != checkout.VolumeHeld {
			return false
		}
		for _, s := range f.steps(id) {
			if strings.Contains(detail(s.Detail), "keeps its volume and waits in the queue") {
				return true
			}
		}
		return false
	}
}

// movesTo passes, 5 s apart, until the request's volume is held anew, and
// answers how long that took from now.
func (f *fixture) movesTo(c *clock, id, node string) time.Duration {
	f.t.Helper()
	start := c.now()
	for range 100 {
		f.pass()
		if v := f.view(id).Volume; v.State == checkout.VolumeHeld && v.TargetID != nil && *v.TargetID != "target-1" {
			if *v.TargetID != node {
				f.t.Fatalf("it moved to %s, not %s", *v.TargetID, node)
			}
			return c.now().Sub(start)
		}
		c.add(5 * time.Second)
	}
	f.t.Fatalf("it is not held on %s: %+v", node, f.view(id).Volume)
	return 0
}

// The replay of qlana-rr-101, 2026-12-22 02:43:46Z (qits-4373): its step
// waited a minute for memory and it moved to the laptop, which had one
// place. Its container took a while to end, and the runner to purge the old
// volume; two requests opened meanwhile, and one got the laptop's place. The
// asks were backed off to 80 s; the move lost its node after 153 s, and
// 7 min 4 s after the decision the request was back on ws-proof. Now the
// place is kept, and the volume is asked for as soon as it is purged.
func TestAMoveKeepsItsPlaceWhileTheOldVolumeIsPurged(t *testing.T) {
	f := newFixture(t)
	tgt := onNodes(t, f, 2)
	c := f.clock()
	f.sys.bound(map[string]int{"target-1": 1, "target-2": 0, "target-3": 0})
	tgt.Take(3000)
	f.repo.Commit("main", ".config/qits/release-steps.yml", "build:\n"+
		"  - name: compile\n    memory: 1500\n    script: 'true'\n")
	r, _ := f.folded()
	id := r.ID
	f.until("compile waits for memory", f.compileWaits(id))
	f.sys.bound(map[string]int{"target-1": 1, "target-2": 1, "target-3": 0})
	f.sys.mu.Lock()
	f.sys.ending, f.sys.purging = 3, 3
	f.sys.mu.Unlock()
	for range 40 {
		if f.view(id).Volume.State != checkout.VolumeHeld {
			break
		}
		c.add(5 * time.Second)
		f.pass()
	}
	if v := f.view(id).Volume; v.State != checkout.VolumeCommissioning {
		t.Fatalf("it never moved: %+v", v)
	}
	one, _ := f.folded()
	two, _ := f.folded()
	// Six refusals, 5 s apart, and nothing past that.
	if took := f.movesTo(c, id, "target-2"); took > 45*time.Second {
		t.Fatalf("the new volume was held %s after the decision", took)
	}
	f.until("the request is ready", f.all(id, checkout.Ready))
	if v := f.view(id).Volume; *v.TargetID != "target-2" {
		t.Fatalf("%+v", v)
	}
	// One of the two took the place it left; the other waits in the queue.
	held := 0
	for _, o := range []string{one.ID, two.ID} {
		if v := f.view(o).Volume; v.State == checkout.VolumeHeld {
			held++
			if *v.TargetID != "target-1" {
				t.Fatalf("a request opened later is on %s", *v.TargetID)
			}
		}
	}
	if held != 1 {
		t.Fatalf("%d of the two requests opened later are held", held)
	}
	f.sys.mu.Lock()
	defer f.sys.mu.Unlock()
	if most := f.sys.mostOn["target-2"]; most != 1 || len(f.sys.forced) != 0 {
		t.Fatalf("the laptop held %d requests, forced %v", most, f.sys.forced)
	}
}

// A move does not wait behind a request that finds no place (qits-4373). On
// 2026-12-19 qprod-rr-31's old volume was not even purged for 552 s, because
// an older request waited in the queue; its node was full by then.
func TestAMoveDoesNotWaitBehindTheQueue(t *testing.T) {
	f := newFixture(t)
	onNodes(t, f, 2)
	c := f.clock()
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	f.sys.bound(map[string]int{"target-1": 1, "target-2": 0, "target-3": 0})
	r, _ := f.folded()
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	older, _ := f.folded()
	f.sqlExec("update release_volume set created_at = created_at - interval '1 day' where request_id = $1", older.ID)
	f.pass()
	// The workstation goes full of others, and the laptop gets one place.
	f.sys.bound(map[string]int{"target-1": 0, "target-2": 1, "target-3": 0})
	if _, err := f.s.Relocate(f.ctx, r.ID, "laptop", false, names{}); err != nil {
		t.Fatal(err)
	}
	if took := f.movesTo(c, r.ID, "target-2"); took > 15*time.Second {
		t.Fatalf("the move took %s", took)
	}
	if v := f.view(older.ID).Volume; v.State != checkout.VolumeCommissioning || !strings.Contains(detail(v.Detail), "waits for a place") {
		t.Fatalf("%+v", v)
	}
}

// What a done worktree prepared on the volume goes with it, so it counts to
// what a move costs (qits-4373), unless an earlier volume held it.
func TestAMoveCountsThePreparationOfADoneWorktree(t *testing.T) {
	f := newFixture(t)
	f.usePipeline(2)
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	redo := func() time.Duration {
		t.Helper()
		d, err := f.s.MoveRedo(f.ctx, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	f.sqlExec("update release_step_run set finished_at = started_at + interval '3 minutes' where request_id = $1 and step = 'checkout'", r.ID)
	if d := redo(); d < 3*time.Minute || d > 4*time.Minute {
		t.Fatalf("the preparation counts %s", d)
	}
	f.sqlExec("update release_volume set held_at = now() + interval '1 hour' where request_id = $1", r.ID)
	if d := redo(); d != 0 {
		t.Fatalf("what an earlier volume held counts %s", d)
	}
}

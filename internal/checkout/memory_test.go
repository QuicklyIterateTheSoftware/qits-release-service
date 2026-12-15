package checkout_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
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
				if s.State == checkout.StepFailed {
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
		if s.Step == "huge" && s.State == checkout.StepFailed {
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
// backing off and without counting a failed attempt, and is held once a
// target has room (qits-3950).
func TestAVolumeWaitsWhileEveryTargetIsBusy(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	f.sys.holdErr = system.ErrTargetsBusy
	r, _ := f.folded()
	f.pass()
	v := f.view(r.ID).Volume
	if v.State != checkout.VolumeCommissioning || v.Attempts != 0 || !strings.Contains(detail(v.Detail), "waits for a place") {
		t.Fatalf("%+v", v)
	}
	// Asked again after the short wait, never a longer one.
	for range 5 {
		c.add(11 * time.Second)
		f.pass()
	}
	if v := f.view(r.ID).Volume; v.Attempts != 0 || len(f.sys.holds) != 6 {
		t.Fatalf("%+v, asked %d times", v, len(f.sys.holds))
	}
	f.sys.holdErr = nil
	c.add(11 * time.Second)
	f.pass()
	if v := f.view(r.ID).Volume; v.State != checkout.VolumeHeld || v.Detail != nil {
		t.Fatalf("%+v", v)
	}
}

package checkout_test

import (
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// told are the states the step's events named so far.
func (f *fixture) told(stepRunID int64) []string {
	f.bus.mu.Lock()
	defer f.bus.mu.Unlock()
	var out []string
	for _, e := range f.bus.events {
		if p, ok := e.Payload.(events.StepChanged); ok && p.StepRunID == stepRunID {
			out = append(out, p.State)
		}
	}
	return out
}

// Every change of a step's state, and whether it is an event (qits-5566): its
// failure is, and the success of `build and test`. All else is on the live API
// alone, also the success of any other step and the way back of one that ran.
func TestWhichChangesOfAStepAreEvents(t *testing.T) {
	f := newFixture(t)
	r, _ := f.building()
	base := f.run(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build"))
	const failed, succeeded = "FAILED", "SUCCEEDED"
	ends := []string{succeeded, failed, "SKIPPED", "SUPERSEDED", "OWED"}
	before := []string{"QUEUED", "STARTING", "LEASED", "RUNNING", "ENDING"}
	started := time.Now().UTC()
	var written atomic.Int64
	f.s.OnChange = func() { written.Add(1) }
	for _, step := range []string{"build", dsl.BuildAndTestStep} {
		f.exec("update release_step_run set step = $2 where id = $1", base.ID, step)
		for _, from := range before {
			for _, to := range slices.Concat(before, ends) {
				if from == "ENDING" && slices.Contains(before, to) && to != from {
					continue // an ending step goes nowhere but to its end
				}
				run := base
				run.State, run.StartedAt = from, nil
				if from == "RUNNING" {
					run.StartedAt = &started
				}
				if err := f.q.UpdateStepRun(f.ctx, store.UpdateStepRunParams{
					ID: run.ID, State: run.State, OwnerRef: run.OwnerRef, LeaseID: run.LeaseID, Attempt: run.Attempt,
					StartedAt: run.StartedAt, UpdatedAt: started,
				}); err != nil {
					t.Fatal(err)
				}
				told, wrote := len(f.told(run.ID)), written.Load()
				run = f.run(checkout.StepView{ID: run.ID})
				run.State = to
				if to == "QUEUED" {
					run.StartedAt = nil // as again leaves it
				}
				if to == "RUNNING" && run.StartedAt == nil {
					run.StartedAt = &started
				}
				if err := checkout.SaveStep(f.s, f.ctx, run); err != nil {
					t.Fatal(err)
				}
				if got := f.run(checkout.StepView{ID: run.ID}).State; got != to {
					t.Errorf("%s: %s -> %s is stored as %s", step, from, to, got)
				}
				if written.Load() == wrote {
					t.Errorf("%s: %s -> %s: the live API was not told", step, from, to)
				}
				want := to == failed || to == succeeded && step == dsl.BuildAndTestStep
				if got := f.told(run.ID)[told:]; want && !slices.Equal(got, []string{to}) || !want && len(got) != 0 {
					t.Errorf("%s: %s -> %s: events %v, want one: %v", step, from, to, got, want)
				}
			}
		}
	}
}

// A request's way through its build: nothing is told of the steps, whatever
// they wait for, until one fails; what that one stops is not told.
func TestAStepIsToldWhenItFails(t *testing.T) {
	f := newFixture(t)
	r, _ := f.building()
	build := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	lease := f.leaseOf(build)
	f.sys.waiting(lease, "no target has 2000 MB of release memory free")
	f.pass()
	f.sys.set(lease, system.Running, nil, false)
	f.pass()
	f.sys.waiting(lease, "its container waits for a target")
	f.pass()
	if s := f.run(build); s.State != "LEASED" || s.Detail == nil {
		t.Fatalf("%+v", s)
	}
	for _, s := range f.steps(r.ID) {
		if got := f.told(s.ID); len(got) != 0 {
			t.Fatalf("%s is told before a step failed: %v", s.Step, got)
		}
	}
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 1, false)
	for _, s := range f.steps(r.ID) {
		var want []string
		if s.ID == build.ID {
			want = []string{"FAILED"}
		}
		if got := f.told(s.ID); !slices.Equal(got, want) {
			t.Fatalf("%s (%s) is told %v, want %v", s.Step, s.State, got, want)
		}
	}
}

// A cancelled step is a failed one, and told as such.
func TestACancelledStepIsTold(t *testing.T) {
	f := newFixture(t)
	r, _ := f.building()
	build := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	if _, err := f.s.Cancel(f.ctx, r.ID, build.ID, "somebody", ""); err != nil {
		t.Fatal(err)
	}
	if got := f.told(build.ID); !slices.Equal(got, []string{"FAILED"}) {
		t.Fatalf("a cancelled step: %v", got)
	}
}

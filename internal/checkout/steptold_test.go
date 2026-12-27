package checkout_test

import (
	"slices"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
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

// Every change of a step's state, and whether it is an event (qits-5566):
// LEASED, STARTING and ENDING are none, except that a step that ran and is
// back before its start is told, so that no page shows it running.
func TestWhichChangesOfAStepAreEvents(t *testing.T) {
	f := newFixture(t)
	r, _ := f.building()
	base := f.run(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build"))
	const (
		queued, starting, leased = "QUEUED", "STARTING", "LEASED"
		running, ending          = "RUNNING", "ENDING"
	)
	ends := map[string]bool{"SUCCEEDED": true, "FAILED": true, "SKIPPED": true, "SUPERSEDED": true, "OWED": true}
	with := func(own map[string]bool) map[string]bool {
		for end := range ends {
			own[end] = true
		}
		return own
	}
	// from -> to -> an event? from == to is a new detail, lease or node.
	table := map[string]map[string]bool{
		queued:   with(map[string]bool{queued: true, starting: false, leased: false, running: true, ending: false}),
		starting: with(map[string]bool{queued: true, starting: false, leased: false, running: true, ending: false}),
		leased:   with(map[string]bool{queued: true, starting: false, leased: false, running: true, ending: false}),
		running:  with(map[string]bool{queued: true, starting: true, leased: true, running: true, ending: false}),
		ending:   with(map[string]bool{ending: false}),
	}
	started := time.Now().UTC()
	for from, tos := range table {
		for to, want := range tos {
			run := base
			run.State, run.StartedAt = from, nil
			if from == running {
				run.StartedAt = &started
			}
			if err := f.q.UpdateStepRun(f.ctx, store.UpdateStepRunParams{
				ID: run.ID, State: run.State, OwnerRef: run.OwnerRef, LeaseID: run.LeaseID, Attempt: run.Attempt,
				StartedAt: run.StartedAt, UpdatedAt: started,
			}); err != nil {
				t.Fatal(err)
			}
			before := len(f.told(run.ID))
			run = f.run(checkout.StepView{ID: run.ID})
			run.State = to
			if to == queued {
				run.StartedAt = nil // as again leaves it
			}
			if to == running && run.StartedAt == nil {
				run.StartedAt = &started
			}
			if err := checkout.SaveStep(f.s, f.ctx, run); err != nil {
				t.Fatal(err)
			}
			if got := f.run(checkout.StepView{ID: run.ID}).State; got != to {
				t.Errorf("%s -> %s is stored as %s", from, to, got)
			}
			if got := f.told(run.ID)[before:]; want && !slices.Equal(got, []string{to}) || !want && len(got) != 0 {
				t.Errorf("%s -> %s: events %v, want one: %v", from, to, got, want)
			}
		}
	}
}

// A step's way through its lease: its wait is not told, its start is, and
// so is the way back from RUNNING into the queue.
func TestAStepThatRanAndWaitsAgainIsTold(t *testing.T) {
	f := newFixture(t)
	r, _ := f.building()
	build := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	lease := f.leaseOf(build)
	f.sys.waiting(lease, "no target has 2000 MB of release memory free")
	f.pass()
	if s := f.run(build); s.State != "LEASED" || s.Detail == nil {
		t.Fatalf("%+v", s)
	}
	if got := f.told(build.ID); slices.Contains(got, "LEASED") || slices.Contains(got, "STARTING") {
		t.Fatalf("a waiting step is told: %v", got)
	}
	f.sys.set(lease, system.Running, nil, false)
	f.pass()
	if got := f.told(build.ID); len(got) == 0 || got[len(got)-1] != "RUNNING" {
		t.Fatalf("a started step: %v", got)
	}
	f.sys.waiting(lease, "its container waits for a target")
	f.pass()
	if got := f.told(build.ID); got[len(got)-1] != "LEASED" {
		t.Fatalf("a step that waits again: %v", got)
	}
}

package requests_test

import (
	"encoding/json"
	"testing"

	auto "qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// What is asked of a request that folds again (qits-5296): the asks go
// through the service's own Regenerate and AskBump, its folds through its
// own Join, BranchMoved and Fold.

// deferring is a request whose CLI tapes QA checks, decided at its fold.
func deferring(t *testing.T) *sameFold {
	t.Helper()
	f := folding(t, func(s *requests.Service) (requests.Asked, error) { return s.Open(ctx, repo, outer, "", system) })
	f.run.checked = []string{"cli-tapes"}
	f.pass()
	f.are(auto.NotApplicable, auto.Deferred)
	return f
}

func (f *sameFold) regenerate() {
	f.t.Helper()
	if _, err := f.s.Regenerate(ctx, repo, f.v.ID, "cli-tapes", system); err != nil {
		f.t.Fatal(err)
	}
}

// joins puts a new branch on the request, runs during while that fold is
// being made, and goes on at the new fold, another commit.
func (f *sameFold) joins(b string, during func()) {
	f.t.Helper()
	f.fake.PushFiles(repo, b, "src/"+b+".go")
	f.gh.merging = during
	if _, err := f.s.Join(ctx, repo, f.v.ID, b, "", system); err != nil {
		f.t.Fatal(err)
	}
	got := get(f.t, f.s, f.v.ID)
	if f.gh.merging != nil || got.State != requests.Folded || *got.MergedSha == *f.v.MergedSha {
		f.t.Fatalf("the request is %s at %s, no new fold", got.State, text(got.MergedSha))
	}
	f.v = got
}

// tapes fails unless the tapes are in state at the request's fold and ran so often.
func (f *sameFold) tapes(state string, runs int) store.ReleaseAutomation {
	f.t.Helper()
	a := f.at("cli-tapes")
	if a.State != state || f.run.runs["cli-tapes"] != runs {
		f.t.Fatalf("the tapes are %s (%s) after %d runs; want %s after %d", a.State, text(a.Detail), f.run.runs["cli-tapes"], state, runs)
	}
	return a
}

// ended passes the automations while no fold has landed: the asked tapes end.
func (f *sameFold) ended() {
	f.t.Helper()
	f.pass()
	if a := f.at("cli-tapes"); a.State != auto.Superseded || a.Trigger != "MANUAL" {
		f.t.Fatalf("the tapes are %s (%s)", a.State, a.Trigger)
	}
}

// An asked run that a pass ended while the request folded again is owed at
// the next fold, another commit, and through several such folds in a row.
func TestARegenerateHoldsThroughFoldsThatEndItsRun(t *testing.T) {
	f := deferring(t)
	f.regenerate()
	f.pass()
	f.tapes(auto.Running, 1)
	f.joins("ticket/qits-4", f.ended)
	f.pass()
	f.tapes(auto.Running, 2)
	// The next fold is not decided before the one after it is made.
	f.joins("ticket/qits-5", f.ended)
	f.joins("ticket/qits-6", f.pass)
	f.pass()
	f.tapes(auto.Running, 3)
	f.run.done = true
	for range 3 {
		f.pass()
	}
	if a := f.tapes(auto.Fresh, 3); a.Trigger != "MANUAL" {
		t.Fatal(a.Trigger)
	}
}

// So is one asked for while the fold is being made.
func TestARegenerateAskedWhileFoldingHoldsAtTheNextFold(t *testing.T) {
	f := deferring(t)
	f.joins("ticket/qits-4", func() {
		f.regenerate()
		f.ended()
	})
	f.pass()
	f.tapes(auto.Running, 1)
}

// A kind nobody asked for stays deferred through such folds, and never runs.
func TestAnUnaskedKindStaysDeferredWhileFolding(t *testing.T) {
	f := deferring(t)
	for _, b := range []string{"ticket/qits-4", "ticket/qits-5"} {
		f.joins(b, f.pass)
		f.pass()
		f.tapes(auto.Deferred, 0)
	}
}

// bumped asks for a bump on a branch the fold already contains.
func (f *sameFold) bumped() {
	f.t.Helper()
	a, err := f.s.AskBump(ctx, repo, inner, "", json.RawMessage(raceChanges), system)
	if err != nil {
		f.t.Fatal(err)
	}
	if a.Request.ID != f.v.ID || a.Request.State != requests.SourceMissing {
		f.t.Fatalf("the ask went on %s, %s", a.Request.QualifiedID, a.Request.State)
	}
}

// The first bump asked for while a branch is missing runs once the branch
// is back as it was: the fold is the commit decided before the ask, the
// bump not applicable. The gate waits for it from the moment the fold lands,
// before any pass. It runs once, whether or not a pass came in between.
func TestAFirstBumpAskedWhileNoFoldLandsRuns(t *testing.T) {
	for name, passes := range map[string]bool{"a pass in between": true, "no pass in between": false} {
		t.Run(name, func(t *testing.T) {
			f := folding(t, func(s *requests.Service) (requests.Asked, error) { return s.Open(ctx, repo, outer, "", system) })
			f.run.done = true
			for range 3 {
				f.pass()
			}
			f.are(auto.NotApplicable, auto.Fresh)
			f.run.done = false
			f.missing()
			f.bumped()
			if passes {
				f.pass()
			}
			f.pushedBack()
			g, err := f.s.Automations.Gate(ctx, store.ReleaseRequest{ID: f.v.ID}, *f.v.MergedSha)
			if err != nil || g.State != requests.GatePending {
				t.Fatalf("%v: the gate is %s: %s", err, g.State, g.Detail)
			}
			f.pass()
			f.are(auto.Running, auto.Fresh)
			f.run.done = true
			for range 3 {
				f.pass()
			}
			f.are(auto.Fresh, auto.Fresh)
			if f.run.runs["dependency-bump"] != 1 {
				t.Fatalf("the runs are %v", f.run.runs)
			}
		})
	}
}

// Asked for while a branch is missing, the bump runs once at another commit
// too.
func TestAFirstBumpAskedWhileNoFoldLandsRunsAtAnotherFold(t *testing.T) {
	f := folding(t, func(s *requests.Service) (requests.Asked, error) { return s.Open(ctx, repo, outer, "", system) })
	f.pass()
	f.missing()
	f.bumped()
	old := *f.v.MergedSha
	f.fake.PushAt(repo, outer, old, "one more", "Dockerfile", "src/a.go")
	f.moved()
	if f.v = get(t, f.s, f.v.ID); f.v.State != requests.Folded || *f.v.MergedSha == old {
		t.Fatalf("the request is %s at %s", f.v.State, text(f.v.MergedSha))
	}
	f.pass()
	f.pass()
	if a := f.at("dependency-bump"); a.State != auto.Running || f.run.runs["dependency-bump"] != 1 {
		t.Fatalf("%s %s, runs %v", a.State, text(a.Detail), f.run.runs)
	}
	if was := bumpAt(t, f.s, f.v.ID, old); was.State != auto.Superseded {
		t.Fatalf("the old fold's bump is %s", was.State)
	}
}

package requests_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	auto "qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// A newer bump list asked for while no fold can land (qits-5298). The asks
// go through AskBump, the folds through BranchMoved, Fold, Join and Move.

// newer is raceChanges with a later version.
func newer(version string) string { return strings.Replace(raceChanges, "2026.1216.1", version, 1) }

// asks asks for a bump list on branch b.
func (f *sameFold) asks(b, changes string) {
	f.t.Helper()
	a, err := f.s.AskBump(ctx, repo, b, "", json.RawMessage(changes), system)
	if err != nil {
		f.t.Fatal(err)
	}
	if a.Request.ID != f.v.ID {
		f.t.Fatalf("the ask went on %s", a.Request.QualifiedID)
	}
}

// bump fails unless the bump at the request's fold is in state, for the list
// with version, and ran so often.
func (f *sameFold) bump(state, version string, runs int) store.ReleaseAutomation {
	f.t.Helper()
	a := f.at("dependency-bump")
	if a.State != state || !strings.Contains(string(a.Changes), version) || f.run.runs["dependency-bump"] != runs {
		f.t.Fatalf("the bump is %s (%s) for %s after %d runs; want %s for %s after %d", a.State, text(a.Detail), a.Changes,
			f.run.runs["dependency-bump"], state, version, runs)
	}
	return a
}

func (f *sameFold) gate(want string) {
	f.t.Helper()
	g, err := f.s.Automations.Gate(ctx, store.ReleaseRequest{ID: f.v.ID}, *f.v.MergedSha)
	if err != nil || g.State != want {
		f.t.Fatalf("%v: the gate is %s: %s; want %s", err, g.State, g.Detail, want)
	}
}

func (f *sameFold) restarts(want int32) {
	f.t.Helper()
	b, err := store.New(f.s.DB).GetDependencyBump(ctx, f.v.ID)
	if err != nil || b.Restarts != want {
		f.t.Fatalf("%v: %d restarts; want %d", err, b.Restarts, want)
	}
}

// settled passes the automations until the runs ended.
func (f *sameFold) settled() {
	f.t.Helper()
	for range 4 {
		f.pass()
	}
}

// ran is a request whose bump ran and changed nothing.
func ran(t *testing.T) *sameFold {
	t.Helper()
	f := sameFolding(t)
	f.run.done = true
	f.settled()
	f.are(auto.Fresh, auto.Fresh)
	f.gate(requests.GatePassed)
	return f
}

// The bump runs again with the newest list once the fold lands, once however
// many lists were asked for. The gate waits from the landing on.
func TestANewerListAskedWhileNoFoldLandsRuns(t *testing.T) {
	for name, passes := range map[string]bool{"a pass in between": true, "no pass in between": false} {
		t.Run(name, func(t *testing.T) {
			f := ran(t)
			f.missing()
			for _, v := range []string{"2026.1217.1", "2026.1218.1"} {
				f.asks(inner, newer(v))
			}
			if passes {
				f.pass()
			}
			f.pushedBack()
			f.gate(requests.GatePending)
			f.restarts(1)
			f.settled()
			f.bump(auto.Fresh, "2026.1218.1", 2)
			f.gate(requests.GatePassed)
		})
	}
}

// So does one that failed.
func TestAFailedBumpRunsTheNewerListAtTheLanding(t *testing.T) {
	f := sameFolding(t)
	f.run.ends = func(string) auto.Outcome { return auto.Outcome{Done: true, Failure: &auto.Failure{Step: "bump"}} }
	f.pass()
	f.bump(auto.Failed, "2026.1216.1", 1)
	f.missing()
	f.asks(inner, newer("2026.1217.1"))
	f.pushedBack()
	f.gate(requests.GatePending)
	f.run.ends, f.run.done = nil, true
	f.settled()
	f.bump(auto.Fresh, "2026.1217.1", 2)
}

// One still running is left to end; when it leaves no commit, no other fold
// would run the newer list, so its end does. The same on a landed fold.
func TestARunningBumpThatChangesNothingRunsTheNewerListAfter(t *testing.T) {
	for name, asked := range map[string]func(f *sameFold){
		"no fold landed": func(f *sameFold) {
			f.missing()
			f.asks(inner, newer("2026.1217.1"))
			f.pushedBack()
		},
		"on a landed fold": func(f *sameFold) { f.asks(outer, newer("2026.1217.1")) },
	} {
		t.Run(name, func(t *testing.T) {
			f := sameFolding(t)
			asked(f)
			f.bump(auto.Running, "2026.1216.1", 1)
			f.run.done = true
			f.pass()
			f.gate(requests.GatePending)
			f.settled()
			f.bump(auto.Fresh, "2026.1217.1", 2)
			f.gate(requests.GatePassed)
		})
	}
}

// A committed bump is taken in once by the fold that lands, which is its
// very commit, and the newer list runs on top of it, once.
func TestACommittedBumpIsTakenInOnceAndTheNewerListRuns(t *testing.T) {
	f := sameFolding(t)
	old := *f.v.MergedSha
	commit := ""
	f.run.ends = func(kind string) auto.Outcome {
		if kind != "dependency-bump" {
			return auto.Outcome{Done: true, Summary: &auto.Summary{Kind: kind, Paths: []string{}}}
		}
		commit = f.fake.PushAt(repo, "rel/"+f.v.QualifiedID+"/auto/dependency-bump", *f.v.MergedSha, "a bump", "Dockerfile")
		return auto.Outcome{Done: true, Summary: &auto.Summary{Kind: kind, Commit: &commit, Paths: []string{"Dockerfile"}}}
	}
	f.pass()
	f.bump(auto.Committed, "2026.1216.1", 1)
	f.missing()
	f.asks(inner, newer("2026.1217.1"))
	f.bump(auto.Committed, "2026.1216.1", 1)
	f.back(old)
	if f.v = get(t, f.s, f.v.ID); f.v.State != requests.Folded || *f.v.MergedSha != commit {
		t.Fatalf("the request is %s at %s, not on the bump's commit %s", f.v.State, text(f.v.MergedSha), commit)
	}
	f.gate(requests.GatePending)
	first := commit
	f.run.ends, f.run.done = nil, true
	f.settled()
	f.bump(auto.Fresh, "2026.1217.1", 2)
	f.gate(requests.GatePassed)
	if was := bumpAt(t, f.s, f.v.ID, old); was.State != auto.Committed || text(was.FoldedSha) != first || text(was.ResultSha) != first {
		t.Fatalf("the first bump is %s, folded %s", was.State, text(was.FoldedSha))
	}
}

// A list taken back before the fold lands runs nothing.
func TestAListTakenBackBeforeTheFoldLandsRunsNothing(t *testing.T) {
	f := ran(t)
	f.missing()
	f.asks(inner, newer("2026.1217.1"))
	f.asks(inner, raceChanges)
	f.pushedBack()
	f.gate(requests.GatePassed)
	f.restarts(0)
	f.settled()
	f.bump(auto.Fresh, "2026.1216.1", 1)
}

// Past the restarts a bump has, the list stays as it is: the detail says so.
func TestABumpPastItsRestartsKeepsItsListWhileNoFoldLands(t *testing.T) {
	f := ran(t)
	for i, v := range []string{"2026.1217.1", "2026.1218.1", "2026.1219.1"} {
		f.missing()
		f.asks(inner, newer(v))
		f.pushedBack()
		f.settled()
		f.bump(auto.Fresh, v, i+2)
	}
	f.restarts(3)
	f.missing()
	f.asks(inner, newer("2026.1220.1"))
	f.pushedBack()
	f.gate(requests.GatePassed)
	f.settled()
	if a := f.bump(auto.Fresh, "2026.1219.1", 4); !strings.Contains(text(a.Detail), "they wait for the next request") {
		t.Fatal(text(a.Detail))
	}
}

// A fold a person waived ships as it is.
func TestAWaivedFoldKeepsItsBumpAtTheLanding(t *testing.T) {
	f := ran(t)
	f.missing()
	f.asks(inner, newer("2026.1217.1"))
	if err := store.New(f.s.DB).InsertWaiver(ctx, store.InsertWaiverParams{ID: "w", RequestID: f.v.ID, MergedSha: *f.v.MergedSha,
		Actor: "a person", Reason: "urgent", WaivedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	f.pushedBack()
	f.settled()
	f.bump(auto.Fresh, "2026.1216.1", 1)
}

// A request that comes back to a commit decided under an older list waits
// for the newer one there from the landing on.
func TestComingBackToAnOlderFoldWaitsForTheNewerList(t *testing.T) {
	f := ran(t)
	first := f.v
	f.joins("ticket/qits-4", nil)
	f.asks(outer, newer("2026.1217.1"))
	f.settled()
	f.gate(requests.GatePassed)
	runs := f.run.runs["dependency-bump"]
	if _, err := f.s.Move(ctx, repo, f.v.ID, "ticket/qits-4", "later", system); err != nil {
		t.Fatal(err)
	}
	f.v = first
	f.landed()
	f.gate(requests.GatePending)
	f.settled()
	f.bump(auto.Fresh, "2026.1217.1", runs+1)
	f.gate(requests.GatePassed)
}

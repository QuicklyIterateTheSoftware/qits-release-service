package checkout_test

import (
	"fmt"
	"reflect"
	"slices"
	"testing"

	eventstream "qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// phaseEnds are the ends of phases as qits-events has them: one sent again
// under its id is no second one, and must say the same, or qits-events
// refuses it. sent is how often one was sent.
func (f *fixture) phaseEnds() (ends []string, sent int) {
	f.t.Helper()
	f.bus.mu.Lock()
	defer f.bus.mu.Unlock()
	byID := map[string]eventstream.Event{}
	for _, e := range f.bus.events {
		p, ok := e.Payload.(events.PhaseEnded)
		if !ok {
			continue
		}
		sent++
		if before, again := byID[e.ID]; again {
			if !reflect.DeepEqual(before, e) {
				f.t.Fatalf("sent again with other content:\n%+v\n%+v", before, e)
			}
			continue
		}
		if e.ID == "" || e.Name != events.NamePhaseEnded || p.ChangedAt != events.Instant(e.OccurredAt) {
			f.t.Fatalf("%+v", e)
		}
		byID[e.ID] = e
		ends = append(ends, fmt.Sprintf("%s g%d %s %s", p.WorktreeKind, p.Generation, p.Phase, p.State))
	}
	return ends, sent
}

func (f *fixture) wantPhaseEnds(want ...string) {
	f.t.Helper()
	if got, _ := f.phaseEnds(); !slices.Equal(got, want) {
		f.t.Fatalf("phases ended %q, want %q%s", got, want, f.describe())
	}
}

const fold = "FOLD"

// The end of a build is told once, when its last step ended; a step that
// lost its lease and ran again ended no phase, and neither do later passes.
func TestTheEndOfABuildIsToldOnce(t *testing.T) {
	f := newFixture(t)
	r, sha := f.building()
	f.sys.set(f.leaseOf(f.step(r.ID, fold, "build")), system.Ended, nil, false)
	f.until("the build step runs again", func() bool {
		s := f.step(r.ID, fold, "build")
		return s.Attempt > 1 && s.LeaseID != nil
	})
	f.exit(r.ID, fold, "build", 0, false)
	f.wantPhaseEnds()
	f.reported(r.ID, reportLog)
	f.wantPhaseEnds("FOLD g1 build SUCCEEDED")
	for range 3 {
		f.pass()
	}
	if _, sent := f.phaseEnds(); sent != 1 {
		t.Fatalf("sent %d times", sent)
	}
	f.bus.mu.Lock()
	defer f.bus.mu.Unlock()
	for _, e := range f.bus.events {
		if p, ok := e.Payload.(events.PhaseEnded); ok && (p.ReleaseRequestQualifiedID != r.QualifiedID || p.ProjectSlug != "qits" ||
			p.ProjectID != "" || p.RepoName != "qits-x" || p.Sha != sha || p.WorktreeID != f.step(r.ID, fold, "build").WorktreeID) {
			t.Fatalf("%+v", p)
		}
	}
}

// A build that failed ends with its report step, which runs after the
// failure; a rerun is another generation with its own end.
func TestTheEndOfAFailedBuild(t *testing.T) {
	f := newFixture(t)
	r, _ := f.rejected()
	f.wantPhaseEnds()
	f.reported(r.ID, reportLog)
	f.wantPhaseEnds("FOLD g1 build FAILED")
	f.setState(r.ID, requests.Folded, nil)
	if err := f.s.Rerun(f.ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		f.pass()
	}
	f.wantPhaseEnds("FOLD g1 build FAILED")
	if s := f.step(r.ID, fold, "build"); s.Generation != 2 {
		t.Fatalf("%+v", s)
	}
}

// A person's cancel ends the build at once: nothing runs after it.
func TestTheEndOfACancelledBuild(t *testing.T) {
	f := newFixture(t)
	r, _ := f.building()
	if _, err := f.s.Cancel(f.ctx, r.ID, f.step(r.ID, fold, "build").ID, "somebody", ""); err != nil {
		t.Fatal(err)
	}
	f.wantPhaseEnds("FOLD g1 build FAILED")
}

// A build whose steps were skipped because a step before it failed never
// began, and is not told; the failed step is.
func TestABuildThatNeverBeganHasNoEnd(t *testing.T) {
	f := newFixture(t)
	r, _ := f.folded()
	f.pass()
	f.pass()
	f.exit(r.ID, fold, "checkout", 1, false)
	if s := f.step(r.ID, fold, "build"); s.State.String() != apigen.ReleaseStepStateSkipped.String() {
		t.Fatalf("%+v", s)
	}
	f.pass()
	f.wantPhaseEnds()
}

// A new fold supersedes the build: its end is not told. A build that had
// failed when its report step was superseded failed all the same.
func TestTheEndOfASupersededBuild(t *testing.T) {
	parallel(t)
	t.Run("while it ran", func(t *testing.T) {
		f := newFixture(t)
		r, _ := f.building()
		lease := f.leaseOf(f.step(r.ID, fold, "build"))
		f.fold(r, requests.Folded, nil)
		f.pass()
		f.sys.set(lease, system.Ended, nil, false)
		f.until("its steps ended", func() bool {
			for _, s := range f.steps(r.ID) {
				if s.Generation == 1 && s.FinishedAt == nil {
					return false
				}
			}
			return true
		})
		f.wantPhaseEnds()
	})
	t.Run("after it failed", func(t *testing.T) {
		f := newFixture(t)
		r, _ := f.rejected()
		lease := f.leaseOf(f.report(r.ID))
		f.fold(r, requests.Folded, nil)
		f.pass()
		f.sys.set(lease, system.Ended, nil, false)
		f.until("its report step ended", func() bool {
			for _, s := range f.steps(r.ID) {
				if s.Generation == 1 && s.FinishedAt == nil {
					return false
				}
			}
			return true
		})
		f.wantPhaseEnds("FOLD g1 build FAILED")
	})
}

// A process that stopped between the last step's end and the event: the next
// one tells it, and the one after that sends the same event again at most.
func TestAPhaseEndIsToldAfterARestart(t *testing.T) {
	f := newFixture(t)
	r, _ := f.building()
	f.exit(r.ID, fold, "build", 0, false)
	pub := f.s.Events
	f.s.Events = nil // the process ends before it sends
	f.reported(r.ID, reportLog)
	f.wantPhaseEnds()
	for range 2 {
		f.s.Events = pub
		f.restart()
		f.pass()
		f.pass()
		f.wantPhaseEnds("FOLD g1 build SUCCEEDED")
	}
	if _, sent := f.phaseEnds(); sent != 2 {
		t.Fatalf("sent %d times by two processes", sent)
	}
}

// A release's worktree has a publish phase and no build.
func TestTheEndOfAPublish(t *testing.T) {
	f := newFixture(t)
	r, sha := f.lendable(nil)
	r, rel := f.tagRelease(r, sha, sha)
	f.passes(r, rel)
	f.until("the release worktree is done", func() bool { ends, _ := f.phaseEnds(); return len(ends) > 1 })
	f.wantPhaseEnds("FOLD g1 build SUCCEEDED", "RELEASE g1 publish SUCCEEDED")
	if s := f.step(r.ID, "RELEASE", dsl.PublishArtifactsStep); s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("%+v", s)
	}
}

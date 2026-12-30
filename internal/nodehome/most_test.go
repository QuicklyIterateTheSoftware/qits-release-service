package nodehome_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// laptop is ws-proof with the figures of qits-laptop on 2026-12-30, when qlana-rr-255 waited
// there without end: of 13397 MB the builder had 6144, the preparer 512, the keeper 128, a
// container of nodes-control's own tests 128, and what is no container 1515.
func laptop(t *testing.T) *env {
	t.Helper()
	e := small(t, 13397)
	e.api.Others(n1, 1515)
	e.builder(6144, true)
	e.files.PreparerID = map[string]string{n1: "prep"}
	for id, mb := range map[string]int{"prep": 512, "keeper": 128, "nodes-13-check": 128} {
		_, err := e.api.Put(t.Context(), id, nodescontrol.Request{Node: n1, MemoryMB: mb})
		e.ok(err)
	}
	return e
}

// never is the error of an ask that is not waited for.
func (e *env) never(id string, mb int) *target.NeverFitsError {
	e.t.Helper()
	_, err := e.Containers().Resize(e.t.Context(), id, mb)
	never, _ := errors.AsType[*target.NeverFitsError](err)
	if never == nil {
		e.ok(err)
	}
	return never
}

// A step that does not fit beside what others hold is not waited for: after a minute of the
// same answer, and never on a single reading. Its words name the figures.
func TestAStepThatDoesNotFitBesideWhatOthersHold(t *testing.T) {
	for _, mb := range []int{6000, 5000} {
		e := laptop(t)
		a := e.request("rel-a")
		e.resize(a, 3264)
		e.api.Others(n1, 100)
		e.looks(time.Minute)
		e.api.Others(n1, 1515)
		e.looks(20 * time.Second)
		c := e.resize(a, mb)
		if has(c) || c.NeverFits || c.RoomMB != mb {
			t.Fatalf("at first: %+v", c)
		}
		for _, w := range []string{"no space available", "has at most 4970 MB for one step, and it needs", "of its 13397 MB", "not from nodes-control use 1515 MB", "image builder has 6144 MB", "for releases 640 MB", "other services 128 MB", "release requests hold 3264 MB there now"} {
			if !strings.Contains(c.Detail, w) {
				t.Errorf("without %q: %s", w, c.Detail)
			}
		}
		e.looks(20 * time.Second)
		if c := e.get(a); c.NeverFits {
			t.Errorf("after 40 seconds: %+v", c)
		}
		e.looks(2 * time.Minute)
		if mb == 5000 {
			// Without nodes-13-check, 128 MB, it fits.
			if c := e.get(a); c.NeverFits {
				t.Errorf("another service may give 128 MB back: %+v", c)
			}
			e.looks(31 * time.Minute)
		}
		if c := e.get(a); !c.NeverFits {
			t.Errorf("%d MB after the time: %+v", mb, c)
		}
		if never := e.never(a, mb); never == nil || never.Nowhere || never.MostMB != 4970 || never.Node != "ws-proof" || !strings.Contains(never.Detail, "at most 4970 MB for one step beside its image builder, which has 6144 MB, and it needs") {
			t.Errorf("%d MB: %+v", mb, never)
		}
		rooms, err := e.System().Room(t.Context(), false)
		e.ok(err)
		if rooms[0].FitsMB != 4970 || rooms[0].MostMB >= mb || rooms[0].FreeMB > 4970 {
			t.Errorf("%d MB: %+v", mb, rooms[0])
		}
		if never := e.never(a, 4900); never != nil {
			t.Errorf("what fits: %+v", never)
		}
	}
}

// What the machine uses moves up and down: a step is waited for while it fitted in the last
// minute, though another release has the memory just then.
func TestAStepThatFittedAMomentAgoIsWaitedFor(t *testing.T) {
	e := laptop(t)
	a, b := e.request("rel-a"), e.request("rel-b")
	e.resize(b, 2000)
	e.resize(a, 6000)
	for range 6 {
		e.looks(40 * time.Second)
		if c := e.get(a); c.NeverFits || has(c) {
			t.Fatalf("%+v", c)
		}
		e.api.Others(n1, 100)
		e.look()
		e.api.Others(n1, 1515)
	}
	e.looks(2 * time.Minute)
	if c := e.get(a); !c.NeverFits {
		t.Errorf("after two minutes of the same: %+v", c)
	}
}

// What others use comes back: a step that would fit without them on some node never fails, and
// one that is larger than every node beside what always runs there does.
func TestOnlyTheSizeOfTheNodesFailsAStep(t *testing.T) {
	e := laptop(t)
	for i := range e.first.rooms {
		e.first.rooms[i].TotalMB = 5500
	}
	a := e.request("rel-a")
	e.resize(a, 6000)
	e.looks(3 * time.Hour)
	if never := e.never(a, 6000); never == nil || never.Nowhere || !never.Others || !strings.Contains(never.Detail, "1515 MB") {
		t.Errorf("%+v", never)
	}
	// 13397 - 640 - 6144.
	if never := e.never(a, 6613); never == nil || never.Nowhere || !never.Others {
		t.Errorf("the size of the node: %+v", never)
	}
	if never := e.never(a, 6614); never == nil || !never.Nowhere || never.Others || !strings.Contains(never.Detail, "no node can give one step 6614 MB") {
		t.Errorf("more than the node: %+v", never)
	}
}

// Memory of another release request is waited for, for as long as it takes, and goes on then.
func TestAStepWaitsForAnotherRelease(t *testing.T) {
	e := laptop(t)
	a, b := e.request("rel-a"), e.request("rel-b")
	e.resize(a, 4000)
	e.resize(b, 4500)
	e.looks(40 * time.Minute)
	c := e.get(b)
	if has(c) || c.NeverFits || !strings.Contains(c.Detail, "release requests hold 4128 MB there now") {
		t.Errorf("%+v", c)
	}
	e.resize(a, 0)
	e.looks(3 * time.Minute)
	if c := e.get(b); !has(c) {
		t.Errorf("once it is back: %+v", c)
	}
}

// The words of a step that never fits stay the same for a minute too, while the figures move.
func TestTheWordsOfAStepThatNeverFitsStay(t *testing.T) {
	e := laptop(t)
	a := e.request("rel-a")
	e.api.Others(n1, 100)
	first := e.never(a, 9000)
	e.pass(20 * time.Second)
	e.api.Others(n1, 300)
	if again := e.never(a, 9000); first == nil || again == nil || again.Detail != first.Detail {
		t.Errorf("%+v, then %+v", first, again)
	}
	e.pass(time.Minute)
	if later := e.never(a, 9000); later == nil || !strings.Contains(later.Detail, "use 300 MB") {
		t.Errorf("%+v", later)
	}
	if other := e.never(a, 9500); other == nil || !strings.Contains(other.Detail, "9500 MB") {
		t.Errorf("%+v", other)
	}
}

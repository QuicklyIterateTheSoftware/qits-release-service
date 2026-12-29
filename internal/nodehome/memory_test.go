package nodehome_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// small is ws-proof listed, with that much memory.
func small(t *testing.T, usableMB int) *env {
	e := setup(t)
	e.api.Node(n1, "", usableMB)
	for i := range e.first.rooms {
		e.first.rooms[i].RequestsFree = 0
	}
	e.list("ws-proof")
	return e
}

// has says whether a step that asked for its memory may begin (criterion 5).
func has(c target.Container) bool { return c.State == target.Running && c.GrantedMB >= c.RequestedMB }

// A step without memory waits here and says why; it gets it as soon as another gives it back.
func TestMemoryIsRefusedRaisedAndLowered(t *testing.T) {
	e := small(t, 10000)
	a, b := e.request("rel-a"), e.request("rel-b")
	if c := e.resize(a, 6000); !has(c) || c.HeldMB != 6000 || c.Detail != "" {
		t.Fatalf("the first: %+v", c)
	}
	if c := e.resize(b, 5000); has(c) || c.RequestedMB != 5000 || c.GrantedMB != 128 || !strings.Contains(c.Detail, "no space available") {
		t.Errorf("refused: %+v", c)
	}
	// Nobody asks again while nothing changed.
	n := e.api.Count("memory")
	e.look()
	if c := e.get(b); has(c) || e.api.Count("memory") != n {
		t.Errorf("it was asked %d more times: %+v", e.api.Count("memory")-n, c)
	}
	// The first one's next step is smaller. What it had is kept for the step after it.
	if c := e.resize(a, 1000); !has(c) || e.api.MemoryMB(a) != 1000 {
		t.Errorf("lowered: %+v", c)
	}
	e.pass(3 * time.Minute)
	e.look()
	e.ok(e.Containers().End(t.Context(), a, "done"))
	for range 3 {
		e.pass(3 * time.Minute)
		e.look()
	}
	if c := e.get(b); !has(c) || c.Detail != "" || e.api.MemoryMB(b) != 5000 {
		t.Errorf("once it is free: %+v", c)
	}
}

// A request that runs keeps room for its next step against younger ones: else it could
// not end, and never give its memory back.
func TestAnOlderRequestKeepsItsRoom(t *testing.T) {
	e := small(t, 10000)
	a, b := e.request("rel-a"), e.request("rel-b")
	e.resize(a, 7000)
	e.resize(a, 1000)
	if c := e.resize(b, 5000); has(c) || !strings.Contains(c.Detail, "kept for release requests before this one") {
		t.Errorf("the younger one took it: %+v", c)
	}
	if c := e.resize(b, 2500); !has(c) {
		t.Errorf("what is not kept: %+v", c)
	}
	// The other way round nothing is kept: the older one goes first.
	if c := e.resize(a, 7000); !has(c) {
		t.Errorf("its next step: %+v", c)
	}
	// At a gate it keeps nothing.
	e.resize(a, 0)
	if c := e.resize(b, 5000); !has(c) {
		t.Errorf("while the older one waits at a gate: %+v", c)
	}
}

// A large step gets its turn: smaller ones behind it wait, although they would fit.
func TestALargeStepIsNotOvertaken(t *testing.T) {
	e := small(t, 10000)
	a, b, c := e.request("rel-a"), e.request("rel-b"), e.request("rel-c")
	e.resize(a, 6000)
	if got := e.resize(b, 8000); has(got) {
		t.Fatalf("%+v", got)
	}
	if got := e.resize(c, 1000); has(got) || got.Detail == "" {
		t.Errorf("the small one overtook: %+v", got)
	}
	e.resize(a, 0)
	e.pass(3 * time.Minute)
	e.look()
	if got := e.get(b); !has(got) {
		t.Errorf("the large one: %+v", got)
	}
	if got := e.get(c); !has(got) {
		t.Errorf("the small one, which fits beside it: %+v", got)
	}
}

// The order is the priority, and then who came first.
func TestTheOrderOfMemory(t *testing.T) {
	for _, urgent := range []bool{false, true} {
		e := small(t, 10000)
		a, b, c := e.request("rel-a"), e.request("rel-b"), e.request("rel-c")
		e.resize(a, 9000)
		e.resize(c, 7000)
		e.resize(b, 7000)
		if urgent {
			if ok, err := e.Containers().Rerank(t.Context(), c, 5); err != nil || !ok {
				t.Fatal(ok, err)
			}
		}
		e.resize(a, 0)
		e.pass(3 * time.Minute)
		e.look()
		if gotB, gotC := has(e.get(b)), has(e.get(c)); gotB == urgent || gotC != urgent {
			t.Errorf("urgent %v: the older one has it: %v, the younger one: %v", urgent, gotB, gotC)
		}
	}
}

// A higher limit counts once it is in force on the node, and an older one never does.
func TestALimitCountsOnceItIsInForce(t *testing.T) {
	e := small(t, 10000)
	a := e.request("rel-a")
	e.api.Slow = true
	if c := e.resize(a, 4000); has(c) || c.GrantedMB != 128 || c.HeldMB != 4000 {
		t.Errorf("not in force: %+v", c)
	}
	e.api.Settle()
	if c := e.get(a); !has(c) {
		t.Errorf("in force: %+v", c)
	}
	// Nobody waits for a lower one, and the one before it does not count for a higher one.
	e.resize(a, 1000)
	if c := e.get(a); !has(c) {
		t.Errorf("lowered: %+v", c)
	}
	if c := e.resize(a, 6000); has(c) {
		t.Errorf("raised again: %+v", c)
	}
	e.api.Settle()
	if c := e.get(a); !has(c) || c.GrantedMB != 6000 {
		t.Errorf("in force again: %+v", c)
	}
}

// A refusal that does not say how much has to be free is asked again after a while, and one
// for this service's allotment is shown as it is (criterion 3).
func TestAnAllotmentLimitsReleases(t *testing.T) {
	e := small(t, 10000)
	a, b := e.request("rel-a"), e.request("rel-b")
	e.api.Allotment = 6000
	e.resize(a, 4000)
	if c := e.resize(b, 4000); has(c) || !strings.Contains(c.Detail, "allotment") {
		t.Errorf("over the allotment: %+v", c)
	}
	n := e.api.Count("memory")
	e.pass(time.Minute)
	e.look()
	if more := e.api.Count("memory") - n; more != 0 {
		t.Errorf("asked %d times after a minute", more)
	}
	e.api.Allotment = 9000
	e.pass(90 * time.Second)
	e.look()
	if c := e.get(b); !has(c) {
		t.Errorf("a larger allotment: %+v", c)
	}
	// A new request does not begin on what is used up.
	e.api.Allotment = 8100
	if _, err := e.System().HoldVolume(t.Context(), "rel-c", nil); err == nil {
		t.Error("a request began without room in the allotment")
	}
}

// What a node can never give is refused at once (criterion 6), and whether another one could.
func TestAStepThatNeverFits(t *testing.T) {
	e := small(t, 10000)
	a := e.request("rel-a")
	for _, c := range []struct {
		mb      int
		nowhere bool
	}{{9500, false}, {15000, true}} {
		_, err := e.Containers().Resize(t.Context(), a, c.mb)
		never, _ := errors.AsType[*target.NeverFitsError](err)
		if never == nil || never.Nowhere != c.nowhere {
			t.Errorf("%d MB: %+v, %v", c.mb, never, err)
		}
	}
	if c := e.resize(a, 9300); !has(c) {
		t.Errorf("the most that fits: %+v", c)
	}
	// Whoever does not answer does not make a step fail.
	e.api.Before = func(call, _ string) error {
		if call == "resources" {
			return errors.New("away")
		}
		return nil
	}
	if _, err := e.Containers().Resize(t.Context(), a, 15000); err != nil {
		t.Errorf("without an answer: %v", err)
	}
}

// A container that finds no room waits here with the reason, and no second one is asked for.
func TestAContainerWaitsForRoom(t *testing.T) {
	e := small(t, 10000)
	a := e.request("rel-a")
	e.hold("rel-b")
	e.resize(a, 9000)
	c := e.start("rel-b", 1)
	if c.State != target.Queued || !strings.Contains(c.Detail, "no space available") {
		t.Errorf("%+v", c)
	}
	n := e.api.Count("put")
	if again := e.start("rel-b", 1); again.ID != c.ID || e.api.Count("put") != n {
		t.Errorf("asked again at once: %+v", again)
	}
	e.resize(a, 0)
	e.pass(3 * time.Minute)
	if again := e.start("rel-b", 1); again.ID != c.ID || again.State != target.Running {
		t.Errorf("once there is room: %+v", again)
	}
}

// With the live stream nobody has to ask: what becomes free is given on at once, and the
// containers are not read one by one.
func TestTheLoopGivesOnWhatBecomesFree(t *testing.T) {
	e := small(t, 10000)
	a, b := e.request("rel-a"), e.request("rel-b")
	e.resize(a, 9000)
	e.resize(b, 7000)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { e.Run(ctx); close(done) }()
	defer func() { stop(); <-done }()
	soon := func(what string, f func() bool) {
		t.Helper()
		for range 100 {
			if f() {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("%s did not come", what)
	}
	soon("a look", func() bool { return e.api.Count("resources") > 4 })
	e.resize(a, 0)
	soon("the memory", func() bool { return e.api.MemoryMB(b) == 7000 })
	soon("its limit", func() bool { return has(e.get(b)) })
	// So is what becomes free without a container of this service.
	e.api.Node(n1, "", 8000)
	if c := e.resize(a, 2000); has(c) {
		t.Errorf("without room: %+v", c)
	}
	// While nothing happens it looks only now and then.
	time.Sleep(300 * time.Millisecond)
	looks := e.api.Count("resources")
	time.Sleep(time.Second)
	if more := e.api.Count("resources") - looks; more > 2 {
		t.Errorf("%d looks in a quiet second", more)
	}
	e.api.Node(n1, "", 10000)
	e.api.Settle()
	soon("what became free", func() bool { return e.api.MemoryMB(a) == 2000 })
	n := e.api.Count("get")
	for range 20 {
		e.get(b)
	}
	if more := e.api.Count("get") - n; more > 1 {
		t.Errorf("%d reads of what the stream says", more)
	}
	// What it says is seen at once, too.
	e.api.Set(b, func(c *nodescontrol.Container) { c.State = nodescontrol.StateExited })
	if c := e.get(b); c.State != target.Ended {
		t.Errorf("%+v", c)
	}
}

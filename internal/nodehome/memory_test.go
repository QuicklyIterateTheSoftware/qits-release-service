package nodehome_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/nodehome"
	"qits.wohlben.eu/qits-release-service/internal/nodehome/nodehometest"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// small is ws-proof listed, with that much memory.
func small(t *testing.T, usableMB int) *env {
	e := setup(t)
	e.api.Node(n1, "", usableMB)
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
	if c := e.resize(a, 1000); !has(c) || e.api.MemoryMB(a) != 6000 {
		t.Errorf("its next step: %+v with a limit of %d MB", c, e.api.MemoryMB(a))
	}
	e.pass(3 * time.Minute)
	e.look()
	if c := e.get(a); !has(c) || e.api.MemoryMB(a) != 1000 {
		t.Errorf("lowered: %+v with a limit of %d MB", c, e.api.MemoryMB(a))
	}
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
		e.resize(a, 8500)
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
	if c := e.resize(a, 4000); has(c) || c.GrantedMB != 2048 || c.HeldMB != 4000 {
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
	if _, err := e.Places().HoldVolume(t.Context(), "rel-c", nil); err == nil {
		t.Error("a request began without room in the allotment")
	}
}

// What a node can never give is refused at once (criterion 6), and whether another one could.
func TestAStepThatNeverFits(t *testing.T) {
	e := small(t, 10000)
	a := e.request("rel-a")
	e.api.Node(n2, "workstation", 14000)
	e.list("ws-proof", "workstation")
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
	if c := e.resize(a, 8900); !has(c) {
		t.Errorf("the most that fits: %+v", c)
	}
	// Nor does a node of which nobody knows how large it is.
	e.api.Node(n3, "laptop", 0)
	e.list("ws-proof", "laptop")
	_, err := e.Containers().Resize(t.Context(), a, 25000)
	if never, _ := errors.AsType[*target.NeverFitsError](err); never == nil || never.Nowhere {
		t.Errorf("a node of unknown size: %+v, %v", never, err)
	}
	// Whoever does not answer does not make a step fail.
	e.pass(time.Minute)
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

// Beside the image builder of a small node there is less for one step, also while the builder is
// only switched on (qits-laptop has 13396 MB, its builder 6144).
func TestAStepBesideTheImageBuilder(t *testing.T) {
	for _, accepted := range []bool{true, false} {
		e := small(t, 13396)
		a := e.request("rel-a")
		e.api.Node(n2, "workstation", 12900)
		e.list("ws-proof", "workstation")
		e.resize(a, 0)
		free := func() int {
			rooms, err := e.Places().Room(t.Context())
			e.ok(err)
			if rooms[0].TargetID != n1 {
				t.Fatalf("%+v", rooms)
			}
			return rooms[0].FreeMB
		}
		if got := free(); got != 13396-1024 {
			t.Errorf("without a builder: %d MB", got)
		}
		e.builder(6144, accepted)
		e.pass(time.Minute)
		if got := free(); got != 13396-1024-6144 {
			t.Errorf("accepted %v: %d MB are free", accepted, got)
		}
		_, err := e.Containers().Resize(t.Context(), a, 6700)
		never, _ := errors.AsType[*target.NeverFitsError](err)
		if never == nil || never.Nowhere || never.MostMB != 6228 || !strings.Contains(never.Detail, "at most 6228 MB for one step beside its image builder, which has 6144 MB, and it needs 6700 MB") {
			t.Errorf("accepted %v: %+v, %v", accepted, never, err)
		}
		_, err = e.Containers().Resize(t.Context(), a, 13000)
		if never, _ := errors.AsType[*target.NeverFitsError](err); never == nil || !never.Nowhere || !strings.Contains(never.Detail, "image builder") {
			t.Errorf("accepted %v: on no node: %+v, %v", accepted, never, err)
		}
		if c := e.resize(a, 6228); !has(c) {
			t.Errorf("accepted %v: the most that fits: %+v", accepted, c)
		}
		// Switched off, it is no reason any more.
		e.resize(a, 0)
		e.exec(`update release_image_builder set enabled = false`)
		if accepted {
			_, err = e.api.GiveUp(t.Context(), "builder")
			e.ok(err)
			e.api.Sweep()
		}
		if c := e.resize(a, 12000); !has(c) {
			t.Errorf("accepted %v: without the builder: %+v", accepted, c)
		}
	}
}

// A request finds no place on a node whose memory the image builder is about to take.
func TestARequestLeavesRoomForTheImageBuilder(t *testing.T) {
	e := small(t, 9000)
	e.builder(6144, false)
	if _, err := e.Places().HoldVolume(t.Context(), "rel-a", nil); !errors.Is(err, system.ErrTargetsBusy) {
		t.Errorf("a typical one needs 4000 MB, and 1832 are left: %v", err)
	}
	e.exec(`update release_image_builder set enabled = false`)
	if v := e.hold("rel-a"); v.TargetID != n1 {
		t.Errorf("%+v", v)
	}
}

// A container that finds no room waits here with the reason, and no second one is asked for.
func TestAContainerWaitsForRoom(t *testing.T) {
	e := small(t, 10000)
	a := e.request("rel-a")
	e.hold("rel-b")
	e.resize(a, 8500)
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

// A container that waits for its place has its turn like a step that waits for memory: neither a
// younger step nor a younger container overtakes it, and it does not overtake an older step. Its
// turn ends when its step does not ask any more.
func TestAContainerIsNotOvertaken(t *testing.T) {
	e := small(t, 10000)
	a, z := e.request("rel-a"), ""
	e.hold("rel-b")
	e.pass(3 * time.Minute)
	z = e.request("rel-z")
	e.resize(a, 8800) // 1072 MB are free
	if c := e.start("rel-b", 1); c.State != target.Queued || c.RoomMB != 2048 || !strings.Contains(c.Detail, "no space available: 2048 MiB were asked for, and the most that a fitting node has free is 1072 MiB") {
		t.Fatalf("%+v", c)
	}
	if c := e.resize(z, 900); has(c) || !strings.Contains(c.Detail, "kept for release requests before") {
		t.Errorf("the younger step overtook the container: %+v", c)
	}
	e.force("rel-y")
	e.resize(a, 7000) // 2872 MB
	if c := e.start("rel-y", 1); c.State != target.Queued || c.RoomMB != 2048 || !strings.Contains(c.Detail, "kept for release requests before") {
		t.Errorf("the younger container overtook it: %+v", c)
	}
	e.pass(2 * time.Minute)
	if c := e.start("rel-b", 1); c.State != target.Running {
		t.Errorf("its turn: %+v", c)
	}

	// Behind an older step that waits.
	e = small(t, 10000)
	a, b := e.request("rel-a"), e.request("rel-b")
	e.force("rel-c")
	e.resize(a, 5000)
	e.resize(b, 7000)
	if c := e.start("rel-c", 1); c.State != target.Queued || c.RoomMB != 2048 || e.api.Count("put") != 2 {
		t.Errorf("it overtook the older step: %+v", c)
	}

	// Nobody waits for one that is not asked for any more.
	e = small(t, 10000)
	a = e.request("rel-a")
	e.force("rel-b")
	e.pass(time.Minute)
	z = e.request("rel-z")
	e.resize(a, 8800)
	e.start("rel-b", 1)
	if c := e.resize(z, 700); has(c) {
		t.Errorf("while it is asked for: %+v", c)
	}
	e.pass(4 * time.Minute)
	if c := e.resize(z, 700); !has(c) {
		t.Errorf("once it is not: %+v", c)
	}
}

// unmade are files of which the directories of one request cannot be made.
type unmade struct {
	nodehome.Files
	key string
}

func (u unmade) Prepare(ctx context.Context, a nodehome.Ask) error {
	if a.WorkKey == u.key {
		return &nodehome.NotReady{Why: "its directory cannot be made"}
	}
	return u.Files.Prepare(ctx, a)
}

// The step of a request whose directory fails again and again fails with the reason.
func TestAStepFailsWithItsDirectory(t *testing.T) {
	e := small(t, 10000)
	e.hold("rel-a")
	e.files.Before = func(call string) error {
		if call == "prepare" {
			return &nodehome.Failed{Why: "the disk is full"}
		}
		return nil
	}
	_, err := e.Containers().Start(t.Context(), spec("rel-a", 1))
	if refused, _ := errors.AsType[*target.RefusedError](err); refused == nil || refused.Detail != "the disk is full" || e.api.Count("put") != 0 {
		t.Errorf("%v", err)
	}
	// Run again, it gets its container once the directory can be made.
	e.files.Before = nil
	if c := e.start("rel-a", 1); c.State != target.Running {
		t.Errorf("%+v", c)
	}
}

// One that had the first turn and cannot be made any more loses it after three minutes; one
// that only waits for room keeps it for as long as its step asks.
func TestATurnOfOneThatCannotBeMadeEnds(t *testing.T) {
	for _, made := range []bool{true, false} {
		e := small(t, 10000)
		a := e.request("rel-a")
		e.force("rel-b")
		e.pass(time.Minute)
		e.force("rel-c")
		e.api.Turn = "dev-qits-image-builder"
		if c := e.start("rel-b", 1); c.RoomMB != 2048 {
			t.Fatalf("%+v", c)
		}
		n := e.api.Count("put")
		if !made {
			e.api.Turn = ""
			e.resize(a, 128)
			e.Files = unmade{e.files, "rel-b"}
		}
		for i := range 20 {
			e.pass(20 * time.Second)
			e.look()
			_, err := e.Containers().Start(t.Context(), spec("rel-b", 1))
			if made {
				e.ok(err)
			}
			c := e.start("rel-c", 1)
			if ago := time.Duration(i+1) * 20 * time.Second; made && c.State != target.Queued || !made && ago > 5*time.Minute+20*time.Second && c.State != target.Running {
				t.Errorf("made %v, after %s: %+v", made, ago, c)
			}
		}
		if more := e.api.Count("put") - n; made && more > 4 {
			t.Errorf("asked %d times", more)
		}
	}
}

// The turn of another service holds up new containers, in their order, and no step that runs.
func TestTheTurnOfAnotherService(t *testing.T) {
	e := small(t, 10000)
	a := e.request("rel-a")
	e.hold("rel-b")
	e.pass(time.Minute)
	e.force("rel-c")
	e.api.Turn = "dev-qits-image-builder"
	// As the node is, no request can begin there, whatever is free: whoever waits may go
	// elsewhere (moves.go).
	rooms, err := e.Places().Room(t.Context())
	e.ok(err)
	if rooms[0].TargetID != n1 || rooms[0].FreeMB != 0 {
		t.Errorf("%+v", rooms[0])
	}
	if c := e.start("rel-b", 1); c.State != target.Queued || c.RoomMB != 2048 || !strings.Contains(c.Detail, "it is the turn of dev-qits-image-builder") {
		t.Errorf("%+v", c)
	}
	n := e.api.Count("put")
	if c := e.start("rel-c", 1); c.State != target.Queued || c.RoomMB != 2048 || e.api.Count("put") != n {
		t.Errorf("the younger one: %+v", c)
	}
	if c := e.resize(a, 8500); !has(c) {
		t.Errorf("a step that runs: %+v", c)
	}
}

// The size of a node is not read for each step.
func TestAStepReadsNoResources(t *testing.T) {
	e := small(t, 10000)
	a := e.request("rel-a")
	// The loop reads the resources too, and what it serves a step finds taken. So it is held
	// at its next look, before it serves: what is read then is read by a step.
	var hold atomic.Bool
	held, goOn := make(chan struct{}), make(chan struct{})
	e.api.Before = func(call, _ string) error {
		if call == "resources" && hold.CompareAndSwap(true, false) {
			close(held)
			<-goOn
		}
		return nil
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); e.Run(ctx) }()
	defer func() { stop(); close(goOn); <-done }()
	stream := func() bool {
		n := e.api.Count("get")
		e.get(a)
		return e.api.Count("get") == n
	}
	for i := 0; !stream(); i++ {
		if i == 100 {
			t.Fatal("the stream did not come")
		}
		time.Sleep(50 * time.Millisecond)
	}
	hold.Store(true)
	e.api.Refuse(nodehometest.Service) // wakes the loop, and changes nothing else
	select {
	case <-held:
	case <-time.After(10 * time.Second):
		t.Fatal("the loop did not look")
	}
	e.resize(a, 1000)
	n := e.api.Count("resources")
	for mb := 1100; mb < 2000; mb += 100 {
		if c := e.resize(a, mb); !has(c) {
			t.Errorf("%+v", c)
		}
	}
	if more := e.api.Count("resources") - n; more > 0 {
		t.Errorf("nine steps read the resources %d times", more)
	}
}

// With the live stream nobody has to ask: what becomes free is given on at once, and the
// containers are not read one by one.
func TestTheLoopGivesOnWhatBecomesFree(t *testing.T) {
	e := small(t, 10000)
	a, b := e.request("rel-a"), e.request("rel-b")
	e.resize(a, 8500)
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

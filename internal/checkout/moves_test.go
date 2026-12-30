package checkout_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/target/targettest"
)

// The nodes of the move tests (qits-3964), each with 4000 MB of release
// memory.
var nodes = []string{"target-1", "target-2", "target-3"}

// names names the nodes as qits-system does.
type names struct{}

func (names) TargetNames(context.Context) (map[string]string, error) {
	return map[string]string{"target-1": "workstation", "target-2": "laptop", "target-3": "ws-proof"}, nil
}

// targetOf is the target key's volume is held on.
func (f *fakeSystem) targetOf(key string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.heldVolume(key).TargetID
}

// onNodes runs the fixture's requests on three nodes: each request's
// container goes on the node that holds its volume, a volume held anew
// starts empty, and qits-system's room is what each node has free.
func onNodes(t *testing.T, f *fixture, execs int) *targettest.Fake {
	t.Helper()
	tgt := f.usePipeline(execs)
	tgt.Capacity, tgt.PerTarget = 4000, true
	tgt.Where = f.sys.targetOf
	base := t.TempDir()
	tgt.Volume = func(key string) string {
		d := filepath.Join(base, f.sys.targetOf(key), key)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		return d
	}
	f.sys.rooms = func(bool) []system.Room {
		var out []system.Room
		for _, n := range nodes {
			out = append(out, system.Room{TargetID: n, Name: n, FreeMB: tgt.Free(n)})
		}
		return out
	}
	return tgt
}

// goOn moves the clock on by d, unless a command still does work. The
// commands run in real time: a clock that went on by itself ran a checkout
// into its 900 s limit within 48 passes, a second or two on a busy machine
// (qrels-rr-254). held are the gates the test holds commands at
// (targettest.Fake.Working); time goes on past those.
func (f *fixture) goOn(c *clock, d time.Duration, held ...string) {
	if !f.tgt.Working(held...) {
		c.add(d)
	}
}

// untilMoving is until with the clock going on 20 s a pass in which no
// command works (goOn), for many requests.
func (f *fixture) untilMoving(c *clock, what string, cond func() bool, held ...string) {
	f.t.Helper()
	deadline := time.Now().Add(4 * time.Minute)
	for !cond() {
		if time.Now().After(deadline) {
			f.t.Fatalf("never: %s\ncontainers: %+v\nsteps: %s", what, f.tgt.Containers(), f.describe())
		}
		f.pass()
		f.goOn(c, 20*time.Second, held...)
		time.Sleep(20 * time.Millisecond)
	}
}

// noExecTwice fails when a command ran twice in one container.
func noExecTwice(t *testing.T, tgt *targettest.Fake) {
	t.Helper()
	seen := map[string]bool{}
	for _, r := range tgt.Ran() {
		key := r.ContainerID + "/" + r.ExecID
		if seen[key] {
			t.Fatalf("exec %s ran twice", key)
		}
		seen[key] = true
	}
}

// Ten requests queued on a full node while two others are empty: each
// one that waited a minute moves to a node with room and finishes there.
// No step counts a move as an attempt, and no command runs twice.
func TestTenRequestsWaitingOnAFullNodeMoveAndFinish(t *testing.T) {
	f := newFixture(t)
	tgt := onNodes(t, f, 4)
	c := f.clock()
	// The workstation is full: something else holds all but 100 MB.
	tgt.Take(3900)
	f.repo.Commit("main", ".config/qits/release-steps.yml", "build:\n"+
		"  - name: compile\n    memory: 1500\n    script: 'true'\n")
	var ids []string
	for range 10 {
		r, _ := f.folded()
		ids = append(ids, r.ID)
	}
	f.untilMoving(c, "every request is ready", func() bool {
		for _, id := range ids {
			if !f.all(id, checkout.Ready)() {
				return false
			}
		}
		return true
	})
	on := map[string]int{}
	for _, id := range ids {
		v := f.view(id).Volume
		if v.State.String() != apigen.ReleaseVolumeStateHeld.String() || v.TargetName == nil || *v.TargetName == "target-1" {
			t.Fatalf("request %s did not move off the full node: %+v", id, v)
		}
		on[*v.TargetName]++
		for _, s := range f.steps(id) {
			if s.Attempt > 1 {
				t.Fatalf("step %s of %s counted a move as an attempt: %+v", s.Step, id, s)
			}
		}
	}
	if on["target-2"] == 0 || on["target-3"] == 0 {
		t.Fatalf("the requests did not spread over the empty nodes: %v", on)
	}
	noExecTwice(t, tgt)
}

// A request whose step runs is never moved, by itself or on command; with
// force, it moves once that step ended, and starts no step before.
func TestARequestWithARunningStepIsNeverMoved(t *testing.T) {
	f := newFixture(t)
	tgt := onNodes(t, f, 2)
	c := f.clock()
	gate := filepath.Join(t.TempDir(), "go")
	f.repo.Commit("main", ".config/qits/release-steps.yml", "build:\n"+
		"  - name: fetch\n    memory: 1\n    script: 'while [ ! -f "+gate+" ]; do sleep 0.05; done'\n"+
		"  - name: build\n    memory: 100\n    script: 'true'\n")
	r, _ := f.folded()
	id := r.ID
	f.until("fetch runs", f.stepIs(id, "fetch", apigen.ReleaseStepStateRunning.String()))
	// Its node fills up behind it, and the others are empty.
	tgt.Take(3900)
	for range 10 {
		c.add(time.Minute)
		f.pass()
	}
	if v := f.view(id).Volume; *v.TargetName != "target-1" || v.State.String() != apigen.ReleaseVolumeStateHeld.String() {
		t.Fatalf("a request with a running step moved: %+v", v)
	}
	if _, err := f.s.Relocate(f.ctx, id, "laptop", false, names{}); !errors.Is(err, checkout.ErrStepRuns) {
		t.Fatalf("a move on command while a step runs: %v", err)
	}
	got, err := f.s.Relocate(f.ctx, id, "laptop", true, names{})
	if err != nil || !got.Waits || got.From != "workstation" || got.To != "laptop" {
		t.Fatalf("%+v, %v", got, err)
	}
	fetch := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "fetch")
	f.pass()
	if v := f.view(id).Volume; *v.TargetName != "target-1" {
		t.Fatalf("moved before its step ended: %+v", v)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.until("held on the laptop", func() bool {
		v := f.view(id).Volume
		return v.State.String() == apigen.ReleaseVolumeStateHeld.String() && *v.TargetName == "target-2"
	})
	for _, s := range f.steps(id) {
		if s.ID == fetch.ID && s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
			t.Fatalf("the running step was stopped by the move: %+v", s)
		}
		if s.Generation == fetch.Generation && s.Step == "build" && s.StartedAt != nil {
			t.Fatalf("a step started on the old node after the move was asked: %+v", s)
		}
	}
	f.until("the request is ready", f.all(id, checkout.Ready))
	noExecTwice(t, tgt)
}

// A move on command goes to the node named, or the one with the most
// room; one to its own node, to no node, or with no room anywhere is
// refused. A move by itself waits a minute, and a request moved does not
// move again by itself for some minutes.
func TestRelocateOnCommand(t *testing.T) {
	f := newFixture(t)
	tgt := onNodes(t, f, 2)
	f.clock()
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	id := r.ID
	f.until("the request is ready", f.all(id, checkout.Ready))
	if _, err := f.s.Relocate(f.ctx, id, "workstation", false, names{}); !errors.Is(err, checkout.ErrNotMovable) {
		t.Fatalf("a move to its own node: %v", err)
	}
	if _, err := f.s.Relocate(f.ctx, id, "nowhere", false, names{}); !errors.Is(err, checkout.ErrNoTarget) {
		t.Fatalf("a move to no node: %v", err)
	}
	f.sys.mu.Lock()
	rooms := f.sys.rooms
	f.sys.rooms = func(bool) []system.Room { return []system.Room{{TargetID: "target-1", FreeMB: 4000}} }
	f.sys.mu.Unlock()
	if _, err := f.s.Relocate(f.ctx, id, "", false, names{}); !errors.Is(err, checkout.ErrNoRoom) {
		t.Fatalf("a move with no room elsewhere: %v", err)
	}
	f.sys.mu.Lock()
	f.sys.rooms = rooms
	f.sys.mu.Unlock()
	tgt.Take(1000)
	got, err := f.s.Relocate(f.ctx, id, "", false, names{})
	if err != nil || got.Waits || got.To != "laptop" && got.To != "ws-proof" {
		t.Fatalf("%+v, %v", got, err)
	}
	f.pass()
	f.until("moved", func() bool {
		v := f.view(id).Volume
		return v.State.String() == apigen.ReleaseVolumeStateHeld.String() && v.TargetName != nil && *v.TargetName != "target-1"
	})
	// A done fold keeps its verdict.
	if w := f.worktree(id, apigen.ReleaseWorktreeKindFold.String()); w.State.String() != checkout.Ready {
		t.Fatalf("%+v", w)
	}
	f.sys.mu.Lock()
	named := strings.Join(f.sys.named, ",")
	f.sys.mu.Unlock()
	if named != "target-2" && named != "target-3" {
		t.Fatalf("the hold named %q", named)
	}
}

// A node gone between the ask and the hold: qits-system places the
// request.
func TestAMoveToANodeGoneIsPlacedByQitsSystem(t *testing.T) {
	f := newFixture(t)
	onNodes(t, f, 2)
	f.clock()
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	gone := names{}
	if _, err := f.s.Relocate(f.ctx, r.ID, "laptop", false, gone); err != nil {
		t.Fatal(err)
	}
	f.sqlExec("update release_volume set move_to = 'gone' where request_id = $1", r.ID)
	f.until("held anew", func() bool {
		v := f.view(r.ID).Volume
		f.sys.mu.Lock()
		defer f.sys.mu.Unlock()
		return v.State.String() == apigen.ReleaseVolumeStateHeld.String() && len(f.sys.named) == 1 && len(f.sys.holds) >= 2
	})
	if v := f.view(r.ID).Volume; *v.TargetName != "target-1" {
		t.Fatalf("%+v", v)
	}
}

// A request moved on command after its release published: neither the
// publish nor its image runs again on the new node; the phase passes with
// what was published.
func TestAMoveDoesNotPublishAgain(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	r, rel := imageAndPackageRelease(t, f)
	id := f.untilImageLease(r, rel, "")
	code0 := 0
	f.sys.set(id, system.Exited, &code0, false)
	if out := f.publishUntil(r, rel); out.State != requests.PhasePassed {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
	publishes, images := f.publishLeases(), len(f.imageLeases())
	if _, err := f.s.Relocate(f.ctx, r.ID, "laptop", false, names{}); err != nil {
		t.Fatal(err)
	}
	c.add(time.Minute)
	f.until("held on the laptop", f.heldOnTarget2(r.ID))
	if err := f.s.Republish(f.ctx, r.ID, rel.Version); err != nil {
		t.Fatal(err)
	}
	out := f.publishUntil(r, rel)
	if out.State != requests.PhasePassed || len(out.Published) != 2 {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
	if f.publishLeases() != publishes || len(f.imageLeases()) != images {
		t.Fatalf("published %d→%d, images %d→%d\n%s", publishes, f.publishLeases(), images, len(f.imageLeases()), f.describe())
	}
	if st := f.publishStep(r); st.State.String() != apigen.ReleaseStepStateSkipped.String() || !strings.Contains(detail(st.Detail), "published at this commit already") {
		t.Fatalf("%+v\n%s", st, f.describe())
	}
}

// ranScripts counts the commands whose script holds marker.
func ranScripts(tgt *targettest.Fake, marker string) int {
	n := 0
	for _, r := range tgt.Ran() {
		if strings.Contains(r.Script, marker) {
			n++
		}
	}
	return n
}

// onRooms makes qits-system's capacity read answer free MB on each other
// node, and the workstation's own free memory.
func onRooms(f *fixture, tgt *targettest.Fake, free int) {
	f.sys.mu.Lock()
	defer f.sys.mu.Unlock()
	f.sys.rooms = func(bool) []system.Room {
		return []system.Room{
			{TargetID: "target-1", Name: "workstation", FreeMB: tgt.Free("target-1")},
			{TargetID: "target-2", Name: "laptop", FreeMB: free},
			{TargetID: "target-3", Name: "ws-proof", FreeMB: free},
		}
	}
}

// The qingl-rr-17 replay (qits-3997): its build and tests passed on the
// workstation, and only its small report step was left, waiting for
// memory there while ws-proof had room. It is not moved: a move would
// throw the passed work away and run it again. It finishes on its node
// once the memory is free, and no step runs twice.
func TestARequestThatPassedItsBuildStaysForItsLastStep(t *testing.T) {
	f := newFixture(t)
	tgt := onNodes(t, f, 2)
	c := f.clock()
	gate := filepath.Join(t.TempDir(), "go")
	f.repo.Commit("main", ".config/qits/release-steps.yml", "build:\n"+
		"  - name: compile\n    memory: 1500\n    script: 'echo compile-ran; while [ ! -f "+gate+" ]; do sleep 0.05; done'\n"+
		"  - name: unit tests\n    memory: 100\n    script: 'echo tests-ran'\n"+
		"  - name: reports\n    memory: 1600\n    script: 'echo reports-ran'\n")
	r, _ := f.folded()
	id := r.ID
	f.until("compile runs", f.stepIs(id, "compile", apigen.ReleaseStepStateRunning.String()))
	// The container keeps compile's 1500 MB for the unit tests (keep,
	// qits-4219); the report step needs more, and grows it.
	// The workstation fills up behind it; the other nodes are empty.
	tgt.Take(3900)
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.until("the report step waits for memory", func() bool {
		s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "reports")
		return s.State.String() == apigen.ReleaseStepStateLeased.String() && strings.Contains(detail(s.Detail), "memory")
	})
	compile := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "compile")
	if compile.State.String() != apigen.ReleaseStepStateSucceeded.String() || f.step(id, apigen.ReleaseWorktreeKindFold.String(), "unit tests").State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("the build did not pass before the report step: %s", f.describe())
	}
	for range 30 {
		c.add(20 * time.Second)
		f.pass()
	}
	if v := f.view(id).Volume; v.State.String() != apigen.ReleaseVolumeStateHeld.String() || *v.TargetName != "target-1" {
		t.Fatalf("a request whose build passed moved for its last step: %+v\n%s", v, f.describe())
	}
	tgt.Take(-3900)
	f.until("the request is ready", f.all(id, checkout.Ready))
	if v := f.view(id).Volume; *v.TargetName != "target-1" {
		t.Fatalf("moved: %+v", v)
	}
	for _, s := range f.steps(id) {
		if s.State.String() == apigen.ReleaseStepStateSuperseded.String() || s.Attempt > 1 {
			t.Fatalf("a step was thrown away or run again: %+v\n%s", s, f.describe())
		}
	}
	if got := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "compile"); got.ID != compile.ID {
		t.Fatalf("compile was planned again: %+v", got)
	}
	for _, m := range []string{"compile-ran", "tests-ran", "reports-ran"} {
		if n := ranScripts(tgt, m); n != 1 {
			t.Fatalf("%s: %d runs", m, n)
		}
	}
	noExecTwice(t, tgt)
}

// compileWaits is a condition: the fold's compile step waits for memory.
func (f *fixture) compileWaits(id string) func() bool {
	return func() bool {
		for _, w := range f.view(id).Worktrees {
			if w.Kind.String() == apigen.ReleaseWorktreeKindFold.String() {
				s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "compile")
				return s.State.String() == apigen.ReleaseStepStateLeased.String() && strings.Contains(detail(s.Detail), "memory")
			}
		}
		return false
	}
}

// A request whose checkout and platform checks passed, and whose own
// compile waits on a full node, is not moved while no other node has room
// for that step by qits-system's count (qits-3997). Once one has, it
// moves there and finishes there.
func TestARequestMovesOnlyToANodeWithRoomForItsNextStep(t *testing.T) {
	f := newFixture(t)
	tgt := onNodes(t, f, 2)
	c := f.clock()
	// 1000 MB free: the checkout and the platform's checks run; compile
	// does not.
	tgt.Take(3000)
	f.repo.Commit("main", ".config/qits/release-steps.yml", "build:\n"+
		"  - name: compile\n    memory: 1500\n    script: 'echo compile-ran'\n")
	r, _ := f.folded()
	id := r.ID
	f.until("compile waits for memory", f.compileWaits(id))
	onRooms(f, tgt, 1200)
	for range 30 {
		c.add(20 * time.Second)
		f.pass()
	}
	if v := f.view(id).Volume; *v.TargetName != "target-1" {
		t.Fatalf("moved to a node with no room for its step: %+v\n%s", v, f.describe())
	}
	// Room now: it moves, as one that waited long already.
	onRooms(f, tgt, 4000)
	f.until("held on another node", func() bool {
		v := f.view(id).Volume
		return v.State.String() == apigen.ReleaseVolumeStateHeld.String() && v.TargetName != nil && *v.TargetName != "target-1"
	})
	f.until("the request is ready", f.all(id, checkout.Ready))
	if n := ranScripts(tgt, "compile-ran"); n != 1 {
		t.Fatalf("compile ran %d times", n)
	}
	noExecTwice(t, tgt)
}

// The step needs 1500 MB and the other nodes have 1780 MB free, but a request's container is
// asked for with 2048 MB there: moved, it would not begin (qits-5342).
func TestARequestMovesOnlyWhereItCanBegin(t *testing.T) {
	f := newFixture(t)
	tgt := onNodes(t, f, 2)
	c := f.clock()
	tgt.Take(3000)
	f.repo.Commit("main", ".config/qits/release-steps.yml", "build:\n"+
		"  - name: compile\n    memory: 1500\n    script: 'echo compile-ran'\n")
	r, _ := f.folded()
	f.until("compile waits for memory", f.compileWaits(r.ID))
	others := func(free int) {
		f.sys.mu.Lock()
		defer f.sys.mu.Unlock()
		f.sys.rooms = func(bool) []system.Room {
			return []system.Room{
				{TargetID: "target-1", Name: "workstation", FreeMB: tgt.Free("target-1")},
				{TargetID: "target-2", Name: "laptop", FreeMB: free, BeginsMB: 2048},
				{TargetID: "target-3", Name: "ws-proof", FreeMB: free, BeginsMB: 2048},
			}
		}
	}
	others(1780)
	for range 30 {
		c.add(20 * time.Second)
		f.pass()
	}
	if v := f.view(r.ID).Volume; *v.TargetName != "target-1" {
		t.Fatalf("moved to where it cannot begin: %+v\n%s", v, f.describe())
	}
	others(2048)
	f.until("held on another node", func() bool {
		v := f.view(r.ID).Volume
		return v.State.String() == apigen.ReleaseVolumeStateHeld.String() && v.TargetName != nil && *v.TargetName != "target-1"
	})
}

// A request whose step just began to wait is not moved, however much room
// the others have: it moves only once that step waited MoveWait
// (qits-3997). Its node frees up within the minute, and it finishes there.
func TestABriefWaitDoesNotMove(t *testing.T) {
	f := newFixture(t)
	tgt := onNodes(t, f, 2)
	c := f.clock()
	tgt.Take(3000)
	f.repo.Commit("main", ".config/qits/release-steps.yml", "build:\n"+
		"  - name: compile\n    memory: 1500\n    script: 'true'\n")
	r, _ := f.folded()
	id := r.ID
	f.until("compile waits for memory", f.compileWaits(id))
	for range 5 {
		c.add(10 * time.Second)
		f.pass()
	}
	if v := f.view(id).Volume; *v.TargetName != "target-1" {
		t.Fatalf("moved after a brief wait: %+v", v)
	}
	tgt.Take(-3000)
	f.until("the request is ready", f.all(id, checkout.Ready))
	if v := f.view(id).Volume; *v.TargetName != "target-1" {
		t.Fatalf("moved: %+v", v)
	}
}

// bound sets how many requests each node takes (qits-4022).
func (f *fakeSystem) bound(places map[string]int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.places = places
}

// mostHeldOn is the most requests target held at once.
func (f *fakeSystem) mostHeldOn(target string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mostOn[target]
}

// The ws-proof replay (qits-4022): on 2026-12-16 about 20:20 UTC ws-proof,
// which builds three requests at once, held nine, as the requests waiting
// on a full workstation moved there by themselves whatever it held. Nine
// requests wait on the workstation; the laptop has memory but no free
// place, ws-proof three. Three move to ws-proof and the six others stay
// where they are; ws-proof never holds more than three. Once the
// workstation frees up, the six finish there.
func TestNineRequestsWaitingMoveOnlyIntoTheThreePlacesANodeHas(t *testing.T) {
	f := newFixture(t)
	tgt := onNodes(t, f, 4)
	c := f.clock()
	f.sys.bound(map[string]int{"target-1": 9, "target-2": 0, "target-3": 3})
	tgt.Take(3900)
	f.repo.Commit("main", ".config/qits/release-steps.yml", "build:\n"+
		"  - name: compile\n    memory: 1000\n    script: 'true'\n")
	var ids []string
	for range 9 {
		r, _ := f.folded()
		ids = append(ids, r.ID)
	}
	onWsProof := func() (on, ready int) {
		for _, id := range ids {
			if v := f.view(id).Volume; v != nil && v.TargetName != nil && *v.TargetName == "target-3" {
				on++
				if f.all(id, checkout.Ready)() {
					ready++
				}
			}
		}
		return on, ready
	}
	f.untilMoving(c, "three requests finish on ws-proof", func() bool {
		_, ready := onWsProof()
		return ready == 3
	})
	for range 20 {
		c.add(20 * time.Second)
		f.pass()
	}
	if on, _ := onWsProof(); on != 3 {
		t.Fatalf("%d requests moved to ws-proof, which builds three at once\n%s", on, f.describe())
	}
	tgt.Take(-3900)
	f.untilMoving(c, "every request is ready", func() bool {
		for _, id := range ids {
			if !f.all(id, checkout.Ready)() {
				return false
			}
		}
		return true
	})
	on := map[string]int{}
	for _, id := range ids {
		on[*f.view(id).Volume.TargetName]++
	}
	if on["target-1"] != 6 || on["target-3"] != 3 || on["target-2"] != 0 {
		t.Fatalf("the requests ended on %v", on)
	}
	if most := f.sys.mostHeldOn("target-3"); most > 3 {
		t.Fatalf("ws-proof held %d requests at once", most)
	}
	// Only the three moved: none was sent to ws-proof to be refused there.
	f.sys.mu.Lock()
	named := strings.Join(f.sys.named, ",")
	f.sys.mu.Unlock()
	if named != "target-3,target-3,target-3" {
		t.Fatalf("the holds named %q", named)
	}
	noExecTwice(t, tgt)
}

// A move whose node filled up before its hold (qits-4022): qits-system
// refuses the hold by name, and the request is held without a node. While
// every node is full it waits unprovisioned, holding no volume, and it
// takes the first place that frees; then it finishes.
func TestAMoveToANodeThatFilledUpWaitsUnprovisionedForAPlace(t *testing.T) {
	f := newFixture(t)
	onNodes(t, f, 2)
	c := f.clock()
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	id := r.ID
	f.until("the request is ready", f.all(id, checkout.Ready))
	f.sys.bound(map[string]int{"target-1": 1, "target-2": 0, "target-3": 1})
	f.sys.occupy("target-3", 1)
	if _, err := f.s.Relocate(f.ctx, id, "", false, names{}); !errors.Is(err, checkout.ErrNoRoom) {
		t.Fatalf("a move with no free place anywhere: %v", err)
	}
	f.sys.free("target-3")
	got, err := f.s.Relocate(f.ctx, id, "", false, names{})
	if err != nil || got.To != "ws-proof" {
		t.Fatalf("%+v, %v", got, err)
	}
	// Before the hold, others take ws-proof's place and the workstation's.
	f.sys.occupy("target-3", 1)
	f.sys.occupy("target-1", 1)
	// It asks ws-proof for a minute and a half first (qits-4373).
	f.untilMoving(c, "it waits for a place", func() bool {
		v := f.view(id).Volume
		return v.State.String() == apigen.ReleaseVolumeStateCommissioning.String() && v.TargetName == nil && strings.Contains(detail(v.Detail), "waits for a place")
	})
	for range 5 {
		f.pass()
	}
	if v := f.view(id).Volume; v.State.String() != apigen.ReleaseVolumeStateCommissioning.String() || v.TargetName != nil {
		t.Fatalf("held while every node is full: %+v", v)
	}
	f.sys.free("target-3")
	f.until("held on ws-proof", func() bool {
		v := f.view(id).Volume
		return v.State.String() == apigen.ReleaseVolumeStateHeld.String() && *v.TargetName == "target-3"
	})
	f.until("the request is ready", f.all(id, checkout.Ready))
	f.sys.mu.Lock()
	defer f.sys.mu.Unlock()
	if len(f.sys.forced) != 0 || slices.ContainsFunc(f.sys.named, func(n string) bool { return n != "target-3" }) {
		t.Fatalf("named %v, forced %v", f.sys.named, f.sys.forced)
	}
}

// A request lost with its node while every other node holds as many
// requests as it builds at once (qits-4022): it is not pushed onto one. It
// waits unprovisioned until a place frees, then runs there and finishes.
func TestALostRequestWaitsUnprovisionedWhileEveryOtherNodeIsFull(t *testing.T) {
	f, _, id := pipelined(t, 2, "while [ ! -f /workspace/go ]; do sleep 0.05; done")
	f.until("fetch runs", f.stepIs(id, "fetch", apigen.ReleaseStepStateRunning.String()))
	// The workstation goes offline (no place for anyone), the laptop is
	// full, and ws-proof takes no request.
	f.sys.bound(map[string]int{"target-1": 1, "target-2": 1, "target-3": 0})
	f.sys.occupy("target-1", 1)
	f.sys.occupy("target-2", 1)
	f.loseNode(id)
	f.until("it waits for a place", func() bool {
		v := f.view(id).Volume
		return v.State.String() == apigen.ReleaseVolumeStateCommissioning.String() && v.TargetName == nil && strings.Contains(detail(v.Detail), "waits for a place")
	})
	for range 5 {
		f.pass()
	}
	if v := f.view(id).Volume; v.TargetName != nil {
		t.Fatalf("held while every node is full: %+v", v)
	}
	f.sys.free("target-2")
	f.until("the request is ready", f.all(id, checkout.Ready))
	if v := f.view(id).Volume; *v.TargetName != "target-2" {
		t.Fatalf("%+v", v)
	}
}

// A person's move by name (qits-4022): to a node that holds as many
// requests as it builds at once it is refused with the reason, and with
// force it goes there anyway, past the bound.
func TestAMoveByNameToAFullNodeNeedsForce(t *testing.T) {
	f := newFixture(t)
	onNodes(t, f, 2)
	f.clock()
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	id := r.ID
	f.until("the request is ready", f.all(id, checkout.Ready))
	f.sys.bound(map[string]int{"target-3": 1})
	f.sys.occupy("target-3", 1)
	_, err := f.s.Relocate(f.ctx, id, "ws-proof", false, names{})
	if !errors.Is(err, checkout.ErrTargetFull) || !strings.Contains(err.Error(), "ws-proof") {
		t.Fatalf("a move by name to a full node: %v", err)
	}
	got, err := f.s.Relocate(f.ctx, id, "ws-proof", true, names{})
	if err != nil || got.To != "ws-proof" || got.Waits {
		t.Fatalf("%+v, %v", got, err)
	}
	f.until("held on ws-proof", func() bool {
		v := f.view(id).Volume
		return v.State.String() == apigen.ReleaseVolumeStateHeld.String() && *v.TargetName == "target-3"
	})
	f.until("the request is ready", f.all(id, checkout.Ready))
	if most := f.sys.mostHeldOn("target-3"); most != 2 {
		t.Fatalf("ws-proof held %d at most, not the 2 the force put there", most)
	}
	f.sys.mu.Lock()
	forced := strings.Join(f.sys.forced, ",")
	f.sys.mu.Unlock()
	if forced != f.view(id).Volume.WorkKey {
		t.Fatalf("forced holds: %q", forced)
	}
	// The force went with that move: the next one is bounded again.
	var force bool
	if err := f.s.DB.QueryRow(f.ctx, "select move_force from release_volume where request_id = $1", id).Scan(&force); err != nil || force {
		t.Fatalf("move_force = %v, %v", force, err)
	}
}

// resumed sets up the 2026-12-17 11:20 case (qits-4037): qlana-rr-56 ran
// on qits-laptop, which builds one request at once, and waited at a gate
// there; qplam-rr-48 was given the laptop's place meanwhile. Then a new
// fold resumes qlana-rr-56. While the laptop is full, qits-system refuses
// its container there. It answers the request and the number of
// containers it started on the laptop.
func resumed(t *testing.T, places map[string]int) (*fixture, *targettest.Fake, string, *atomic.Bool, func() int) {
	f := newFixture(t)
	tgt := onNodes(t, f, 2)
	c := f.clock()
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	f.sys.bound(map[string]int{"target-1": 0, "target-2": 1, "target-3": 0})
	r, _ := f.folded()
	id := r.ID
	f.until("the request is ready on the laptop", f.all(id, checkout.Ready))
	key := f.view(id).Volume.WorkKey
	if on := *f.view(id).Volume.TargetName; on != "target-2" {
		t.Fatalf("on %s", on)
	}
	var full atomic.Bool
	full.Store(true)
	var onLaptop atomic.Int32
	tgt.Refuse = func(s target.Spec) error {
		if s.WorkKey != key || f.sys.targetOf(key) != "target-2" {
			return nil
		}
		if full.Load() {
			return target.ErrTargetFull
		}
		onLaptop.Add(1)
		return nil
	}
	c.add(10 * time.Minute)
	f.sys.occupy("target-2", 1) // qplam-rr-48
	f.sys.bound(places)
	f.fold(f.request(id), requests.Folded, map[string]string{"resume.txt": "a new fold"})
	return f, tgt, id, &full, func() int { return int(onLaptop.Load()) }
}

// With a free place on ws-proof, the request that resumed onto the full
// laptop moves there and finishes; the laptop never runs it beside
// qplam-rr-48.
func TestARequestThatResumesOntoItsFullNodeMovesToAFreePlace(t *testing.T) {
	f, _, id, _, laptop := resumed(t, map[string]int{"target-1": 0, "target-2": 1, "target-3": 1})
	f.until("it is held on ws-proof", func() bool {
		v := f.view(id).Volume
		return v.State.String() == apigen.ReleaseVolumeStateHeld.String() && v.TargetName != nil && *v.TargetName == "target-3"
	})
	f.until("the request is ready", f.all(id, checkout.Ready))
	if n := laptop(); n != 0 {
		t.Fatalf("%d containers of it ran on the full laptop", n)
	}
	f.sys.mu.Lock()
	defer f.sys.mu.Unlock()
	if strings.Join(f.sys.named, ",") != "target-3" || len(f.sys.forced) != 0 {
		t.Fatalf("named %v, forced %v", f.sys.named, f.sys.forced)
	}
}

// With no free place anywhere, the request does not begin to move
// (qits-4373): it keeps its volume and waits in the queue, running nothing
// on the full laptop; when qplam-rr-48 ends, it finishes there on that
// volume. On 2026-12-21 at 23:59Z qrels-rr-250 had its volume purged here,
// and came back to the same node 5 min 53 s later with nothing prepared.
func TestARequestThatResumesOntoItsFullNodeWaitsInTheQueue(t *testing.T) {
	f, _, id, full, laptop := resumed(t, map[string]int{"target-1": 0, "target-2": 1, "target-3": 0})
	f.until("it waits for a place", f.waitsOnItsVolume(id))
	gen := f.worktree(id, apigen.ReleaseWorktreeKindFold.String()).Generation
	for range 5 {
		f.pass()
	}
	// A request opened later takes no place before it.
	later, _ := f.folded()
	f.pass()
	if v := f.view(id).Volume; v.State.String() != apigen.ReleaseVolumeStateHeld.String() || *v.TargetName != "target-2" || laptop() != 0 {
		t.Fatalf("it did not keep its volume and wait: %+v, %d containers", v, laptop())
	}
	full.Store(false)
	f.sys.free("target-2")
	// qits-system does not count the request that waits; the fake does.
	f.sys.bound(map[string]int{"target-1": 0, "target-2": 2, "target-3": 0})
	f.pass()
	if v := f.view(later.ID).Volume; v.State.String() != apigen.ReleaseVolumeStateCommissioning.String() {
		t.Fatalf("a later request took its place: %+v", v)
	}
	f.until("the request is ready", f.all(id, checkout.Ready))
	if v := f.view(id).Volume; *v.TargetName != "target-2" {
		t.Fatalf("%+v", v)
	}
	if n := laptop(); n == 0 {
		t.Fatal("it never ran on the laptop once the place was free")
	}
	if g := f.worktree(id, apigen.ReleaseWorktreeKindFold.String()).Generation; g != gen {
		t.Fatalf("its fold was prepared again: move %d, not %d", g, gen)
	}
	f.sys.mu.Lock()
	defer f.sys.mu.Unlock()
	if slices.Contains(f.sys.releases, f.workKey(id)) {
		t.Fatal("its volume was purged with nowhere to go")
	}
}

// overBound sets up the 2026-12-17 17:22 case (qits-4049): ws-proof runs
// three requests at once and holds three. Two run compile; the third waits
// for memory there, running no step. Then the requests' estimate rises and
// ws-proof runs only two at once, with places, the others as given. It
// answers the three requests, the one that waits last.
// overBoundCase is what overBound set up.
type overBoundCase struct {
	*fixture
	tgt     *targettest.Fake
	c       *clock
	gate    string
	running []string
	waiting string
}

func overBound(t *testing.T, places map[string]int) overBoundCase {
	f := newFixture(t)
	tgt := onNodes(t, f, 4)
	c := f.clock()
	gate := filepath.Join(t.TempDir(), "go")
	f.sys.bound(map[string]int{"target-1": 0, "target-2": 0, "target-3": 3})
	// prepare passed on ws-proof first: a move by itself (qits-3997) would
	// keep the waiting request there; only the bound moves it.
	f.repo.Commit("main", ".config/qits/release-steps.yml", "build:\n"+
		"  - name: prepare\n    memory: 1\n    script: 'true'\n"+
		"  - name: compile\n    memory: 1500\n    script: 'while [ ! -f "+gate+" ]; do sleep 0.05; done'\n")
	var ids []string
	for range 3 {
		r, _ := f.folded()
		ids = append(ids, r.ID)
	}
	compiling := func() (running []string, waiting string) {
		for _, id := range ids {
			if f.stepIs(id, "compile", apigen.ReleaseStepStateRunning.String())() {
				running = append(running, id)
			} else {
				waiting = id
			}
		}
		return running, waiting
	}
	f.untilMoving(c, "two requests compile on ws-proof and the third waits for memory", func() bool {
		running, waiting := compiling()
		return len(running) == 2 && f.compileWaits(waiting)()
	}, gate)
	running, waiting := compiling()
	for _, id := range ids {
		if on := f.sys.targetOf(f.view(id).Volume.WorkKey); on != "target-3" {
			t.Fatalf("request %s is on %s, not ws-proof", id, on)
		}
	}
	f.sys.bound(places)
	t.Cleanup(func() { _ = os.WriteFile(gate, nil, 0o600) })
	return overBoundCase{fixture: f, tgt: tgt, c: c, gate: gate, running: running, waiting: waiting}
}

// The request over ws-proof's lowered bound that runs no step moves to the
// laptop's free place and finishes there. The two that run compile stay on
// ws-proof, and their step is never stopped.
func TestARequestOverALoweredBoundMovesToAFreePlace(t *testing.T) {
	f := overBound(t, map[string]int{"target-1": 0, "target-2": 1, "target-3": 2})
	tgt, running, waiting := f.tgt, f.running, f.waiting
	f.untilMoving(f.c, "the waiting request is held on the laptop", func() bool {
		v := f.view(waiting).Volume
		return v.State.String() == apigen.ReleaseVolumeStateHeld.String() && v.TargetName != nil && *v.TargetName == "target-2"
	}, f.gate)
	for _, id := range running {
		if !f.stepIs(id, "compile", apigen.ReleaseStepStateRunning.String())() {
			t.Fatalf("request %s's compile was stopped: %s", id, f.describe())
		}
		if v := f.view(id).Volume; *v.TargetName != "target-3" || v.State.String() != apigen.ReleaseVolumeStateHeld.String() {
			t.Fatalf("a request with a running step moved: %+v", v)
		}
	}
	if err := os.WriteFile(f.gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.untilMoving(f.c, "every request is ready", func() bool {
		for _, id := range append(running, waiting) {
			if !f.all(id, checkout.Ready)() {
				return false
			}
		}
		return true
	})
	for _, id := range running {
		for _, s := range f.steps(id) {
			if s.Step == "compile" && s.Attempt != 1 {
				t.Fatalf("request %s's compile ran again: %+v", id, s)
			}
		}
	}
	if most := f.sys.mostHeldOn("target-2"); most > 1 {
		t.Fatalf("the laptop held %d requests at once", most)
	}
	noExecTwice(t, tgt)
}

// With no free place anywhere, the request over the bound gives its volume
// back and waits unprovisioned in the queue; once a place frees it is
// placed there and finishes. ws-proof then holds no more than it runs.
func TestARequestOverALoweredBoundWaitsInTheQueue(t *testing.T) {
	f := overBound(t, map[string]int{"target-1": 0, "target-2": 0, "target-3": 2})
	running, waiting := f.running, f.waiting
	f.untilMoving(f.c, "it waits for a place", func() bool {
		v := f.view(waiting).Volume
		return v.State.String() == apigen.ReleaseVolumeStateCommissioning.String() && v.TargetName == nil && strings.Contains(detail(v.Detail), "waits for a place")
	}, f.gate)
	for range 5 {
		f.c.add(20 * time.Second)
		f.pass()
	}
	if v := f.view(waiting).Volume; v.TargetName != nil {
		t.Fatalf("held while every node is full: %+v", v)
	}
	for _, id := range running {
		if !f.stepIs(id, "compile", apigen.ReleaseStepStateRunning.String())() {
			t.Fatalf("request %s's compile was stopped: %s", id, f.describe())
		}
	}
	f.sys.bound(map[string]int{"target-1": 1, "target-2": 0, "target-3": 2})
	if err := os.WriteFile(f.gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.untilMoving(f.c, "every request is ready", func() bool {
		for _, id := range append(running, waiting) {
			if !f.all(id, checkout.Ready)() {
				return false
			}
		}
		return true
	})
	if v := f.view(waiting).Volume; *v.TargetName != "target-1" {
		t.Fatalf("%+v", v)
	}
}

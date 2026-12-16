package checkout_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/system"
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

// untilMoving is until with the clock going on 20 s a pass, for many
// requests.
func (f *fixture) untilMoving(c *clock, what string, cond func() bool) {
	f.t.Helper()
	deadline := time.Now().Add(4 * time.Minute)
	for !cond() {
		if time.Now().After(deadline) {
			f.t.Fatalf("never: %s\ncontainers: %+v\nsteps: %s", what, f.tgt.Containers(), f.describe())
		}
		f.pass()
		c.add(20 * time.Second)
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
		if v.State != checkout.VolumeHeld || v.TargetID == nil || *v.TargetID == "target-1" {
			t.Fatalf("request %s did not move off the full node: %+v", id, v)
		}
		on[*v.TargetID]++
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
	f.until("fetch runs", f.stepIs(id, "fetch", checkout.StepRunning))
	// Its node fills up behind it, and the others are empty.
	tgt.Take(3900)
	for range 10 {
		c.add(time.Minute)
		f.pass()
	}
	if v := f.view(id).Volume; *v.TargetID != "target-1" || v.State != checkout.VolumeHeld {
		t.Fatalf("a request with a running step moved: %+v", v)
	}
	if _, err := f.s.Relocate(f.ctx, id, "laptop", false, names{}); !errors.Is(err, checkout.ErrStepRuns) {
		t.Fatalf("a move on command while a step runs: %v", err)
	}
	got, err := f.s.Relocate(f.ctx, id, "laptop", true, names{})
	if err != nil || !got.Waits || got.From != "workstation" || got.To != "laptop" {
		t.Fatalf("%+v, %v", got, err)
	}
	fetch := f.step(id, checkout.KindFold, "fetch")
	f.pass()
	if v := f.view(id).Volume; *v.TargetID != "target-1" {
		t.Fatalf("moved before its step ended: %+v", v)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.until("held on the laptop", func() bool {
		v := f.view(id).Volume
		return v.State == checkout.VolumeHeld && *v.TargetID == "target-2"
	})
	for _, s := range f.steps(id) {
		if s.ID == fetch.ID && s.State != checkout.StepSucceeded {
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
		return v.State == checkout.VolumeHeld && v.TargetID != nil && *v.TargetID != "target-1"
	})
	// A done fold keeps its verdict.
	if w := f.worktree(id, checkout.KindFold); w.State != checkout.Ready {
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
		return v.State == checkout.VolumeHeld && len(f.sys.named) == 1 && len(f.sys.holds) >= 2
	})
	if v := f.view(r.ID).Volume; *v.TargetID != "target-1" {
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
	if st := f.publishStep(r); st.State != checkout.StepSkipped || !strings.Contains(detail(st.Detail), "published at this commit already") {
		t.Fatalf("%+v\n%s", st, f.describe())
	}
}

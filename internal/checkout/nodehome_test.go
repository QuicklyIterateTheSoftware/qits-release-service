package checkout_test

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/nodehome"
	"qits.wohlben.eu/qits-release-service/internal/nodehome/nodehometest"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/releasefiles"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/target/targettest"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// Releases whose containers are nodes-control's (qits-5342): the pipeline over
// internal/nodehome, as main.go wires it.

// atNodesControl runs the commands of the containers at nodes-control in the fake target: one
// box of it stands for each container.
type atNodesControl struct {
	*nodehome.Containers
	f     *fixture
	home  *nodehome.Service
	api   *nodehometest.NodesControl
	files *nodehometest.Files
	boxes *targettest.Fake
	// own runs what is at nodes-control; what has no container there runs in boxes.
	own   *targettest.Fake
	clock *clock
	mu    sync.Mutex
	box   map[string]string
	// real is internal/releasefiles in the place of files (bothparts_test.go).
	real *releasefiles.Service
}

// useNodes runs the steps at nodes-control, on target-1 and target-2 with usableMB each.
func (f *fixture) useNodes(usableMB int) *atNodesControl {
	f.t.Helper()
	boxes := f.usePipeline(2)
	n := &atNodesControl{f: f, api: nodehometest.New(), boxes: boxes, own: boxes, clock: f.clock(), box: map[string]string{},
		files: &nodehometest.Files{PreparerID: map[string]string{}}}
	n.api.Now = n.clock.now
	for i, id := range []string{"target-1", "target-2"} {
		n.api.Node(id, id, usableMB-i)
		n.files.PreparerID[id] = "preparer-" + id
		if _, err := n.api.Put(f.ctx, "preparer-"+id, nodescontrol.Request{Node: id, MemoryMB: 512}); err != nil {
			f.t.Fatal(err)
		}
	}
	n.home = &nodehome.Service{DB: f.s.DB, API: n.api, Files: n.files, Logger: f.s.Log, Now: n.clock.now,
		Subject:   func(context.Context) (string, error) { return nodehometest.Service, nil },
		TypicalMB: func(context.Context) (int, error) { return 2000, nil }}
	n.Containers = n.home.Containers()
	n.list("target-1", "target-2")
	f.s.UsePipeline(n.home.Places(), n, 2)
	return n
}

func (n *atNodesControl) list(names ...string) {
	n.f.t.Helper()
	if _, err := n.home.SetList(n.f.ctx, names, "somebody"); err != nil {
		n.f.t.Fatal(err)
	}
}

// at is the box of a container. What nodes-control does not have any more is gone with
// all that ran in it; on a node that is away it goes on.
func (n *atNodesControl) at(ctx context.Context, id string) (*targettest.Fake, string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	box := n.box[id]
	if !n.api.Known(id) {
		if box != "" {
			n.own.Lose(box)
		}
		return n.boxes, id, nil
	}
	if box != "" {
		return n.own, box, nil
	}
	var c target.Container
	var err error
	if r := n.api.Request(id); len(r.Directories) == 0 || r.Directories[0].Source == nodehome.Root {
		c, err = n.own.Preparer(ctx, r.Node)
	} else {
		c, err = n.own.Start(ctx, target.Spec{OwnerRef: id, WorkKey: filepath.Base(r.Directories[0].Source), Env: r.Environment})
	}
	n.box[id] = c.ID
	return n.own, c.ID, err
}

func (n *atNodesControl) Run(ctx context.Context, id string, e target.Exec) (target.ExecState, error) {
	on, box, err := n.at(ctx, id)
	if err != nil {
		return target.ExecState{}, err
	}
	return on.Run(ctx, box, e)
}

func (n *atNodesControl) State(ctx context.Context, id, exec string) (target.ExecState, error) {
	on, box, err := n.at(ctx, id)
	if err != nil {
		return target.ExecState{}, err
	}
	return on.State(ctx, box, exec)
}

func (n *atNodesControl) Log(ctx context.Context, id, exec, after string) (target.LogPage, error) {
	on, box, err := n.at(ctx, id)
	if err != nil {
		return target.LogPage{}, err
	}
	return on.Log(ctx, box, exec, after)
}

func (n *atNodesControl) Cancel(ctx context.Context, id, exec string) error {
	on, box, err := n.at(ctx, id)
	if err != nil {
		return err
	}
	return on.Cancel(ctx, box, exec)
}

// look is a look at nodes-control.
func (n *atNodesControl) look() {
	n.f.t.Helper()
	if n.real != nil {
		n.lookAtFiles()

	}
	if err := n.home.Pass(n.f.ctx); err != nil {
		n.f.t.Fatal(err)
	}
}

func (n *atNodesControl) until(what string, cond func() bool) {
	n.f.t.Helper()
	n.f.until(what, func() bool { n.look(); return cond() })
}

// away takes a node away for long enough, and empties the volume: elsewhere there is none.
func (n *atNodesControl) away(node string) {
	n.f.t.Helper()
	n.api.Away(node, true)
	for range 17 {
		n.clock.add(20 * time.Second)
		n.look()
	}
	fresh := n.f.t.TempDir()
	n.f.sys.mu.Lock()
	n.f.sys.volume = fresh
	n.f.sys.mu.Unlock()
}

func (n *atNodesControl) nodeOf(id string) string {
	n.f.t.Helper()
	if v := n.f.view(id).Volume; v != nil && v.TargetName != nil {
		return *v.TargetName
	}
	return ""
}

// A release runs at nodes-control from its first step to its last,
// and leaves nothing behind.
func TestAReleaseRunsAtNodesControl(t *testing.T) {
	f := newFixture(t)
	n := f.useNodes(20000)
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	n.until("the request is ready", f.all(r.ID, checkout.Ready))
	if on := n.nodeOf(r.ID); on != "target-1" {
		t.Errorf("it ran on %q", on)
	}
	f.setState(r.ID, requests.Withdrawn, nil)
	n.until("its end", func() bool {
		n.clock.add(time.Minute)
		return f.view(r.ID).Volume.State.String() == apigen.ReleaseVolumeStateReleased.String() && len(n.api.Live()) == 2 && len(n.files.Directories()) == 0
	})
}

// A request whose node is away for five minutes finishes on another one (criterion 7), and
// what still ran on the first one ends when that is back.
func TestARequestFinishesOnAnotherNode(t *testing.T) {
	f := newFixture(t)
	n := f.useNodes(20000)
	gate := filepath.Join(t.TempDir(), "go")
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("while [ ! -f "+gate+" ]; do sleep 0.05; done"))
	r, _ := f.folded()
	n.until("fetch runs", f.stepIs(r.ID, "fetch", apigen.ReleaseStepStateRunning.String()))
	old := n.api.Live()
	n.away("target-1")
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	n.until("the request is ready", func() bool { return n.nodeOf(r.ID) == "target-2" && f.all(r.ID, checkout.Ready)() })
	for _, name := range []string{"checkout", "fetch", "build"} {
		if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), name); s.Attempt > 1 || s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
			t.Errorf("step %s: %s attempt %d", name, s.State, s.Attempt)
		}
	}
	noExecTwice(t, n.boxes)
	n.api.Away("target-1", false)
	n.api.Sweep()
	n.look()
	for _, id := range old {
		if !strings.HasPrefix(id, "preparer-") && n.api.Known(id) {
			t.Errorf("the old container %s is still there", id)
		}
	}
}

// Nothing is published twice after a change of the node (criterion 8): the publish that
// still runs on the first node and the one on the second meet at the store, which takes a
// version once, and once the first is back what runs there is ended.
func TestNothingIsPublishedTwiceAfterAChangeOfTheNode(t *testing.T) {
	f := newFixture(t)
	f.s.Releases = tagReads{gitGithost: f.gh}
	f.sys.shim = t.TempDir()
	begun, gate, stored := filepath.Join(f.sys.shim, "begun"), filepath.Join(f.sys.shim, "go"), filepath.Join(f.sys.shim, "store")
	// The first publish stops right after the store took its files, before it said so.
	shim := "#!/bin/sh\nif [ \"$1\" = publish-artifacts ]; then\n" +
		"  if mkdir " + stored + " 2>/dev/null; then echo published >> " + begun + "; outcome=published; while [ ! -f " + gate + " ]; do sleep 0.05; done\n" +
		"  else echo present >> " + begun + "; outcome=present; fi\n" +
		"  echo \"$QITS_STEP_NONCE \"'qits-release-publish: {\"artifacts\":[{\"id\":\"a1\",\"type\":\"go\",\"name\":\"qits-x\",\"version\":\"" + relGo + "\",\"outcome\":\"'$outcome'\"}]}'\n" +
		"  exit 0\nfi\nexec " + filepath.Join(binDir(t), "qits-release-service") + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(f.sys.shim, "qits-release-service"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	n := f.useNodes(20000)
	r := f.open(requests.Pending)
	rel := f.released(r, goFold(f, r), true)
	publish := func(r store.ReleaseRequest) requests.PublishOutcome {
		out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	n.until("the publish runs", func() bool { publish(r); _, err := os.Stat(begun); return err == nil })
	n.away("target-1")
	var out requests.PublishOutcome
	n.until("the publish phase ends", func() bool { out = publish(r); return out.State != requests.PhasePending })
	if out.State != requests.PhasePassed || n.nodeOf(r.ID) != "target-2" || len(out.Published) != 1 {
		t.Fatalf("on %s: %+v\n%s", n.nodeOf(r.ID), out, f.describe())
	}
	// The first node is back, and its publish could go on.
	n.api.Away("target-1", false)
	n.api.Sweep()
	n.look()
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		n.clock.add(time.Minute)
		n.look()
		f.pass()
		publish(r)
	}
	b, _ := os.ReadFile(begun)
	if got := strings.Fields(string(b)); len(got) != 2 || got[0] != "published" || got[1] != "present" {
		t.Errorf("the store heard %q", got)
	}
	if st := f.publishStep(r); st.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Errorf("%+v", st)
	}
}

// A large step's memory does not stay for all the steps after it, as others use the node too
// (workspaces): while a small one runs it goes back.
func TestTheMemoryOfALargeStepGoesBack(t *testing.T) {
	f := newFixture(t)
	n := f.useNodes(20000)
	gate := filepath.Join(t.TempDir(), "go")
	f.repo.Commit("main", ".config/qits/release-steps.yml", strings.Replace(stepsWith("while [ ! -f "+gate+" ]; do sleep 0.05; done"),
		"build:\n", "build:\n  - name: before\n    memory: 6000\n    script: 'true'\n", 1))
	r, _ := f.folded()
	n.until("the small step runs", f.stepIs(r.ID, "fetch", apigen.ReleaseStepStateRunning.String()))
	most := func() (mb int) {
		for _, id := range n.api.Live() {
			mb = max(mb, n.api.MemoryMB(id))
		}
		return mb
	}
	if got := most(); got != 6000 {
		t.Errorf("right after it: %d MB", got)
	}
	n.clock.add(11 * time.Second)
	if n.look(); most() >= 6000 {
		t.Errorf("later: %d MB", most())
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	n.until("the request is ready", f.all(r.ID, checkout.Ready))
}

// A step whose memory is not free waits in this service and says why (criterion 5).
func TestAStepWaitsForItsMemoryAndSaysWhy(t *testing.T) {
	f := newFixture(t)
	n := f.useNodes(20000)
	// Somebody else has most of both nodes.
	for _, on := range []string{"target-1", "target-2"} {
		if _, err := n.api.Put(f.ctx, "other-"+on, nodescontrol.Request{Node: on, MemoryMB: 15000}); err != nil {
			t.Fatal(err)
		}
	}
	f.repo.Commit("main", ".config/qits/release-steps.yml", strings.Replace(stepsWith("true"), "memory: 100", "memory: 6000", 1))
	r, _ := f.folded()
	n.until("the build waits", func() bool {
		return f.stepIs(r.ID, "build", apigen.ReleaseStepStateLeased.String())() &&
			strings.Contains(detail(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build").Detail), "waits for 6000 MB of release memory: no space available")
	})
	for _, x := range n.boxes.Ran() {
		if x.MemoryMB == 6000 {
			t.Errorf("it began: %+v", x)
		}
	}
	for _, on := range []string{"target-1", "target-2"} {
		if _, err := n.api.GiveUp(f.ctx, "other-"+on); err != nil {
			t.Fatal(err)
		}
	}
	n.until("the request is ready", f.all(r.ID, checkout.Ready))
}

// A request whose container finds no room on its node moves to an empty one, also when what it
// waits for is the turn of a service that is named like a builder.
func TestARequestWhoseContainerFindsNoRoomMoves(t *testing.T) {
	for _, turn := range []string{"", "dev-qits-image-builder"} {
		t.Run("the turn of "+turn, func(t *testing.T) {
			f := newFixture(t)
			n := f.useNodes(20000)
			full := false
			n.api.Before = func(call, id string) error {
				// Somebody takes target-1 right before the first container is asked for.
				if call != "put" || full || strings.HasPrefix(id, "other") {
					return nil
				}
				full = true
				_, err := n.api.Put(f.ctx, "other", nodescontrol.Request{Node: "target-1", MemoryMB: 18000})
				n.api.Turn = turn
				return err
			}
			f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
			r, _ := f.folded()
			n.until("fetch waits", func() bool {
				return f.stepIs(r.ID, "fetch", apigen.ReleaseStepStateLeased.String())() &&
					strings.Contains(detail(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "fetch").Detail), "no space available: 2048 MiB were asked for")
			})
			if on := n.nodeOf(r.ID); on != "target-1" {
				t.Fatalf("it waits on %q", on)
			}
			// A release time leaves such a wait out.
			waits := 0
			if err := f.s.DB.QueryRow(f.ctx, "select count(*) from release_queue_wait where request_id = $1 and step_run_id is not null", r.ID).Scan(&waits); err != nil || waits == 0 {
				t.Errorf("%d waits in the queue, %v", waits, err)
			}
			if turn != "" {
				// On the other node it is not.
				n.api.TurnOn = "target-1"
			}
			n.until("it moves", func() bool {
				if n.nodeOf(r.ID) == "target-2" {
					return true
				}
				n.clock.add(10 * time.Second)
				return false
			})
			n.until("the request is ready", f.all(r.ID, checkout.Ready))
			noExecTwice(t, n.boxes)
		})
	}
}

// A step that fits on no node, even an empty one, fails at once (criterion 6).
func TestAStepThatFitsOnNoNodeFailsAtOnce(t *testing.T) {
	f := newFixture(t)
	n := f.useNodes(20000)
	f.repo.Commit("main", ".config/qits/release-steps.yml", strings.Replace(stepsWith("true"), "memory: 100", "memory: 50000", 1))
	r, _ := f.folded()
	n.until("the build ends", func() bool {
		return f.stepIs(r.ID, "build", apigen.ReleaseStepStateFailed.String())()
	})
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	if !strings.Contains(detail(s.Detail), "no node can give one step 50000 MB") || s.Attempt != 1 {
		t.Errorf("attempt %d: %s", s.Attempt, detail(s.Detail))
	}
}

// moves waits until the request is on node.
func (n *atNodesControl) moves(id, node string) {
	n.f.t.Helper()
	n.until("it moves to "+node, func() bool {
		if n.nodeOf(id) == node {
			return true
		}
		n.clock.add(10 * time.Second)
		return false
	})
}

// A step that others leave no room for on its node goes elsewhere, also after a step that
// passed there, and not back (qlana-rr-255).
func TestAStepThatOthersLeaveNoRoomForMoves(t *testing.T) {
	f := newFixture(t)
	n := f.useNodes(20000)
	gate := filepath.Join(t.TempDir(), "go")
	steps := strings.Replace(stepsWith("while [ ! -f "+gate+" ]; do sleep 0.05; done"), "memory: 100", "memory: 6000", 1)
	f.repo.Commit("main", ".config/qits/release-steps.yml", steps)
	r, _ := f.folded()
	n.until("fetch runs", f.stepIs(r.ID, "fetch", apigen.ReleaseStepStateRunning.String()))
	if on := n.nodeOf(r.ID); on != "target-1" {
		t.Fatalf("it runs on %q", on)
	}
	n.api.Others("target-1", 15000)
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	n.until("build waits", func() bool {
		return strings.Contains(detail(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build").Detail), "not from nodes-control use 15000 MB")
	})
	n.moves(r.ID, "target-2")
	var left []string
	if err := f.s.DB.QueryRow(f.ctx, "select left_for_room from release_volume where request_id = $1", r.ID).Scan(&left); err != nil || !slices.Equal(left, []string{"target-1"}) {
		t.Errorf("it left %q, %v", left, err)
	}
	n.until("the request is ready", f.all(r.ID, checkout.Ready))
	noExecTwice(t, n.boxes)
}

// Another program that takes the memory of a node throws away no long work: the request moves
// once it waited for longer than what it finished took.
func TestFinishedWorkIsWeighedAgainstTheMemoryOfOthers(t *testing.T) {
	f := newFixture(t)
	n := f.useNodes(20000)
	gate := filepath.Join(t.TempDir(), "go")
	f.repo.Commit("main", ".config/qits/release-steps.yml", strings.NewReplacer("memory: 100", "memory: 6000", "timeout: 60", "timeout: 6000").Replace(stepsWith("while [ ! -f "+gate+" ]; do sleep 0.05; done")))
	r, _ := f.folded()
	n.until("fetch runs", f.stepIs(r.ID, "fetch", apigen.ReleaseStepStateRunning.String()))
	n.clock.add(40 * time.Minute)
	n.api.Others("target-1", 15000)
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	n.until("build waits", func() bool {
		return strings.Contains(detail(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build").Detail), "not from nodes-control use 15000 MB")
	})
	began := n.clock.now()
	n.moves(r.ID, "target-2")
	if took := n.clock.now().Sub(began); took < 40*time.Minute || took > 50*time.Minute {
		t.Errorf("40 minutes of work were given up after %s", took)
	}
	n.until("the request is ready", f.all(r.ID, checkout.Ready))
}

// While others leave it no room on any node, a step waits and does not fail, and its ask keeps no
// memory from anybody. It goes back to a node that it left once its own is too small for it.
func TestAStepThatOthersLeaveNoRoomForWaitsAndGoesBack(t *testing.T) {
	f := newFixture(t)
	n := f.useNodes(20000)
	f.sys.mu.Lock()
	f.sys.places = map[string]int{"target-3": 0}
	f.sys.mu.Unlock()
	gate := filepath.Join(t.TempDir(), "go")
	f.repo.Commit("main", ".config/qits/release-steps.yml", strings.NewReplacer("memory: 100", "memory: 6000", "timeout: 60", "timeout: 600").Replace(stepsWith("while [ ! -f "+gate+" ]; do sleep 0.05; done")))
	r, _ := f.folded()
	n.until("fetch runs", f.stepIs(r.ID, "fetch", apigen.ReleaseStepStateRunning.String()))
	n.api.Others("target-1", 15000)
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	n.moves(r.ID, "target-2")
	n.api.Others("target-2", 15000)
	build := func() string { return detail(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build").Detail) }
	n.until("build waits on target-2", func() bool {
		return strings.Contains(build(), "target-2 has at most")
	})
	for range 180 {
		n.clock.add(20 * time.Second)
		n.look()
		f.pass()
	}
	if on := n.nodeOf(r.ID); on != "target-2" || !f.stepIs(r.ID, "build", apigen.ReleaseStepStateLeased.String())() || strings.Contains(build(), "never fits") ||
		!strings.Contains(build(), "waits for 6000 MB of release memory, or for another node with room") {
		t.Fatalf("after an hour on %q: %s", on, build())
	}
	var asked int
	if err := f.s.DB.QueryRow(f.ctx, "select coalesce(max(asked_mb), 0) from release_node_memory where not preparer").Scan(&asked); err != nil || asked != 0 {
		t.Errorf("its ask of %d MB keeps memory from others, %v", asked, err)
	}
	n.api.Others("target-1", 0)
	n.moves(r.ID, "target-1")
	n.until("the request is ready", f.all(r.ID, checkout.Ready))
}

// A step that only waits for memory of others goes to a node with room once the wait is longer
// than what it finished took, and never back to where it waited.
func TestAStepThatWaitsForOthersMovesOnce(t *testing.T) {
	f := newFixture(t)
	n := f.useNodes(20000)
	gate := filepath.Join(t.TempDir(), "go")
	f.repo.Commit("main", ".config/qits/release-steps.yml", strings.NewReplacer("memory: 100", "memory: 6000", "timeout: 60", "timeout: 600").Replace(stepsWith("while [ ! -f "+gate+" ]; do sleep 0.05; done")))
	r, _ := f.folded()
	n.until("fetch runs", f.stepIs(r.ID, "fetch", apigen.ReleaseStepStateRunning.String()))
	// It takes three minutes.
	n.clock.add(3 * time.Minute)
	other := func(on string, mb int) {
		t.Helper()
		if _, err := n.api.Put(f.ctx, "other-"+on, nodescontrol.Request{Node: on, MemoryMB: mb}); err != nil {
			t.Fatal(err)
		}
	}
	other("target-1", 15000)
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waits := func() bool {
		return f.stepIs(r.ID, "build", apigen.ReleaseStepStateLeased.String())() &&
			strings.Contains(detail(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build").Detail), "no space available")
	}
	n.until("build waits", waits)
	for range 12 {
		n.clock.add(10 * time.Second)
		n.look()
		f.pass()
	}
	if on := n.nodeOf(r.ID); on != "target-1" {
		t.Errorf("after two minutes it is on %q, for three minutes of work", on)
	}
	began := n.clock.now()
	n.moves(r.ID, "target-2")
	if took := n.clock.now().Sub(began); took > 10*time.Minute {
		t.Errorf("it moved only after %s more", took)
	}
	other("target-2", 15000)
	if _, err := n.api.GiveUp(f.ctx, "other-target-1"); err != nil {
		t.Fatal(err)
	}
	n.until("build waits again", waits)
	for range 60 {
		n.clock.add(20 * time.Second)
		n.look()
		f.pass()
	}
	if on := n.nodeOf(r.ID); on != "target-2" {
		t.Errorf("it went back to %q", on)
	}
	if _, err := n.api.GiveUp(f.ctx, "other-target-2"); err != nil {
		t.Fatal(err)
	}
	n.until("the request is ready", f.all(r.ID, checkout.Ready))
}

// A request does not get a place where the largest step of its repository does not fit, also
// while the node where it does takes nothing.
func TestAPlaceIsLargeEnoughForTheRepository(t *testing.T) {
	f := newFixture(t)
	n := f.useNodes(20000)
	f.repo.Commit("main", ".config/qits/release-steps.yml", strings.Replace(stepsWith("true"), "memory: 100", "memory: 6000", 1))
	r, _ := f.folded()
	n.until("the first one is ready", f.all(r.ID, checkout.Ready))
	n.api.Others("target-1", 14500)
	n.api.Maintain("target-2", &nodescontrol.Maintenance{})
	f.sys.mu.Lock()
	f.sys.places = map[string]int{"target-3": 0}
	f.sys.mu.Unlock()
	id := f.opened("HIGH")
	for range 12 {
		n.clock.add(10 * time.Second)
		n.look()
		f.pass()
	}
	if on := n.nodeOf(id); on != "" {
		t.Errorf("it is on %q", on)
	}
	n.api.Maintain("target-2", nil)
	n.moves(id, "target-2")
}

// While every node is busy with releases, new requests wait and say so, those behind the first
// one too; what runs goes on where it is. The one with the higher priority is next (qits-5342).
func TestNewRequestsWaitWhileTheNodesAreBusy(t *testing.T) {
	f := newFixture(t)
	n := f.useNodes(20000)
	n.list("target-1")
	gate := filepath.Join(t.TempDir(), "go")
	f.repo.Commit("main", ".config/qits/release-steps.yml", strings.Replace(stepsWith("while [ ! -f "+gate+" ]; do sleep 0.05; done"), "memory: 1\n    timeout: 60", "memory: 1000\n    timeout: 6000", 1))
	running, _ := f.folded()
	n.until("its step runs", func() bool {
		return slices.ContainsFunc(f.steps(running.ID), func(s checkout.StepView) bool {
			return s.State == apigen.ReleaseStepStateRunning && s.MemoryMb != nil && *s.MemoryMb == 1000
		})
	})
	n.api.Waits("target-1", 43, 33)
	f.sys.mu.Lock()
	f.sys.places = map[string]int{"target-2": 0, "target-3": 0}
	f.sys.mu.Unlock()
	low, high := f.opened("LOW"), f.opened("HIGH")
	for range 12 {
		n.clock.add(20 * time.Second)
		n.look()
		f.pass()
	}
	for _, id := range []string{low, high} {
		v := f.view(id).Volume
		if n.nodeOf(id) != "" || !strings.Contains(detail(v.Detail), "target-1: It is busy: its work waits for a CPU 43 % of the time") {
			t.Errorf("on %q: %s", n.nodeOf(id), detail(v.Detail))
		}
	}
	if on := n.nodeOf(running.ID); on != "target-1" {
		t.Errorf("the one that runs is on %q", on)
	}
	n.api.Waits("target-1", 1, 1)
	n.look()
	f.pass()
	if n.nodeOf(high) != "target-1" {
		t.Errorf("the one with the higher priority is on %q: %s", n.nodeOf(high), detail(f.view(high).Volume.Detail))
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	n.until("all are ready", func() bool {
		return f.all(running.ID, checkout.Ready)() && f.all(high, checkout.Ready)() && f.all(low, checkout.Ready)()
	})
}

// Two steps of one request that only fit one after the other: the second one waits for the
// first, and says so. That is no reason to move or to fail.
func TestAStepWaitsForAnotherOneOfItsRequest(t *testing.T) {
	f := newFixture(t)
	n := f.useNodes(13397)
	n.api.Others("target-1", 1515)
	n.api.Others("target-2", 1600)
	gate := filepath.Join(t.TempDir(), "go")
	f.s.Automations = rules{}
	gitserver.Git(t, f.repo.Bare(), "config", "http.receivepack", "true")
	scripts := map[string]automations.Kind{
		"screenshot-baselines":  {MemoryMB: 7000, Script: "while [ ! -f " + gate + " ]; do sleep 0.05; done\nmkdir -p docs\necho '{}' > docs/entities.json\n"},
		"golden-recordings-npm": {MemoryMB: 6000, Script: "mkdir -p docs\necho '{}' > docs/entities.json\n"},
	}
	f.s.AutomationSteps = func(kind string) ([]dsl.PlanStep, bool) {
		k := scripts[kind]
		k.Name, k.TimeoutSeconds = kind, 6000
		return automations.Steps(k, f.s.ToolsImage), true
	}
	r, sha := f.folded()
	n.until("the build ends", f.all(r.ID, checkout.Ready))
	begin := func(kind string) {
		if _, err := f.q.InsertAutomation(f.ctx, store.InsertAutomationParams{ID: kind + sha[:8], RequestID: r.ID, Sha: sha, Kind: kind,
			State: "RUNNING", Trigger: "FOLD", CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.RunAutomation(f.ctx, r.ID, kind, sha); err != nil {
			t.Fatal(err)
		}
	}
	stepOf := func(name string) (s checkout.StepView) {
		for _, s := range f.steps(r.ID) {
			if s.Step == name {
				return s
			}
		}
		return s
	}
	is := func(name string, state apigen.ReleaseStepState) func() bool {
		return func() bool { return stepOf(name).State.String() == state.String() }
	}
	begin("screenshot-baselines")
	n.until("the first one runs", is("run screenshot-baselines", apigen.ReleaseStepStateRunning))
	begin("golden-recordings-npm")
	on := n.nodeOf(r.ID)
	wantMost := "10858 MB"
	if on == "target-2" {
		wantMost = "10772 MB"
	}
	n.until("the second one waits", func() bool {
		return strings.Contains(detail(stepOf("run golden-recordings-npm").Detail), "waits until run screenshot-baselines has ended: both together need 13000 MB, and "+on+" has at most "+wantMost)
	})
	for range 30 {
		n.clock.add(20 * time.Second)
		n.look()
		f.pass()
	}
	if now := n.nodeOf(r.ID); now != on || !is("run screenshot-baselines", apigen.ReleaseStepStateRunning)() || !is("run golden-recordings-npm", apigen.ReleaseStepStateLeased)() {
		t.Errorf("on %q, was on %q: %s", now, on, f.describe())
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	n.until("the second one ends", is("run golden-recordings-npm", apigen.ReleaseStepStateSucceeded))
}

// builders switches the image builders of nodes on, which nodes-control does not have yet.
func (n *atNodesControl) builders(mb int, nodes ...string) {
	n.f.t.Helper()
	for _, node := range nodes {
		if _, err := n.f.s.DB.Exec(n.f.ctx, `insert into release_image_builder (node_id, node_name, enabled, memory_mb, changed_at, changed_by, container_id)
			values ($1, $2, true, $3, now(), 'somebody', $4)`, node, node, mb, "builder-"+node); err != nil {
			n.f.t.Fatal(err)
		}
	}
}

// A step that does not fit beside the image builder of its node goes to a node without one, and
// when each has one it fails at once and says why.
func TestAStepThatDoesNotFitBesideTheImageBuilder(t *testing.T) {
	steps := strings.Replace(stepsWith("true"), "memory: 100", "memory: 10000", 1)
	t.Run("another node", func(t *testing.T) {
		f := newFixture(t)
		n := f.useNodes(20000)
		// Its first step ends only when target-1 has its builder.
		gate := filepath.Join(t.TempDir(), "go")
		f.repo.Commit("main", ".config/qits/release-steps.yml", strings.Replace(steps, "      true\n", "      while [ ! -f "+gate+" ]; do sleep 0.05; done\n", 1))
		r, _ := f.folded()
		n.until("fetch runs", f.stepIs(r.ID, "fetch", apigen.ReleaseStepStateRunning.String()))
		if on := n.nodeOf(r.ID); on != "target-1" {
			t.Fatalf("it runs on %q", on)
		}
		n.builders(12000, "target-1")
		if err := os.WriteFile(gate, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		n.until("build waits", func() bool {
			return strings.Contains(detail(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build").Detail), "beside its image builder, which has 12000 MB")
		})
		n.until("it moves", func() bool {
			if n.nodeOf(r.ID) == "target-2" {
				return true
			}
			n.clock.add(10 * time.Second)
			return false
		})
		n.until("the request is ready", f.all(r.ID, checkout.Ready))
	})
	t.Run("no node", func(t *testing.T) {
		f := newFixture(t)
		n := f.useNodes(20000)
		n.builders(12000, "target-1", "target-2")
		f.repo.Commit("main", ".config/qits/release-steps.yml", steps)
		r, _ := f.folded()
		n.until("build ends", f.stepIs(r.ID, "build", apigen.ReleaseStepStateFailed.String()))
		if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build"); !strings.Contains(detail(s.Detail), "no node can give one step 10000 MB") || !strings.Contains(detail(s.Detail), "image builder, which has 12000 MB") {
			t.Error(detail(s.Detail))
		}
	})
}

// imageBuild folds a request with an image build of 10000 MB. has says whether containers
// have the builder of their node (1), and whether that takes builds (2).
func (n *atNodesControl) imageBuild(dockerfile string, has func(node string) int) store.ReleaseRequest {
	n.f.t.Helper()
	n.f.s.ContainerBuilder = func(_ context.Context, _, node string) (bool, bool) { h := has(node); return h > 0, h > 1 }
	fakeBuilder(n.f.t, n.boxes, false, 1)
	n.f.repo.Commit("main", ".config/qits/release-steps.yml", strings.Replace(buildImageSteps, "memory: 4000", "memory: 10000", 1))
	n.f.repo.Commit("main", "Dockerfile", dockerfile)
	r, _ := n.f.folded()
	return r
}

func (n *atNodesControl) says(id, what string) func() bool {
	return func() bool {
		return n.f.stepIs(id, "build image", apigen.ReleaseStepStateLeased.String())() &&
			strings.Contains(detail(n.f.step(id, apigen.ReleaseWorktreeKindFold.String(), "build image").Detail), what)
	}
}

// An image build that has the builder of its node does not need the memory of one of its own: it
// takes what is left beside it, and waits while the builder is exchanged.
func TestAnImageBuildBesideTheImageBuilder(t *testing.T) {
	parallel(t)
	const waits = "takes no builds now"
	setup := func(t *testing.T, builderOn ...string) (*fixture, *atNodesControl) {
		f := newFixture(t)
		n := f.useNodes(20000)
		n.builders(14000, builderOn...)
		return f, n
	}
	t.Run("it has it", func(t *testing.T) {
		f, n := setup(t, "target-1", "target-2")
		var has atomic.Int32
		has.Store(1)
		r := n.imageBuild("FROM scratch\n", func(string) int { return int(has.Load()) })
		n.until("it waits for the builder", n.says(r.ID, waits))
		has.Store(2)
		n.until("the request is ready", f.all(r.ID, checkout.Ready))
		if !slices.ContainsFunc(n.boxes.Ran(), func(e targettest.Ran) bool { return e.Env["QITS_IMAGE_BUILD_SHARED"] != "" }) {
			t.Error("the build did not ask for the builder")
		}
	})
	t.Run("its container has none", func(t *testing.T) {
		f, n := setup(t, "target-1", "target-2")
		r := n.imageBuild("FROM scratch\n", func(string) int { return 0 })
		n.until("it fails", f.stepIs(r.ID, "build image", apigen.ReleaseStepStateFailed.String()))
	})
	// It never comes back, and its memory is free: the build is one with a builder of its own.
	t.Run("switched off", func(t *testing.T) {
		f, n := setup(t, "target-1", "target-2")
		var has atomic.Int32
		has.Store(1)
		r := n.imageBuild("FROM scratch\n", func(string) int { return int(has.Load()) })
		n.until("it waits for the builder", n.says(r.ID, waits))
		if _, err := f.s.DB.Exec(f.ctx, `update release_image_builder set enabled = false`); err != nil {
			t.Fatal(err)
		}
		has.Store(0)
		n.until("the request is ready", f.all(r.ID, checkout.Ready))
	})
	t.Run("away for long", func(t *testing.T) {
		f, n := setup(t, "target-1", "target-2")
		r := n.imageBuild("FROM scratch\n", func(node string) int {
			if node == "target-1" {
				return 1
			}
			return 0
		})
		n.until("it waits for the builder", n.says(r.ID, waits))
		if _, err := f.s.DB.Exec(f.ctx, `delete from release_image_builder where node_id = 'target-2'`); err != nil {
			t.Fatal(err)
		}
		n.until("it moves", func() bool {
			if n.nodeOf(r.ID) == "target-2" {
				return true
			}
			n.clock.add(10 * time.Second)
			return false
		})
		n.until("the request is ready", f.all(r.ID, checkout.Ready))
	})
}

// What no builder of a node of nodes-control can run fails there, and says which line it is.
// No lease is asked for: qits-system has nothing of the request.
func TestAnImageBuildThatNoBuilderCanRun(t *testing.T) {
	f := newFixture(t)
	n := f.useNodes(20000)
	r := n.imageBuild("FROM scratch\nRUN --network=none make\n", func(string) int { return 0 })
	n.until("it fails", f.stepIs(r.ID, "build image", apigen.ReleaseStepStateFailed.String()))
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build image")
	p, err := f.s.StepLog(f.ctx, r.ID, s.ID, "")
	if err != nil || !strings.Contains(p.Text, "line 2 has a step with a network of its own (RUN --network=none), which the image builders of this node cannot run") {
		t.Errorf("%s\n%s%v", detail(s.Detail), p.Text, err)
	}
}

// A release image whose own builds end without a result, three times, fails there too.
func TestAReleaseImageThatNeverEndsItsOwnBuildFailsAtNodesControl(t *testing.T) {
	f := newFixture(t)
	n := f.useNodes(20000)
	hold := filepath.Join(fakeBuilder(t, n.boxes, false, 0), "hold")
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(hold) })
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	n.until("the fold is ready", f.all(r.ID, checkout.Ready))
	sb, b, lost := ownBuilds(f), ownImage(f, r), map[string]bool{}
	var st checkout.ImageState
	n.until("the image fails", func() bool {
		var err error
		if st, err = sb.Build(f.ctx, b); err != nil {
			t.Fatal(err)
		}
		for _, run := range ownRuns(n.boxes) {
			if !lost[run.ExecID] {
				lost[run.ExecID] = true
				if err := n.boxes.Cancel(f.ctx, run.ContainerID, run.ExecID); err != nil {
					t.Fatal(err)
				}
			}
		}
		return st.State != checkout.ImageBuilding
	})
	if st.State != checkout.ImageFailed || !strings.Contains(st.Detail, "each time ended without a result") || len(lost) != 3 || len(f.imageLeases()) != 0 {
		t.Errorf("%+v after %d builds, and %d leases", st, len(lost), len(f.imageLeases()))
	}
}

// So does one whose container nodes-control will never take: somebody has to look.
func TestAStepWhoseContainerIsRefusedFailsAtOnce(t *testing.T) {
	f := newFixture(t)
	n := f.useNodes(20000)
	n.api.Before = func(call, _ string) error {
		if call == "put" {
			return &nodescontrol.Problem{Status: 403, Code: nodescontrol.CodeDirectoryRefused, Message: "not under a work root"}
		}
		return nil
	}
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	n.until("fetch ends", f.stepIs(r.ID, "fetch", apigen.ReleaseStepStateFailed.String()))
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "fetch"); !strings.Contains(detail(s.Detail), "not under a work root") {
		t.Errorf("%s", detail(s.Detail))
	}
}

// A step that waits for long at nodes-control is in the log with its request, its name and the
// reason: the first release there hung, and the log said nothing.
func TestALongWaitIsInTheLog(t *testing.T) {
	f := newFixture(t)
	w := f.logs(slog.LevelWarn)
	n := f.useNodes(20000)
	n.files.PrepareWaits = "its directory is being made"
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	n.until("a step waits", func() bool {
		return n.nodeOf(r.ID) != "" && f.stepIs(r.ID, "fetch", apigen.ReleaseStepStateLeased.String())()
	})
	if s := w.String(); strings.Contains(s, "waits for long") {
		t.Errorf("at once: %s", s)
	}
	for range 14 {
		n.clock.add(30 * time.Second)
		n.look()
		f.pass()
	}
	if !f.stepIs(r.ID, "fetch", apigen.ReleaseStepStateLeased.String())() {
		t.Fatalf("nothing waits\n%s", f.describe())
	}
	s := w.String()
	for _, want := range []string{"waits for long", "request=" + r.QualifiedID, "build/fetch", "its directory is being made", "node=target-1"} {
		if !strings.Contains(s, want) {
			t.Errorf("%q is not in %s", want, s)
		}
	}
	if got := strings.Count(s, "waits for long"); got != 1 {
		t.Errorf("it is there %d times", got)
	}
}

func (w *warnings) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

// roomOf returns the current system.Room for node.
func (n *atNodesControl) roomOf(node string) system.Room {
	n.f.t.Helper()
	rooms, err := n.home.Places().Room(n.f.ctx)
	if err != nil {
		n.f.t.Fatal(err)
	}
	for _, r := range rooms {
		if r.TargetID == node {
			return r
		}
	}
	n.f.t.Fatalf("node %s not in rooms %+v", node, rooms)
	return system.Room{}
}

// endForApproval waits until r's container ends while waiting for approval.
func (n *atNodesControl) endForApproval(r store.ReleaseRequest) {
	n.f.t.Helper()
	n.until("the container ends for approval", func() bool {
		n.clock.add(30 * time.Second)
		cs, err := n.f.q.ListContainersOfRequest(n.f.ctx, r.ID)
		return err == nil && len(cs) > 0 && cs[0].State == system.Ended
	})
}

// publishShim installs a publish-artifacts shim so Publish can finish without
// a live artifact store.
func (f *fixture) publishShim() {
	f.t.Helper()
	f.sys.shim = f.t.TempDir()
	shim := "#!/bin/sh\nif [ \"$1\" = publish-artifacts ]; then\n" +
		"  echo \"$QITS_STEP_NONCE \"'qits-release-publish: {\"artifacts\":[{\"id\":\"a1\",\"type\":\"go\",\"name\":\"qits-x\",\"version\":\"" + relGo + "\",\"outcome\":\"published\"}]}'\n" +
		"  exit 0\nfi\nexec " + filepath.Join(binDir(f.t), "qits-release-service") + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(f.sys.shim, "qits-release-service"), []byte(shim), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

// foldGoForApproval folds a Go release request in state FOLDED with a build
// step so it acquires a container that can later end for approval.
func (f *fixture) foldGoForApproval() (store.ReleaseRequest, string) {
	f.t.Helper()
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r := f.open(requests.Pending)
	f.repo.Commit(r.FoldBranch, ".config/qits/release.yml", goRelease)
	f.repo.Commit(r.FoldBranch, "golib/go.mod", "module qits.example.org/qits-x\n\ngo 1.27\n")
	sha := f.fold(r, requests.Folded, map[string]string{"golib/x.go": "package x\n"})
	return f.request(r.ID), sha
}

// An approved release whose container ended for approval resumes and publishes
// on its own busy node when memory is free, without waiting or moving to
// another node (qits-6014).
func TestApprovedReleaseResumesOnBusyNode(t *testing.T) {
	f := newFixture(t)
	f.s.Releases = tagReads{gitGithost: f.gh}
	f.publishShim()
	n := f.useNodes(20000)
	f.s.Gates.(*gates).approval = true

	r, sha := f.foldGoForApproval()
	n.until("the fold is ready", f.all(r.ID, checkout.Ready))
	if on := n.nodeOf(r.ID); on != "target-1" {
		t.Fatalf("fold ran on %q", on)
	}
	n.endForApproval(r)

	// Make target-1 busy by load (another running request + high CPU/IO wait)
	// while keeping plenty of memory free.
	gate := filepath.Join(t.TempDir(), "go")
	f.repo.Commit("main", ".config/qits/release-steps.yml", strings.Replace(stepsWith("while [ ! -f "+gate+" ]; do sleep 0.05; done"), "memory: 1\n    timeout: 60", "memory: 1000\n    timeout: 6000", 1))
	busy, _ := f.folded()
	n.until("busy request runs on target-1", func() bool {
		return n.nodeOf(busy.ID) == "target-1" && slices.ContainsFunc(f.steps(busy.ID), func(s checkout.StepView) bool {
			return s.State == apigen.ReleaseStepStateRunning && s.MemoryMb != nil && *s.MemoryMb == 1000
		})
	})
	n.api.Waits("target-1", 43, 33)
	if rm := n.roomOf("target-1"); rm.RequestsFree != 0 || rm.MemoryFree <= 0 {
		t.Fatalf("target-1 room = %+v; want RequestsFree==0 and MemoryFree>0", rm)
	}

	// Approve and publish r: it must stay on target-1 and pass without moving to target-2.
	f.s.Gates.(*gates).approval = false
	f.setState(r.ID, requests.Released, &sha)
	rel := f.released(r, sha, true)
	r = f.request(r.ID)
	var out requests.PublishOutcome
	n.until("the publish phase ends", func() bool {
		var err error
		if out, err = f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
			t.Fatal(err)
		}
		return out.State != requests.PhasePending
	})
	if out.State != requests.PhasePassed || n.nodeOf(r.ID) != "target-1" {
		t.Fatalf("on %q: %+v\n%s", n.nodeOf(r.ID), out, f.describe())
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// An approved release whose container ended still obeys the memory rule when
// its node is full by memory; once memory frees up (even while the node is
// still busy by the load rule), it resumes on its own node (qits-6014).
func TestApprovedReleaseObeysMemoryRule(t *testing.T) {
	f := newFixture(t)
	f.s.Releases = tagReads{gitGithost: f.gh}
	f.publishShim()
	n := f.useNodes(20000)
	n.list("target-1")
	f.s.Gates.(*gates).approval = true

	r, sha := f.foldGoForApproval()
	n.until("the fold is ready", f.all(r.ID, checkout.Ready))
	if on := n.nodeOf(r.ID); on != "target-1" {
		t.Fatalf("fold ran on %q", on)
	}
	n.endForApproval(r)

	// Start another running request so target-1 is at work, then fill memory and make it busy.
	gate := filepath.Join(t.TempDir(), "go")
	f.repo.Commit("main", ".config/qits/release-steps.yml", strings.Replace(stepsWith("while [ ! -f "+gate+" ]; do sleep 0.05; done"), "memory: 1\n    timeout: 60", "memory: 1000\n    timeout: 6000", 1))
	busy, _ := f.folded()
	n.until("busy request runs on target-1", func() bool {
		return n.nodeOf(busy.ID) == "target-1" && slices.ContainsFunc(f.steps(busy.ID), func(s checkout.StepView) bool {
			return s.State == apigen.ReleaseStepStateRunning && s.MemoryMb != nil && *s.MemoryMb == 1000
		})
	})
	if _, err := n.api.Put(f.ctx, "other-t1", nodescontrol.Request{Node: "target-1", MemoryMB: 16000}); err != nil {
		t.Fatal(err)
	}
	n.api.Waits("target-1", 43, 33)
	if rm := n.roomOf("target-1"); rm.RequestsFree != 0 || rm.MemoryFree != 0 {
		t.Fatalf("target-1 room = %+v; want RequestsFree==0 and MemoryFree==0", rm)
	}

	// Approve and ask to publish: while memory is full, r must wait on its volume.
	f.s.Gates.(*gates).approval = false
	f.setState(r.ID, requests.Released, &sha)
	rel := f.released(r, sha, true)
	r = f.request(r.ID)
	var out requests.PublishOutcome
	for range 6 {
		var err error
		if out, err = f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
			t.Fatal(err)
		}
		n.look()
		f.pass()
		n.clock.add(10 * time.Second)
	}
	if out.State != requests.PhasePending || !f.waitsOnItsVolume(r.ID)() || n.nodeOf(r.ID) != "target-1" {
		t.Fatalf("while full by memory: out=%+v waits=%v node=%q\n%s", out, f.waitsOnItsVolume(r.ID)(), n.nodeOf(r.ID), f.describe())
	}

	// Free memory while keeping target-1 busy by load: r must now resume and publish on target-1.
	if _, err := n.api.GiveUp(f.ctx, "other-t1"); err != nil {
		t.Fatal(err)
	}
	if rm := n.roomOf("target-1"); rm.RequestsFree != 0 || rm.MemoryFree <= 0 {
		t.Fatalf("after freeing memory: target-1 room = %+v; want RequestsFree==0 and MemoryFree>0", rm)
	}
	n.until("the publish phase ends", func() bool {
		var err error
		if out, err = f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
			t.Fatal(err)
		}
		return out.State != requests.PhasePending
	})
	if out.State != requests.PhasePassed || n.nodeOf(r.ID) != "target-1" {
		t.Fatalf("after freeing memory: on %q: %+v\n%s", n.nodeOf(r.ID), out, f.describe())
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A non-approved request (FOLDED) whose container ended still obeys the load
// rule on a busy node: it waits on its volume while busy and resumes once the
// load clears (qits-6014).
func TestNonApprovedRequestObeysLoadRuleOnResume(t *testing.T) {
	f := newFixture(t)
	n := f.useNodes(20000)
	n.list("target-1")
	f.s.Gates.(*gates).approval = true
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))

	r, _ := f.folded()
	n.until("the fold is ready", f.all(r.ID, checkout.Ready))
	if on := n.nodeOf(r.ID); on != "target-1" {
		t.Fatalf("fold ran on %q", on)
	}
	n.endForApproval(r)

	// Start another running request and make target-1 busy by load with memory room.
	gate := filepath.Join(t.TempDir(), "go")
	f.repo.Commit("main", ".config/qits/release-steps.yml", strings.Replace(stepsWith("while [ ! -f "+gate+" ]; do sleep 0.05; done"), "memory: 1\n    timeout: 60", "memory: 1000\n    timeout: 6000", 1))
	busy, _ := f.folded()
	n.until("busy request runs on target-1", func() bool {
		return n.nodeOf(busy.ID) == "target-1" && slices.ContainsFunc(f.steps(busy.ID), func(s checkout.StepView) bool {
			return s.State == apigen.ReleaseStepStateRunning && s.MemoryMb != nil && *s.MemoryMb == 1000
		})
	})
	n.api.Waits("target-1", 43, 33)
	if rm := n.roomOf("target-1"); rm.RequestsFree != 0 || rm.MemoryFree <= 0 {
		t.Fatalf("target-1 room = %+v; want RequestsFree==0 and MemoryFree>0", rm)
	}

	// Trigger a new fold while r is still FOLDED (not approved).
	f.fold(f.request(r.ID), requests.Folded, map[string]string{"resume.txt": "x"})
	for range 6 {
		n.look()
		f.pass()
		n.clock.add(10 * time.Second)
	}
	if !f.waitsOnItsVolume(r.ID)() || n.nodeOf(r.ID) != "target-1" {
		t.Fatalf("non-approved request did not wait on busy node: waits=%v node=%q\n%s", f.waitsOnItsVolume(r.ID)(), n.nodeOf(r.ID), f.describe())
	}

	// Once load clears, r resumes and finishes on target-1.
	n.api.Waits("target-1", 1, 1)
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	n.until("the new fold is ready", f.all(r.ID, checkout.Ready))
	if on := n.nodeOf(r.ID); on != "target-1" {
		t.Errorf("resumed on %q, want target-1", on)
	}
}

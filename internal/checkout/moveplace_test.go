package checkout_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

// workKey is the request's work key.
func (f *fixture) workKey(id string) string { return f.view(id).Volume.WorkKey }

// waitsOnItsVolume says whether a step of the request waits for a place
// while the request keeps its volume.
func (f *fixture) waitsOnItsVolume(id string) func() bool {
	return func() bool {
		if f.view(id).Volume.State.String() != apigen.ReleaseVolumeStateHeld.String() {
			return false
		}
		for _, s := range f.steps(id) {
			if strings.Contains(detail(s.Detail), "keeps its volume and waits in the queue") {
				return true
			}
		}
		return false
	}
}

// movesTo passes, 5 s apart, until the request's volume is held anew, and
// answers how long that took from now. A pass in which a command works, and
// the clock stands still, is none of its 100 (passFor).
func (f *fixture) movesTo(c *clock, id, node string) time.Duration {
	f.t.Helper()
	start := c.now()
	for range 100 {
		f.pass()
		if v := f.view(id).Volume; v.State.String() == apigen.ReleaseVolumeStateHeld.String() && v.TargetName != nil && *v.TargetName != "target-1" {
			if *v.TargetName != node {
				f.t.Fatalf("it moved to %s, not %s", *v.TargetName, node)
			}
			return c.now().Sub(start)
		}
		f.passFor(c, 5*time.Second, 5*time.Second)
	}
	f.t.Fatalf("it is not held on %s: %+v", node, f.view(id).Volume)
	return 0
}

// The replay of qlana-rr-101, 2026-12-22 02:43:46Z (qits-4373): its step
// waited a minute for memory and it moved to the laptop, which had one
// place. Its container took a while to end, and the runner to purge the old
// volume; two requests opened meanwhile, and one got the laptop's place. The
// asks were backed off to 80 s; the move lost its node after 153 s, and
// 7 min 4 s after the decision the request was back on ws-proof. Now the
// place is kept, and the volume is asked for as soon as it is purged.
func TestAMoveKeepsItsPlaceWhileTheOldVolumeIsPurged(t *testing.T) {
	f := newFixture(t)
	tgt := onNodes(t, f, 2)
	c := f.clock()
	f.sys.bound(map[string]int{"target-1": 1, "target-2": 0, "target-3": 0})
	tgt.Take(3000)
	f.repo.Commit("main", ".config/qits/release-steps.yml", "build:\n"+
		"  - name: compile\n    memory: 1500\n    script: 'true'\n")
	r, _ := f.folded()
	id := r.ID
	f.until("compile waits for memory", f.compileWaits(id))
	f.sys.bound(map[string]int{"target-1": 1, "target-2": 1, "target-3": 0})
	f.sys.mu.Lock()
	f.sys.ending, f.sys.purging = 3, 3
	f.sys.mu.Unlock()
	for range 40 {
		if f.view(id).Volume.State.String() != apigen.ReleaseVolumeStateHeld.String() {
			break
		}
		f.passFor(c, 5*time.Second, 5*time.Second)
	}
	if v := f.view(id).Volume; v.State.String() != apigen.ReleaseVolumeStateCommissioning.String() {
		t.Fatalf("it never moved: %+v", v)
	}
	one, _ := f.folded()
	two, _ := f.folded()
	// Six refusals, 5 s apart, and nothing past that.
	if took := f.movesTo(c, id, "target-2"); took > 45*time.Second {
		t.Fatalf("the new volume was held %s after the decision", took)
	}
	f.until("the request is ready", f.all(id, checkout.Ready))
	if v := f.view(id).Volume; *v.TargetName != "target-2" {
		t.Fatalf("%+v", v)
	}
	// One of the two took the place it left; the other waits in the queue.
	held := 0
	for _, o := range []string{one.ID, two.ID} {
		if v := f.view(o).Volume; v.State.String() == apigen.ReleaseVolumeStateHeld.String() {
			held++
			if *v.TargetName != "target-1" {
				t.Fatalf("a request opened later is on %s", *v.TargetName)
			}
		}
	}
	if held != 1 {
		t.Fatalf("%d of the two requests opened later are held", held)
	}
	f.sys.mu.Lock()
	defer f.sys.mu.Unlock()
	if most := f.sys.mostOn["target-2"]; most != 1 || len(f.sys.forced) != 0 {
		t.Fatalf("the laptop held %d requests, forced %v", most, f.sys.forced)
	}
}

// A move does not wait behind a request that finds no place (qits-4373). On
// 2026-12-19 qprod-rr-31's old volume was not even purged for 552 s, because
// an older request waited in the queue; its node was full by then.
func TestAMoveDoesNotWaitBehindTheQueue(t *testing.T) {
	f := newFixture(t)
	onNodes(t, f, 2)
	c := f.clock()
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	f.sys.bound(map[string]int{"target-1": 1, "target-2": 0, "target-3": 0})
	r, _ := f.folded()
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	older, _ := f.folded()
	f.sqlExec("update release_volume set created_at = created_at - interval '1 day' where request_id = $1", older.ID)
	f.pass()
	// The workstation goes full of others, and the laptop gets one place.
	f.sys.bound(map[string]int{"target-1": 0, "target-2": 1, "target-3": 0})
	if _, err := f.s.Relocate(f.ctx, r.ID, "laptop", false, names{}); err != nil {
		t.Fatal(err)
	}
	if took := f.movesTo(c, r.ID, "target-2"); took > 15*time.Second {
		t.Fatalf("the move took %s", took)
	}
	if v := f.view(older.ID).Volume; v.State.String() != apigen.ReleaseVolumeStateCommissioning.String() || !strings.Contains(detail(v.Detail), "waits for a place") {
		t.Fatalf("%+v", v)
	}
}

// What a done worktree prepared on the volume goes with it, so it counts to
// what a move costs (qits-4373), unless an earlier volume held it.
func TestAMoveCountsThePreparationOfADoneWorktree(t *testing.T) {
	f := newFixture(t)
	f.usePipeline(2)
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	redo := func() time.Duration {
		t.Helper()
		d, err := f.s.MoveRedo(f.ctx, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	f.sqlExec("update release_step_run set finished_at = started_at + interval '3 minutes' where request_id = $1 and step = 'checkout'", r.ID)
	if d := redo(); d < 3*time.Minute || d > 4*time.Minute {
		t.Fatalf("the preparation counts %s", d)
	}
	f.sqlExec("update release_volume set held_at = now() + interval '1 hour' where request_id = $1", r.ID)
	if d := redo(); d != 0 {
		t.Fatalf("what an earlier volume held counts %s", d)
	}
}

// passFor passes until the clock went on by d, by step a pass in which no
// command works (goOn).
func (f *fixture) passFor(c *clock, d, step time.Duration) {
	f.t.Helper()
	end, deadline := c.now().Add(d), time.Now().Add(2*time.Minute)
	for c.now().Before(end) {
		if time.Now().After(deadline) {
			f.t.Fatalf("a command never ended: %s", f.describe())
		}
		f.pass()
		if f.tgt.Working() {
			time.Sleep(20 * time.Millisecond)
		}
		f.goOn(c, step)
	}
}

// heldOn is the node the request's volume is held on, "" while it is not.
func (f *fixture) heldOn(id string) string {
	if v := f.view(id).Volume; v != nil && v.State.String() == apigen.ReleaseVolumeStateHeld.String() && v.TargetName != nil {
		return *v.TargetName
	}
	return ""
}

// warnings keeps the service's log and answers how often it said text.
type warnings struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (w *warnings) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *warnings) count(text string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Count(w.b.String(), text)
}

func (f *fixture) warnings() *warnings { return f.logs(slog.LevelWarn) }

// logs keeps what the service logs from level on.
func (f *fixture) logs(level slog.Level) *warnings {
	w := &warnings{}
	f.s.Log = slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level}))
	return w
}

// purges sets how many more holds are refused because the runner still
// purges the old volume, and answers how many were left.
func (f *fakeSystem) purges(n int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	left := f.purging
	f.purging = n
	return left
}

// mover sets up a request that is ready on target-1 and moves to target-2,
// its old volume being purged until the test ends that (purges).
func mover(t *testing.T, f *fixture, c *clock, places map[string]int) string {
	t.Helper()
	r, _ := f.folded()
	f.until("the mover is ready", f.all(r.ID, checkout.Ready))
	f.sys.purges(1 << 30)
	f.sys.bound(places)
	if _, err := f.s.Relocate(f.ctx, r.ID, "laptop", false, names{}); err != nil {
		t.Fatal(err)
	}
	f.passFor(c, 20*time.Second, 5*time.Second)
	if v := f.view(r.ID).Volume; v.State.String() != apigen.ReleaseVolumeStateCommissioning.String() {
		t.Fatalf("it does not move: %+v", v)
	}
	return r.ID
}

func on(one, two, three int) map[string]int {
	return map[string]int{"target-1": one, "target-2": two, "target-3": three}
}

// A request that resumes on its node (its container ended at a gate) does
// not take the place there that a move on its way needs, also when it was
// never refused there before.
func TestAResumingRequestDoesNotTakeThePlaceOfAMove(t *testing.T) {
	f := newFixture(t)
	tgt := onNodes(t, f, 2)
	c := f.clock()
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	f.sys.bound(on(0, 1, 0))
	p, _ := f.folded()
	f.until("the request is ready on the laptop", f.all(p.ID, checkout.Ready))
	// Its container idles past the cap and ends.
	for range 3 {
		f.pass()
		f.goOn(c, 2*time.Hour)
	}
	f.sys.bound(on(1, 1, 0))
	// The fake counts the request at the gate, qits-system does not: the
	// laptop has one place.
	m := mover(t, f, c, on(0, 2, 0))
	before := len(tgt.Specs())
	f.fold(f.request(p.ID), requests.Folded, map[string]string{"resume.txt": "x"})
	f.until("it waits for a place", f.waitsOnItsVolume(p.ID))
	f.passFor(c, 30*time.Second, 5*time.Second)
	if n := len(tgt.Specs()); n != before {
		t.Fatalf("%d containers started on the place of the move", n-before)
	}
	f.sys.purges(0)
	f.movesTo(c, m, "target-2")
	f.sys.bound(on(0, 3, 0))
	f.until("the request that resumed is ready", f.all(p.ID, checkout.Ready))
	if v := f.view(p.ID).Volume; *v.TargetName != "target-2" {
		t.Fatalf("%+v", v)
	}
}

// waiter sets up a request that resumed on the full target-2 and waits
// there on its volume, while full is set.
func waiter(t *testing.T, f *fixture, tgt *targettest.Fake, c *clock, full *atomic.Bool, places map[string]int) string {
	t.Helper()
	f.sys.bound(on(0, 1, 0))
	r, _ := f.folded()
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	key := f.workKey(r.ID)
	full.Store(true)
	tgt.Refuse = func(s target.Spec) error {
		if s.WorkKey == key && f.sys.targetOf(key) == "target-2" && full.Load() {
			return target.ErrTargetFull
		}
		return nil
	}
	f.goOn(c, 10*time.Minute)
	f.sys.bound(places)
	f.fold(f.request(r.ID), requests.Folded, map[string]string{"resume.txt": "x"})
	f.until("it waits on its volume", f.waitsOnItsVolume(r.ID))
	return r.ID
}

// A request that waits for a place is kept none on a node that does not
// report what it requires: on 2026-12-22 only qits-laptop reported kvm.
func TestAWaitingRequestIsKeptNoPlaceItCannotUse(t *testing.T) {
	f := newFixture(t)
	tgt := onNodes(t, f, 2)
	f.sys.reportsOn(map[string][]string{"target-2": {"kvm"}})
	c := f.clock()
	f.repo.Commit("main", ".config/qits/release.yml", "requires: [kvm]\n"+releaseYML)
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	var full atomic.Bool
	p := waiter(t, f, tgt, c, &full, on(0, 1, 1))
	n := f.open(requests.Pending)
	f.fold(n, requests.Folded, map[string]string{".config/qits/release.yml": releaseYML})
	f.pass()
	f.pass()
	if at := f.heldOn(n.ID); at != "target-3" {
		t.Fatalf("a request that needs no kvm is not on the free node: %+v", f.view(n.ID).Volume)
	}
	if at := f.heldOn(p); at != "target-2" {
		t.Fatalf("the waiting request is on %q", at)
	}
}

// unread is a githost that does not answer for the commit sha.
type unread struct {
	checkout.Githost
	sha string
}

func (g unread) File(ctx context.Context, repo, sha, path string) (string, error) {
	if sha == g.sha {
		return "", errors.New("the githost is down")
	}
	return g.Githost.File(ctx, repo, sha, path)
}

// While what the waiting request requires cannot be read, it is kept a
// place on its own node only.
func TestAWaitingRequestWhoseRequiresAreUnreadKeepsItsOwnNodeOnly(t *testing.T) {
	f := newFixture(t)
	tgt := onNodes(t, f, 2)
	c := f.clock()
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	var full atomic.Bool
	p := waiter(t, f, tgt, c, &full, on(0, 1, 0))
	f.restart()
	f.s.Githost = unread{f.s.Githost, f.mergedSha(p)}
	n, _ := f.folded()
	f.sys.bound(on(0, 2, 0))
	f.pass()
	if at := f.heldOn(n.ID); at != "" {
		t.Fatalf("its own node's place went to a later request on %s", at)
	}
	f.sys.bound(on(0, 1, 1))
	f.pass()
	if at := f.heldOn(n.ID); at != "target-3" {
		t.Fatalf("%+v", f.view(n.ID).Volume)
	}
}

// A purge that never ends keeps the place for five minutes, says so once,
// and is asked after every half minute from then on. Once it ends, the
// request still goes to its node when that has a place.
func TestAPurgeThatNeverEndsLosesThePlace(t *testing.T) {
	f := newFixture(t)
	onNodes(t, f, 2)
	c := f.clock()
	w := f.warnings()
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	f.sys.bound(on(1, 0, 0))
	m := mover(t, f, c, on(0, 1, 0))
	n, _ := f.folded()
	f.passFor(c, 4*time.Minute+20*time.Second, 5*time.Second)
	if at := f.heldOn(n.ID); at != "" || w.count("gives up its place") != 0 {
		t.Fatalf("the place was lost early, to a request on %q", at)
	}
	f.passFor(c, 40*time.Second, 5*time.Second)
	if at := f.heldOn(n.ID); at != "target-2" {
		t.Fatalf("a place is kept for ever: %+v", f.view(n.ID).Volume)
	}
	f.sys.purges(1000)
	f.passFor(c, 10*time.Minute, 5*time.Second)
	if asked := 1000 - f.sys.purges(1<<30); asked < 10 || asked > 21 {
		t.Fatalf("asked %d times in 10 minutes", asked)
	}
	if k := w.count("gives up its place"); k != 1 {
		t.Fatalf("%d warnings", k)
	}
	f.sys.purges(0)
	f.sys.bound(on(0, 2, 0))
	if took := f.movesTo(c, m, "target-2"); took > 40*time.Second {
		t.Fatalf("held %s after the purge", took)
	}
}

// One refusal by a node that is full or whose CPUs are busy does not lose
// it: it is asked for a minute and a half.
func TestAMoveOutlastsABriefRefusal(t *testing.T) {
	f := newFixture(t)
	onNodes(t, f, 2)
	c := f.clock()
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	f.sys.bound(on(1, 0, 0))
	m := mover(t, f, c, on(1, 1, 0))
	f.sys.bound(on(1, 0, 0))
	f.sys.purges(0)
	f.passFor(c, time.Minute, 5*time.Second)
	if v := f.view(m).Volume; v.State.String() != apigen.ReleaseVolumeStateCommissioning.String() {
		t.Fatalf("it lost its node: %+v", v)
	}
	f.sys.bound(on(1, 1, 0))
	f.movesTo(c, m, "target-2")

	// Refused for longer, it goes where qits-system has a place.
	f.sys.purges(1 << 30)
	f.sys.bound(on(0, 1, 1))
	if _, err := f.s.Relocate(f.ctx, m, "ws-proof", false, names{}); err != nil {
		t.Fatal(err)
	}
	f.passFor(c, 20*time.Second, 5*time.Second)
	f.sys.bound(on(1, 0, 0))
	f.sys.purges(0)
	f.passFor(c, 2*time.Minute, 5*time.Second)
	if at := f.heldOn(m); at != "target-1" {
		t.Fatalf("it waits for a full node for ever: %+v", f.view(m).Volume)
	}
}

// A node that went away (offline, quarantined, in maintenance) is dropped
// at the first refusal.
func TestAMoveDropsANodeThatIsAwayAtOnce(t *testing.T) {
	f := newFixture(t)
	onNodes(t, f, 2)
	c := f.clock()
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	f.sys.bound(on(1, 0, 0))
	m := mover(t, f, c, on(1, 1, 0))
	f.sys.away("target-2", "is not connected")
	f.sys.bound(on(1, 0, 0))
	f.sys.purges(0)
	f.passFor(c, 15*time.Second, 5*time.Second)
	if at := f.heldOn(m); at != "target-1" {
		t.Fatalf("%+v", f.view(m).Volume)
	}
}

// away makes qits-system's capacity read say target takes nothing, and why.
func (f *fakeSystem) away(target, why string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rooms := f.rooms
	f.rooms = func(b bool) []system.Room {
		out := rooms(b)
		for i := range out {
			if out[i].TargetID == target {
				out[i].FreeMB, out[i].Away = 0, why
			}
		}
		return out
	}
}

// A free place on a node with no memory to grant now is a place all the
// same: qits-system would put a new request there.
func TestAPlaceOnANodeWithNoMemoryNowIsAPlace(t *testing.T) {
	f := newFixture(t)
	onNodes(t, f, 2)
	c := f.clock()
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	f.sys.bound(on(1, 0, 0))
	mover(t, f, c, on(0, 1, 1))
	f.sys.mu.Lock()
	rooms := f.sys.rooms
	f.sys.rooms = func(b bool) []system.Room {
		out := rooms(b)
		out[2].FreeMB = 0
		return out
	}
	f.sys.mu.Unlock()
	n, _ := f.folded()
	f.pass()
	f.pass()
	if at := f.heldOn(n.ID); at != "target-3" {
		t.Fatalf("%+v", f.view(n.ID).Volume)
	}
}

// A move asked with force, named or not, takes no place from new requests
// while the step it waits for still runs.
func TestAMoveThatWaitsForItsStepKeepsNoPlace(t *testing.T) {
	parallel(t)
	for _, node := range []string{"laptop", ""} {
		t.Run("to "+node, func(t *testing.T) {
			f := newFixture(t)
			onNodes(t, f, 2)
			f.clock()
			gate := filepath.Join(t.TempDir(), "gate")
			defer func() { _ = os.WriteFile(gate, nil, 0o600) }()
			f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("while [ ! -e "+gate+" ]; do sleep 0.1; done"))
			f.sys.bound(on(1, 0, 0))
			r, _ := f.folded()
			f.until("fetch runs", f.stepIs(r.ID, "fetch", apigen.ReleaseStepStateRunning.String()))
			f.sys.bound(on(1, 1, 0))
			if got, err := f.s.Relocate(f.ctx, r.ID, node, true, names{}); err != nil || !got.Waits {
				t.Fatalf("%+v, %v", got, err)
			}
			n, _ := f.folded()
			f.pass()
			f.pass()
			if at := f.heldOn(n.ID); at != "target-2" {
				t.Fatalf("%+v", f.view(n.ID).Volume)
			}
		})
	}
}

// Who waits for a place is read from the store: a new process keeps it for
// the request, whatever its step says, and one with an image build left and
// no step counts too.
func TestAWaitingRequestKeepsItsTurnOverARestart(t *testing.T) {
	f := newFixture(t)
	tgt := onNodes(t, f, 2)
	c := f.clock()
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	var full atomic.Bool
	p := waiter(t, f, tgt, c, &full, on(0, 1, 0))
	n, _ := f.folded()
	f.pass()
	f.restart()
	f.sqlExec("update release_step_run set detail = 'Waiting: the preparer is updating' where request_id = $1 and state = 'LEASED'", p)
	f.sys.bound(on(0, 2, 0))
	f.pass()
	if at := f.heldOn(n.ID); at != "" {
		t.Fatalf("a request opened later took the place on %s", at)
	}

	waits := func() bool {
		t.Helper()
		ws, err := f.q.ListPlaceWaiters(f.ctx, checkout.NodeFull)
		if err != nil {
			t.Fatal(err)
		}
		return len(ws) == 1 && ws[0].RequestID == p
	}
	f.sqlExec("update release_step_run set state = 'SUCCEEDED' where request_id = $1", p)
	if waits() {
		t.Fatal("a request with nothing left to run waits for a place")
	}
	f.sqlExec("insert into release_image_build (owner_ref, request_id, version, generation, name, state, created_at, updated_at) values ('image-x', $1, '1', 1, 'x', 'BUILDING', now(), now())", p)
	if !waits() {
		t.Fatal("a request with an image build left waits for no place")
	}
}

// A waiting request that passes up its place for five minutes loses it,
// with one warning.
func TestAWaitingRequestThatTakesNoPlaceLosesIt(t *testing.T) {
	f := newFixture(t)
	tgt := onNodes(t, f, 2)
	c := f.clock()
	w := f.warnings()
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	var full atomic.Bool
	waiter(t, f, tgt, c, &full, on(0, 1, 0))
	n, _ := f.folded()
	f.sys.bound(on(0, 2, 0))
	f.passFor(c, 4*time.Minute, 10*time.Second)
	if at := f.heldOn(n.ID); at != "" {
		t.Fatalf("a later request is on %s", at)
	}
	f.passFor(c, 90*time.Second, 10*time.Second)
	if at := f.heldOn(n.ID); at != "target-2" {
		t.Fatalf("%+v", f.view(n.ID).Volume)
	}
	if k := w.count("does not take the place kept for it"); k != 1 {
		t.Fatalf("%d warnings", k)
	}
}

// Of two requests that wait on their volumes, the first in the queue takes
// the place that frees, whichever opened first.
func TestWaitingRequestsTakePlacesInTheQueuesOrder(t *testing.T) {
	parallel(t)
	for first := range 2 {
		t.Run(fmt.Sprintf("request %d is urgent", first), func(t *testing.T) {
			f := newFixture(t)
			tgt := onNodes(t, f, 2)
			c := f.clock()
			f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
			f.sys.bound(on(0, 2, 0))
			var ids []string
			for i := range 2 {
				b := fmt.Sprintf("feature-%d", i)
				f.repo.Commit(b, b, "x")
				r := f.open(requests.Pending, b)
				f.fold(r, requests.Folded, nil)
				ids = append(ids, r.ID)
			}
			for i, id := range ids {
				f.until("ready", f.all(id, checkout.Ready))
				p := "LOW"
				if i == first {
					p = "BLOCKING"
				}
				f.sqlExec("update release_request_source set priority = $2 where request_id = $1", id, p)
			}
			var left atomic.Int32
			var took atomic.Value
			tgt.Refuse = func(s target.Spec) error {
				if left.Add(-1) < 0 {
					return target.ErrTargetFull
				}
				took.CompareAndSwap(nil, s.WorkKey)
				return nil
			}
			f.goOn(c, 10*time.Minute)
			for _, id := range ids {
				f.fold(f.request(id), requests.Folded, map[string]string{"r.txt": id})
			}
			for _, id := range ids {
				f.until("it waits on its volume", f.waitsOnItsVolume(id))
			}
			left.Store(1)
			f.sys.bound(on(0, 3, 0))
			f.until("one starts", func() bool { return took.Load() != nil })
			if took.Load() != f.workKey(ids[first]) {
				t.Fatalf("the place went to %v", took.Load())
			}
		})
	}
}

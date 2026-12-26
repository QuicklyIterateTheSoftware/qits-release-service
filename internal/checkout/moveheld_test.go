package checkout_test

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target/targettest"
)

// heldNode is the workstation held back as qits-system says it (qits-5200):
// its words in the capacity read and on a container asked there, and when
// the window ends, nil when nobody knows.
type heldNode struct {
	mu    sync.Mutex
	words string
	until *time.Time
}

func (h *heldNode) says(words string, until *time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.words, h.until = words, until
}

func (h *heldNode) read() (string, *time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.words, h.until
}

// maintained starts a window of d on the workstation, for a reason that
// names other waits.
func (h *heldNode) maintained(c *clock, d time.Duration) {
	until := c.now().Add(d)
	h.says("target workstation is in maintenance until "+until.Format("2006-01-02 15:04")+"Z (memory and builder upgrade)", &until)
}

// holdable is a fixture on three nodes whose workstation can be held back.
func holdable(t *testing.T, steps string) (*fixture, *targettest.Fake, *clock, *heldNode) {
	t.Helper()
	f := newFixture(t)
	tgt := onNodes(t, f, 4)
	c, h := f.clock(), &heldNode{}
	tgt.Closed = func(id string) string {
		if id != "target-1" {
			return ""
		}
		words, _ := h.read()
		return words
	}
	rooms := f.sys.rooms
	f.sys.rooms = func(b bool) []system.Room {
		out := rooms(b)
		if words, until := h.read(); words != "" {
			out[0].FreeMB, out[0].Away, out[0].Detail, out[0].MaintenanceUntil = 0, words, words, until
			out[0].Held = !strings.HasSuffix(words, " is not connected")
		}
		return out
	}
	f.sys.bound(on(3, 3, 3))
	f.repo.Commit("main", ".config/qits/release-steps.yml", steps)
	return f, tgt, c, h
}

// waitsForNode is a condition: a step of the request waits, in the words h
// holds the workstation back with.
func (f *fixture) waitsForNode(id string, h *heldNode) func() bool {
	return func() bool {
		words, _ := h.read()
		for _, s := range f.steps(id) {
			if s.State.String() == apigen.ReleaseStepStateLeased.String() && detail(s.Detail) == "Waiting: "+words {
				return true
			}
		}
		return false
	}
}

// moves is how often a volume was purged to move its request.
func (f *fixture) moves() int {
	f.sys.mu.Lock()
	defer f.sys.mu.Unlock()
	return len(f.sys.releases)
}

// stays fails when the request leaves the workstation within d.
func (f *fixture) stays(c *clock, id string, d time.Duration) {
	f.t.Helper()
	f.passFor(c, d, 10*time.Second)
	if at := f.heldOn(id); at != "target-1" || f.moves() != 0 {
		f.t.Fatalf("it left its node for %q: %+v\n%s", at, f.view(id).Volume, f.describe())
	}
}

// The qwogs-rr-247 replay (qits-5200): on 2026-12-24 its first container
// step waited for the workstation, in maintenance for 12 hours, while
// ws-proof had room and a place. It moves without waiting a minute, once,
// and finishes there.
func TestARequestWhoseNodeIsInMaintenanceMoves(t *testing.T) {
	f, tgt, c, h := holdable(t, stepsWith("true"))
	f.sys.bound(on(3, 0, 1))
	h.maintained(c, 12*time.Hour)
	r, _ := f.folded()
	start := c.now()
	f.until("held on ws-proof", func() bool { return f.heldOn(r.ID) == "target-3" })
	if took := c.now().Sub(start); took != 0 {
		t.Fatalf("it waited %s first", took)
	}
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	f.passFor(c, 10*time.Minute, 20*time.Second)
	if at := f.heldOn(r.ID); at != "target-3" || f.moves() != 1 {
		t.Fatalf("on %s after %d moves", at, f.moves())
	}
	noExecTwice(t, tgt)
}

// A window that ends sooner than a move takes keeps the request, which
// finishes on its node after it.
func TestARequestStaysThroughAShortMaintenance(t *testing.T) {
	f, _, c, h := holdable(t, stepsWith("true"))
	h.maintained(c, 50*time.Second)
	r, _ := f.folded()
	f.until("it waits for its node", f.waitsForNode(r.ID, h))
	f.stays(c, r.ID, 50*time.Second)
	h.says("", nil)
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	f.stays(c, r.ID, time.Minute)
}

// With no place, or no memory, on another node the request stays and keeps
// what is prepared; it moves once a node has both. A place alone is never
// taken past the node's bound.
func TestARequestInMaintenanceWaitsForRoomElsewhere(t *testing.T) {
	f, tgt, c, h := holdable(t, stepsWith("true"))
	f.sys.bound(on(3, 0, 0))
	h.maintained(c, 12*time.Hour)
	r, _ := f.folded()
	f.until("it waits for its node", f.waitsForNode(r.ID, h))
	f.stays(c, r.ID, 10*time.Minute)
	rooms := f.sys.rooms
	f.sys.mu.Lock()
	f.sys.rooms = func(b bool) []system.Room {
		out := rooms(b)
		out[2].FreeMB = 0
		return out
	}
	f.sys.mu.Unlock()
	f.sys.bound(on(3, 0, 1))
	f.stays(c, r.ID, 5*time.Minute)
	f.sys.mu.Lock()
	f.sys.rooms = rooms
	f.sys.mu.Unlock()
	f.until("held on ws-proof", func() bool { return f.heldOn(r.ID) == "target-3" })
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	noExecTwice(t, tgt)
}

// Two requests, one place: one moves, the other stays.
func TestTwoRequestsInMaintenanceShareNoPlace(t *testing.T) {
	f, _, c, h := holdable(t, stepsWith("true"))
	a, _ := f.folded()
	b, _ := f.folded()
	h.maintained(c, 12*time.Hour)
	f.sys.bound(on(3, 0, 1))
	f.passFor(c, 5*time.Minute, 10*time.Second)
	ats := f.heldOn(a.ID) + "," + f.heldOn(b.ID)
	if ats != "target-1,target-3" && ats != "target-3,target-1" || f.moves() != 1 || f.sys.mostHeldOn("target-3") != 1 {
		t.Fatalf("on %s after %d moves", ats, f.moves())
	}
}

// A request that moved less than five minutes ago does not move again yet.
func TestARequestInMaintenanceMovesOnceInFiveMinutes(t *testing.T) {
	f, _, c, h := holdable(t, stepsWith("true"))
	f.sys.bound(on(3, 0, 0))
	h.maintained(c, 12*time.Hour)
	r, _ := f.folded()
	f.until("it waits for its node", f.waitsForNode(r.ID, h))
	f.sqlExec("update release_volume set moved_at = $2 where request_id = $1", r.ID, c.now())
	f.sys.bound(on(3, 3, 3))
	f.stays(c, r.ID, 280*time.Second)
	f.passFor(c, time.Minute, 10*time.Second)
	if at := f.heldOn(r.ID); at == "target-1" || f.moves() != 1 {
		t.Fatalf("on %q after %d moves", at, f.moves())
	}
}

// built is a request whose compile ran ten minutes on the workstation, and
// whose next step needs a new container there: it names another tag of the
// tools image, which is another container's image. compile runs until the
// test calls ends.
func built(t *testing.T) (f *fixture, tgt *targettest.Fake, c *clock, h *heldNode, id string, ends func()) {
	gate := filepath.Join(t.TempDir(), "go")
	f, tgt, c, h = holdable(t, "build:\n"+
		"  - name: compile\n    memory: 100\n    timeout: 3600\n    script: 'echo compile-ran; while [ ! -f "+gate+" ]; do sleep 0.05; done'\n"+
		"  - name: report\n    image: "+dsl.ImagePrefix+"release-tools:other\n    memory: 100\n    script: 'true'\n")
	ends = func() { _ = os.WriteFile(gate, nil, 0o600) }
	t.Cleanup(ends)
	r, _ := f.folded()
	f.until("compile runs", f.stepIs(r.ID, "compile", apigen.ReleaseStepStateRunning.String()))
	c.add(10 * time.Minute)
	return f, tgt, c, h, r.ID, ends
}

// A build that passed is weighed: it took ten minutes, so a window of eight
// more keeps the request, and one of twelve hours moves it. The step that
// runs when the window begins is never touched.
func TestAPassedBuildIsWeighedAgainstTheMaintenance(t *testing.T) {
	for name, tc := range map[string]struct {
		window time.Duration
		moves  bool
	}{"a short window": {8 * time.Minute, false}, "a long window": {12 * time.Hour, true}} {
		t.Run(name, func(t *testing.T) {
			f, tgt, c, h, id, ends := built(t)
			h.maintained(c, tc.window)
			for range 10 {
				f.pass()
			}
			if at := f.heldOn(id); at != "target-1" || !f.stepIs(id, "compile", apigen.ReleaseStepStateRunning.String())() {
				t.Fatalf("its running step was touched, on %q: %s", at, f.describe())
			}
			compile := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "compile")
			ends()
			if !tc.moves {
				f.until("report waits for its node", f.waitsForNode(id, h))
				f.stays(c, id, tc.window)
				h.says("", nil)
			}
			f.until("the request is ready", f.all(id, checkout.Ready))
			for _, s := range f.steps(id) {
				if s.ID == compile.ID && s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
					t.Fatalf("compile did not end by itself: %+v", s)
				}
			}
			at, runs := f.heldOn(id), ranScripts(tgt, "compile-ran")
			if tc.moves && (at == "target-1" || runs != 2) || !tc.moves && (at != "target-1" || runs != 1) {
				t.Fatalf("on %s, compile ran %d times", at, runs)
			}
			noExecTwice(t, tgt)
		})
	}
}

// Nobody knows when a window without an end or a quarantine ends: the
// request moves once it waited as long as the move costs, here a minute and
// the ten that its build took.
func TestARequestWhoseNodeIsHeldWithoutAnEndMovesLater(t *testing.T) {
	for _, words := range []string{"target workstation is in maintenance until cleared (disk)", "target workstation is quarantined"} {
		t.Run(words, func(t *testing.T) {
			f, _, c, h, id, ends := built(t)
			h.says(words, nil)
			ends()
			f.until("report waits for its node", f.waitsForNode(id, h))
			f.stays(c, id, 10*time.Minute)
			f.passFor(c, 2*time.Minute, 10*time.Second)
			f.until("held on another node", func() bool { at := f.heldOn(id); return at != "" && at != "target-1" })
		})
	}
}

// A runner that is away for a while, as in every deploy of qits-system,
// moves nothing: past its grace qits-system gives the volume up itself.
func TestARequestWhoseNodeIsOfflineStays(t *testing.T) {
	f, _, c, h := holdable(t, stepsWith("true"))
	h.says("target workstation is not connected", nil)
	r, _ := f.folded()
	f.until("it waits for its node", f.waitsForNode(r.ID, h))
	f.stays(c, r.ID, 10*time.Minute)
	h.says("", nil)
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
}

// Two replicas pass at the same time: the request moves once.
func TestTwoReplicasMoveARequestInMaintenanceOnce(t *testing.T) {
	f, tgt, c, h := holdable(t, stepsWith("true"))
	f.sys.bound(on(3, 0, 0))
	h.maintained(c, 12*time.Hour)
	r, _ := f.folded()
	f.until("it waits for its node", f.waitsForNode(r.ID, h))
	one := f.s
	f.restart()
	f.sys.bound(on(3, 3, 3))
	for range 30 {
		var wg sync.WaitGroup
		for _, s := range []*checkout.Service{one, f.s} {
			wg.Go(func() {
				if err := s.Pass(f.ctx); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
	}
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	f.sys.mu.Lock()
	named := strings.Join(f.sys.named, ",")
	f.sys.mu.Unlock()
	if f.moves() != 1 || named != "target-2" && named != "target-3" {
		t.Fatalf("%d moves, the holds named %q", f.moves(), named)
	}
	noExecTwice(t, tgt)
}

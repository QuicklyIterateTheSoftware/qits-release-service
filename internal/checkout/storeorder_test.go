package checkout_test

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// checkouts are the fold's and the automation's checkout steps, the one that
// holds a lease first.
func (f *fixture) checkouts(id string) (first, second checkout.StepView, firstKind, secondKind string) {
	f.t.Helper()
	fold, automation := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "checkout"), f.step(id, apigen.ReleaseWorktreeKindAutomation.String(), "checkout")
	if automation.State.String() != apigen.ReleaseStepStateQueued.String() {
		return automation, fold, apigen.ReleaseWorktreeKindAutomation.String(), apigen.ReleaseWorktreeKindFold.String()
	}
	return fold, automation, apigen.ReleaseWorktreeKindFold.String(), apigen.ReleaseWorktreeKindAutomation.String()
}

// A request runs one step that writes its object store at a time
// (qits-3377): the first checkout makes the store and fetches the history,
// and the other worktree's checkout stays QUEUED, saying why, until the
// first one's checkout phase ended; then it starts. Build steps are not held
// back by it.
func TestOneStepOfARequestWritesItsStoreAtATime(t *testing.T) {
	f := newFixture(t)
	r, _ := f.folded()
	f.automate(r.ID, "openapi", "")
	f.pass()
	f.pass()
	first, second, firstKind, secondKind := f.checkouts(r.ID)
	if first.State.String() != apigen.ReleaseStepStateLeased.String() || second.State.String() != apigen.ReleaseStepStateQueued.String() ||
		!strings.Contains(detail(second.Detail), `Waiting for "checkout" of another worktree, which writes the request's object store`) {
		t.Fatalf("first %+v\nsecond %+v", first, second)
	}
	if n := len(f.sys.leaseList()); n != 1 {
		t.Fatalf("%d leases while the first checkout runs", n)
	}
	f.pass()
	f.exit(r.ID, firstKind, "checkout", 0, false)
	// The first worktree's checkout step ended; its read-only origin checks run
	// concurrently with the second worktree's checkout step.
	if s := f.step(r.ID, secondKind, "checkout"); s.State.String() != apigen.ReleaseStepStateLeased.String() {
		t.Fatalf("the second checkout did not start once the first checkout step ended: %+v%s", s, f.describe())
	}
	for _, name := range []string{"check lockfile origins", "check migration versions", "check go module origins"} {
		f.exit(r.ID, firstKind, name, 0, false)
	}
	// The first worktree's dependency step runs beside the second checkout.
	if s := f.step(r.ID, firstKind, "fetch"); s.State.String() != apigen.ReleaseStepStateLeased.String() {
		t.Fatalf("%+v", s)
	}
}

// When the first checkout fails, the next one takes over: it starts and
// makes the store itself.
func TestTheNextCheckoutTakesOverWhenTheFirstFails(t *testing.T) {
	f := newFixture(t)
	r, _ := f.folded()
	f.automate(r.ID, "openapi", "")
	f.pass()
	f.pass()
	_, _, firstKind, secondKind := f.checkouts(r.ID)
	f.exit(r.ID, firstKind, "checkout", 1, false)
	if w := f.worktree(r.ID, firstKind); w.State.String() != checkout.Failed {
		t.Fatalf("%+v", w)
	}
	if s := f.step(r.ID, secondKind, "checkout"); s.State.String() != apigen.ReleaseStepStateLeased.String() {
		t.Fatalf("%+v%s", s, f.describe())
	}
}

// Run for real, with a lock directory planted on the volume: the checkouts
// of a request's three worktrees never run at the same time, because the
// service orders them (the platform's checkout takes no lock), and the store
// is made once.
func TestTheServiceOrdersTheCheckoutsOfARequest(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	if err := os.MkdirAll(filepath.Join(f.sys.volume, ".store.lock"), 0o755); err != nil {
		t.Fatal(err)
	}
	r, _ := f.folded()
	f.automate(r.ID, "openapi", "")
	f.automate(r.ID, "entity-map", "")
	f.until("every worktree is ready", f.all(r.ID, checkout.Ready))
	if f.sys.storesMost != 1 {
		t.Fatalf("%d checkout steps of one request ran at once", f.sys.storesMost)
	}
	made := 0
	for _, s := range f.steps(r.ID) {
		if s.Step == "checkout" {
			f.sys.mu.Lock()
			log := f.sys.logs[f.leaseOf(s)]
			f.sys.mu.Unlock()
			if strings.Contains(log, "making the request's object store") {
				made++
			}
		}
	}
	if made != 1 {
		t.Fatalf("the store was made %d times", made)
	}
	if fi, err := os.Stat(filepath.Join(f.sys.volume, ".store.lock")); err != nil || !fi.IsDir() {
		t.Fatal("the planted lock was changed")
	}
}

// An automation's publish step writes the store too (qits-5503): it fetches
// the fold into it, and git's check after a fetch reads the HEAD of every
// worktree, which names no commit while another worktree's checkout makes it.
// So it waits for that checkout, and a checkout waits for it.
func TestAnAutomationsPublishStepWritesTheStoreToo(t *testing.T) {
	f := newFixture(t)
	f.s.Automations = rules{}
	r, sha := f.folded()
	const kind = "entity-exposure"
	f.s.AutomationSteps = func(string) ([]dsl.PlanStep, bool) {
		return automations.Steps(automations.Kind{Name: kind, Script: "true", MemoryMB: 100, TimeoutSeconds: 60}, f.s.ToolsImage), true
	}
	if _, err := f.q.InsertAutomation(f.ctx, store.InsertAutomationParams{ID: kind + sha[:8], RequestID: r.ID, Sha: sha, Kind: kind,
		State: "RUNNING", Trigger: "FOLD", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.RunAutomation(f.ctx, r.ID, kind, sha); err != nil {
		t.Fatal(err)
	}
	fold, automation := apigen.ReleaseWorktreeKindFold.String(), apigen.ReleaseWorktreeKindAutomation.String()
	leased, queued := apigen.ReleaseStepStateLeased.String(), apigen.ReleaseStepStateQueued.String()
	publish := automations.PublishStep(kind)
	waits := func(s checkout.StepView, holder string) bool {
		return s.State.String() == queued && strings.Contains(detail(s.Detail), `Waiting for "`+holder+`" of another worktree, which writes the request's object store`)
	}
	f.pass()
	f.pass()
	if _, _, first, _ := f.checkouts(r.ID); first != automation {
		t.Fatalf("the automation's checkout is not the first:%s", f.describe())
	}
	for _, name := range []string{"checkout", "check lockfile origins", "check migration versions", "check go module origins", "fetch", automations.RunStep(kind)} {
		f.exit(r.ID, automation, name, 0, false)
	}
	// The fold's checkout holds the store: the publish step waits for it.
	if s := f.step(r.ID, fold, "checkout"); s.State.String() != leased {
		t.Fatalf("%+v%s", s, f.describe())
	}
	if s := f.step(r.ID, automation, publish); !waits(s, "checkout") {
		t.Fatalf("%+v%s", s, f.describe())
	}
	f.exit(r.ID, fold, "checkout", 0, false)
	f.pass()
	if s := f.step(r.ID, automation, publish); s.State.String() != leased {
		t.Fatalf("%+v%s", s, f.describe())
	}
	// The publish step holds the store: a new fold's checkout waits for it.
	old := f.leaseOf(f.step(r.ID, fold, "fetch"))
	f.fold(f.request(r.ID), requests.Folded, nil)
	f.pass()
	f.sys.set(old, system.Ended, nil, false)
	f.pass()
	if s := f.step(r.ID, fold, "checkout"); s.Generation != 2 || !waits(s, publish) {
		t.Fatalf("%+v%s", s, f.describe())
	}
	f.exit(r.ID, automation, publish, 1, false)
	f.pass()
	if s := f.step(r.ID, fold, "checkout"); s.State.String() != leased {
		t.Fatalf("%+v%s", s, f.describe())
	}
}

// The fold is not prepared while the dependency bump of the same commit runs
// (qits-5530): the bump's commit replaces it, and its checks took the turns
// the bump's publish step waited for. A bump that failed holds it no longer.
func TestTheFoldWaitsForItsDependencyBump(t *testing.T) {
	f := newFixture(t)
	f.s.Automations = rules{}
	r, sha := f.folded()
	const kind = "dependency-bump"
	f.s.AutomationSteps = func(string) ([]dsl.PlanStep, bool) {
		return automations.Steps(automations.Kind{Name: kind, Script: "true", MemoryMB: 100, TimeoutSeconds: 60}, f.s.ToolsImage), true
	}
	if _, err := f.q.InsertAutomation(f.ctx, store.InsertAutomationParams{ID: kind + sha[:8], RequestID: r.ID, Sha: sha, Kind: kind,
		State: "RUNNING", Trigger: "FOLD", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.RunAutomation(f.ctx, r.ID, kind, sha); err != nil {
		t.Fatal(err)
	}
	fold, automation := apigen.ReleaseWorktreeKindFold.String(), apigen.ReleaseWorktreeKindAutomation.String()
	f.pass()
	f.pass()
	held := func(after string) {
		t.Helper()
		if s := f.step(r.ID, fold, "checkout"); s.State.String() != apigen.ReleaseStepStateQueued.String() ||
			!strings.Contains(detail(s.Detail), "Waiting for the dependency-bump of this commit") {
			t.Fatalf("after %s the fold's checkout is not held: %+v%s", after, s, f.describe())
		}
	}
	held("the start")
	bump := f.worktree(r.ID, automation)
	steps := slices.DeleteFunc(f.steps(r.ID), func(s checkout.StepView) bool {
		return s.WorktreeID != bump.ID || s.Step == automations.PublishStep(kind)
	})
	slices.SortFunc(steps, func(a, b checkout.StepView) int { return cmp.Compare(a.Position, b.Position) })
	for _, s := range steps {
		f.exit(r.ID, automation, s.Step, 0, false)
		held(s.Step)
	}
	if s := f.step(r.ID, automation, automations.PublishStep(kind)); s.State.String() != apigen.ReleaseStepStateLeased.String() {
		t.Fatalf("the publish step does not run right after the bump: %+v%s", s, f.describe())
	}
	f.exit(r.ID, automation, automations.PublishStep(kind), 1, false)
	f.pass()
	if s := f.step(r.ID, fold, "checkout"); s.State.String() != apigen.ReleaseStepStateLeased.String() {
		t.Fatalf("a failed bump still holds the fold: %+v%s", s, f.describe())
	}
}

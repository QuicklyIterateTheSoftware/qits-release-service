package checkout_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// checkouts are the fold's and the source's checkout steps, the one that
// holds a lease first.
func (f *fixture) checkouts(id string) (first, second checkout.StepView, firstKind, secondKind string) {
	f.t.Helper()
	fold, source := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "checkout"), f.step(id, apigen.ReleaseWorktreeKindSource.String(), "checkout")
	if source.State.String() != apigen.ReleaseStepStateQueued.String() {
		return source, fold, apigen.ReleaseWorktreeKindSource.String(), apigen.ReleaseWorktreeKindFold.String()
	}
	return fold, source, apigen.ReleaseWorktreeKindFold.String(), apigen.ReleaseWorktreeKindSource.String()
}

// A request runs one step that writes its object store at a time
// (qits-3377): the first checkout makes the store and fetches the history,
// and the other worktree's checkout stays QUEUED, saying why, until the
// first one's checkout phase ended; then it starts. Build steps are not held
// back by it.
func TestOneStepOfARequestWritesItsStoreAtATime(t *testing.T) {
	f := newFixture(t)
	f.repo.Commit("ticket/qits-1", "a.go", "1\n")
	r := f.open(requests.Pending, "ticket/qits-1")
	f.fold(r, requests.Folded, nil)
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
	f.repo.Commit("ticket/qits-1", "a.go", "1\n")
	r := f.open(requests.Pending, "ticket/qits-1")
	f.fold(r, requests.Folded, nil)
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
	f.repo.Commit("ticket/qits-1", "a.go", "package a\n")
	f.repo.Commit("ticket/qits-2", "b.go", "package b\n")
	r := f.open(requests.Pending, "ticket/qits-1", "ticket/qits-2")
	f.fold(r, requests.Folded, nil)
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

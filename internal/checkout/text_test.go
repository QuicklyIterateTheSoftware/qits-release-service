package checkout_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// A failed step whose log carries NUL bytes and bytes that are not UTF-8
// (a build tool's binary output) is stored FAILED with its log's tail: the
// pass does not fail on the text, and the detail, the stored tail and the
// event carry neither (qits-3634).
func TestAStepLogWithNULIsStored(t *testing.T) {
	f := newFixture(t)
	r, _ := f.folded()
	f.pass()
	f.pass()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	f.sys.logs[*s.LeaseID] = "fetching\nbinary \x00\x00 output \xff\xfe here\nfatal: no\n"
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout", 1, false)
	s = f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	d := detail(s.Detail)
	if s.State.String() != apigen.ReleaseStepStateFailed.String() || !strings.Contains(d, "binary  output \uFFFD here") || !strings.Contains(d, "fatal: no") {
		t.Fatalf("%+v %q", s, d)
	}
	var tail string
	if err := f.s.DB.QueryRow(f.ctx, "select log_tail from release_step_run where id = $1", s.ID).Scan(&tail); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tail, "binary  output") {
		t.Fatalf("%q", tail)
	}
	f.bus.mu.Lock()
	published, _ := json.Marshal(f.bus.events)
	f.bus.mu.Unlock()
	for what, text := range map[string]string{"the detail": d, "the log tail": tail, "an event": string(published)} {
		if strings.ContainsRune(text, 0) || strings.Contains(text, `\u0000`) || !utf8.ValidString(text) {
			t.Errorf("%s carries a NUL or bytes that are not UTF-8: %q", what, text)
		}
	}
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); w.State.String() != checkout.Failed {
		t.Fatalf("%+v", w)
	}
}

// One item the database refuses does not stall the others: the pass goes
// on with every other worktree and every later phase, answers the failure
// naming the item, and the item moves once the database takes it
// (qits-3634).
func TestOneItemThatFailsDoesNotStallThePass(t *testing.T) {
	f := newFixture(t)
	a, _ := f.folded()
	b, _ := f.folded()
	f.pass()
	f.pass()
	sa, sb := f.step(a.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"), f.step(b.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	if sa.State.String() != apigen.ReleaseStepStateLeased.String() || sb.State.String() != apigen.ReleaseStepStateLeased.String() {
		t.Fatalf("%+v %+v", sa, sb)
	}
	// The database refuses every write of a's checkout step, as it refused
	// the NUL in qits-3634.
	for _, stmt := range []string{
		`create function refuse_step() returns trigger language plpgsql as $$
		 begin raise exception 'refused step %', old.id using errcode = '22021'; end $$`,
		fmt.Sprintf(`create trigger refuse_step before update on release_step_run
		 for each row when (old.id = %d) execute function refuse_step()`, sa.ID),
	} {
		if _, err := f.s.DB.Exec(f.ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	f.sys.set(f.leaseOf(sa), system.Exited, code(0), false)
	f.sys.set(f.leaseOf(sb), system.Exited, code(0), false)
	err := f.s.Pass(f.ctx)
	wa := f.worktree(a.ID, apigen.ReleaseWorktreeKindFold.String())
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("the steps of worktree %d", wa.ID)) || !strings.Contains(err.Error(), "refused step") {
		t.Fatalf("%v", err)
	}
	// b moved on: its checkout succeeded and its next step is leased.
	if s := f.step(b.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("%+v", s)
	}
	if s := f.step(b.ID, apigen.ReleaseWorktreeKindFold.String(), "check lockfile origins"); s.State.String() == apigen.ReleaseStepStateQueued.String() {
		t.Fatalf("b did not move on: %+v", s)
	}
	if s := f.step(a.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); s.State.String() != apigen.ReleaseStepStateLeased.String() {
		t.Fatalf("%+v", s)
	}
	if _, err := f.s.DB.Exec(f.ctx, "drop trigger refuse_step on release_step_run"); err != nil {
		t.Fatal(err)
	}
	// a's lease ended with no verdict stored, so its step runs again.
	f.pass()
	if s := f.step(a.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); s.Attempt != 2 {
		t.Fatalf("%+v", s)
	}
	f.pass()
	f.exit(a.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout", 0, false)
	if s := f.step(a.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("%+v", s)
	}
}

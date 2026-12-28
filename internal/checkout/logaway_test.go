package checkout_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/daemonhost"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// errAway is the target's answer while the step daemon's connection is being
// replaced, as during a rollout.
var errAway = fmt.Errorf("the log of c1: %w", daemonhost.ErrNotConnected)

// qits-5602: an ended step's log comes from its container while that answers,
// and is the one stored at its end while the container cannot be asked, from
// the start and for a reader in the middle of the live log. With none stored
// the read fails as it did.
func TestAnEndedStepsLogWhileItsContainerIsAway(t *testing.T) {
	f := newFixture(t)
	r, _ := f.building()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	f.sys.pages = map[string][]system.LogPage{*s.LeaseID: {
		{Text: "one\n", Truncated: true, Next: "t1"},
		{Text: "two\n"},
	}}
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 0, false)
	if p, err := f.s.StepLog(f.ctx, r.ID, s.ID, ""); err != nil || p.Source.String() != "LEASE" || p.Text != "one\n" || p.Next != "t1" {
		t.Fatalf("the container answers: %+v %v", p, err)
	}
	f.sys.logErr = errAway
	for _, after := range []string{"", "t1", "262078"} {
		if got, _ := f.allPages(r.ID, s.ID, after); got != "one\ntwo\n" {
			t.Fatalf("after %q: %q", after, got)
		}
	}
	if _, err := f.s.DB.Exec(f.ctx, `delete from release_step_log where step_run_id = $1`, s.ID); err != nil {
		t.Fatal(err)
	}
	for _, after := range []string{"", "t1"} {
		if p, err := f.s.StepLog(f.ctx, r.ID, s.ID, after); !errors.Is(err, daemonhost.ErrNotConnected) {
			t.Fatalf("none stored, after %q: %+v %v", after, p, err)
		}
	}
}

// A running step whose container cannot be asked has no log to answer now,
// and never an earlier attempt's stored one.
func TestARunningStepsLogWhileItsContainerIsAway(t *testing.T) {
	f := newFixture(t)
	r, _ := f.building()
	f.knownTests(r, "TestA")
	f.red(r.ID, failedLog("TestA"))
	f.pass()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	if s.LeaseID == nil {
		t.Fatalf("the second attempt has no lease: %+v", s)
	}
	if kept, err := f.q.GetStepLog(f.ctx, s.ID); err != nil || !strings.Contains(kept.Text, "TestA") {
		t.Fatalf("the first attempt's log: %+v %v", kept, err)
	}
	f.sys.set(*s.LeaseID, system.Running, nil, false)
	f.pass()
	f.sys.logErr = errAway
	for _, after := range []string{"", "t1"} {
		if p, err := f.s.StepLog(f.ctx, r.ID, s.ID, after); !errors.Is(err, daemonhost.ErrNotConnected) || errors.Is(err, checkout.ErrNoLogYet) || p.Text != "" {
			t.Fatalf("after %q: %+v %v", after, p, err)
		}
	}
}

package checkout_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/idptokens"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// restart is the service as a new process makes it: nothing in memory, the
// same database, qits-system and clock.
func (f *fixture) restart() {
	old := f.s
	f.s = &checkout.Service{
		DB: old.DB, Githost: old.Githost, System: f.sys, Events: old.Events, Credentials: old.Credentials,
		Platform: old.Platform, Log: old.Log, Gates: old.Gates, ToolsImage: old.ToolsImage, Now: old.Now,
		StartTimeout: old.StartTimeout, MaxAttempts: old.MaxAttempts, TargetNames: old.TargetNames, Holdings: old.Holdings,
	}
	if f.tgt != nil {
		f.s.UsePipeline(f.broken, f.execs)
	}
}

// failure is the stored failure reason of step run id.
func (f *fixture) failure(id int64) string {
	f.t.Helper()
	run, err := f.q.GetStepRun(f.ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return detail(run.Failure)
}

// A lease that stopped is ended in the pass that read it, once; an end that
// fails is tried again on a later pass, and the step does not wait for it.
func TestATerminalLeaseIsEndedOnce(t *testing.T) {
	f := newFixture(t)
	r, _ := f.folded()
	f.pass()
	f.pass()
	// FAILED without a verdict: ended, and the step runs again.
	first := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	f.sys.set(*first.LeaseID, system.Failed, nil, false)
	f.pass()
	if f.sys.ended[*first.LeaseID] != checkout.ReasonFailed || f.sys.endCount(*first.LeaseID) != 1 {
		t.Fatalf("the failed lease was not ended: %v", f.sys.ended)
	}
	f.pass()
	f.pass()
	if n := f.sys.endCount(*first.LeaseID); n != 1 {
		t.Fatalf("the failed lease was ended %d times", n)
	}
	// EXITED: its verdict is read, then it is ended, once.
	second := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	if second.Attempt != 2 || second.LeaseID == nil {
		t.Fatalf("%+v", second)
	}
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout", 0, false)
	f.pass()
	if f.sys.ended[*second.LeaseID] != checkout.ReasonExited || f.sys.endCount(*second.LeaseID) != 1 {
		t.Fatalf("the exited lease: %v", f.sys.ended)
	}
	// The end fails: the step succeeds all the same, and a later pass ends it.
	next := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check lockfile origins")
	f.sys.endErr = system.Unreachable("endLease")
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check lockfile origins", 0, false)
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check lockfile origins"); s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("%+v", s)
	}
	if f.sys.endCount(*next.LeaseID) != 0 {
		t.Fatal("ended through a failing call")
	}
	f.sys.endErr = nil
	f.pass()
	if f.sys.ended[*next.LeaseID] != checkout.ReasonOrphan || f.sys.endCount(*next.LeaseID) != 1 {
		t.Fatalf("the lease was not ended again: %v", f.sys.ended)
	}
	f.pass()
	if n := f.sys.endCount(*next.LeaseID); n != 1 {
		t.Fatalf("ended %d times", n)
	}
}

// A superseded step whose lease stopped before it could be ended has it
// ended; a withdrawn request ends every lease of its volume before the
// volume goes.
func TestSupersededAndWithdrawnStepsEndTheirLeases(t *testing.T) {
	f := newFixture(t)
	r, _ := f.folded()
	f.pass()
	f.automate(r.ID, "openapi", "")
	f.pass()
	f.foldCheckedOut(r.ID)
	f.exit(r.ID, apigen.ReleaseWorktreeKindAutomation.String(), "checkout", 0, false)
	dep := f.step(r.ID, apigen.ReleaseWorktreeKindAutomation.String(), "fetch")
	f.sys.set(*dep.LeaseID, system.Running, nil, false)
	f.pass()
	// The move's end fails; the lease then exits by itself.
	f.sys.endErr = system.Unreachable("endLease")
	f.automate(r.ID, "openapi", "")
	f.pass()
	f.sys.endErr = nil
	f.sys.set(*dep.LeaseID, system.Exited, code(0), false)
	f.pass()
	if s := stepAt(f.steps(r.ID), dep.ID); s.State.String() != apigen.ReleaseStepStateSuperseded.String() {
		t.Fatalf("%+v", s)
	}
	if f.sys.ended[*dep.LeaseID] != checkout.ReasonSuperseded {
		t.Fatalf("the superseded step's exited lease was not ended: %v", f.sys.ended)
	}

	// Withdrawn: the live steps end, then the leases left on the volume.
	live := f.step(r.ID, apigen.ReleaseWorktreeKindAutomation.String(), "checkout")
	if live.LeaseID == nil {
		t.Fatalf("%+v", live)
	}
	f.sys.add(system.Lease{ID: "left-1", OwnerRef: fmt.Sprintf("step-%d-7", dep.ID), State: system.Failed,
		WorkKey: "rel-qx-rr-1", SlotType: "RELEASE"})
	f.sys.listErr = system.Unreachable("listLeases")
	f.setState(r.ID, requests.Withdrawn, nil)
	f.pass()
	if f.sys.ended[*live.LeaseID] != checkout.ReasonSuperseded {
		t.Fatalf("the live step's lease was not ended: %v", f.sys.ended)
	}
	for _, s := range f.steps(r.ID) {
		if s.LeaseID != nil && s.State.String() == apigen.ReleaseStepStateEnding.String() {
			f.sys.set(*s.LeaseID, system.Ended, nil, false)
		}
	}
	f.pass()
	f.s.Now = func() time.Time { return time.Now().UTC().Add(time.Hour) }
	f.pass()
	if v := f.view(r.ID).Volume; v.State.String() != apigen.ReleaseVolumeStateReleasing.String() || !strings.Contains(detail(v.Detail), "end the request's leases") {
		t.Fatalf("the volume went with a lease on it: %+v", v)
	}
	f.sys.listErr = nil
	f.sys.endErr = system.Unreachable("endLease")
	f.s.Now = func() time.Time { return time.Now().UTC().Add(2 * time.Hour) }
	f.pass()
	if v := f.view(r.ID).Volume; v.State.String() != apigen.ReleaseVolumeStateReleasing.String() {
		t.Fatalf("the volume went with a lease on it: %+v", v)
	}
	f.sys.endErr = nil
	f.s.Now = func() time.Time { return time.Now().UTC().Add(3 * time.Hour) }
	f.pass()
	if f.sys.ended["left-1"] == "" {
		t.Fatalf("the lease left on the volume was not ended: %v", f.sys.ended)
	}
	if v := f.view(r.ID).Volume; v.State.String() != apigen.ReleaseVolumeStateReleased.String() {
		t.Fatalf("%+v", v)
	}
}

// The sweep ends a lease of this service that no live step holds; it
// leaves a live step's lease, another owner's and one it did not make, and
// ends at most 20 a pass.
func TestTheSweepEndsOnlyItsOwnOrphans(t *testing.T) {
	f := newFixture(t)
	r, _ := f.folded()
	f.pass()
	f.pass()
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout", 0, false)
	done := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	live := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check lockfile origins")
	if live.LeaseID == nil || live.State.String() != apigen.ReleaseStepStateLeased.String() {
		t.Fatalf("%+v", live)
	}
	f.sys.set(*live.LeaseID, system.Running, nil, false)
	orphan := func(attempt int) string { return fmt.Sprintf("step-%d-%d", done.ID, attempt) }
	for i := 1; i <= 22; i++ {
		f.sys.add(system.Lease{ID: fmt.Sprintf("orphan-%d", i), OwnerRef: orphan(10 + i), State: system.Failed,
			WorkKey: "rel-qx-rr-1", SlotType: "RELEASE"})
	}
	f.sys.add(system.Lease{ID: "ending", OwnerRef: orphan(50), State: system.Ending, WorkKey: "rel-qx-rr-1", SlotType: "RELEASE"})
	f.sys.add(system.Lease{ID: "workspace", OwnerRef: "17", State: system.Failed, WorkKey: "ws-17", SlotType: "WORKSPACE"})
	f.sys.add(system.Lease{ID: "image-build", OwnerRef: orphan(51), State: system.Failed, WorkKey: "rel-qx-rr-1", SlotType: "IMAGE_BUILD"})
	f.sys.add(system.Lease{ID: "unknown-run", OwnerRef: "step-999999-1", State: system.Failed, WorkKey: "rel-qx-rr-1", SlotType: "RELEASE"})
	f.sys.add(system.Lease{ID: "other-volume", OwnerRef: orphan(52), State: system.Failed, WorkKey: "rel-other", SlotType: "RELEASE"})
	f.sys.listErr = system.Unreachable("listLeases")
	f.pass()
	if f.sys.ended["orphan-1"] != "" {
		t.Fatal("swept without a list")
	}
	f.sys.listErr = nil
	f.pass()
	swept := 0
	for i := 1; i <= 22; i++ {
		if f.sys.ended[fmt.Sprintf("orphan-%d", i)] == checkout.ReasonOrphan {
			swept++
		}
	}
	if swept != 20 {
		t.Fatalf("%d orphans ended in one pass", swept)
	}
	f.pass()
	for _, id := range []string{"orphan-21", "orphan-22"} {
		if f.sys.ended[id] != checkout.ReasonOrphan {
			t.Fatalf("%s was not ended on the next pass", id)
		}
	}
	for _, id := range []string{*live.LeaseID, "ending", "workspace", "image-build", "unknown-run", "other-volume"} {
		if f.sys.endCount(id) != 0 {
			t.Fatalf("the sweep ended %s", id)
		}
	}
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check lockfile origins"); s.State.String() != apigen.ReleaseStepStateRunning.String() {
		t.Fatalf("%+v", s)
	}
	// One whose end fails is ended on a later pass.
	f.sys.add(system.Lease{ID: "late", OwnerRef: orphan(60), State: system.Exited, WorkKey: "rel-qx-rr-1", SlotType: "RELEASE"})
	f.sys.endErr = system.Unreachable("endLease")
	f.pass()
	f.sys.endErr = nil
	f.pass()
	if f.sys.ended["late"] != checkout.ReasonOrphan {
		t.Fatalf("%v", f.sys.ended)
	}
}

// A lease granted on a target that never starts is ended and asked for
// again, twice; then the step fails. A queued lease, waiting for memory,
// waits as long as it takes. A restart keeps the limit.
func TestALeaseThatNeverStarts(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	r, _ := f.folded()
	f.pass()
	f.pass()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	// QUEUED past the start limit: no limit, while its token lasts.
	c.add(20 * time.Minute)
	f.pass()
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); s.State.String() != apigen.ReleaseStepStateLeased.String() || s.Attempt != 1 || f.sys.endCount(*s.LeaseID) != 0 {
		t.Fatalf("a queued lease was timed out: %+v", s)
	}
	for attempt := 1; attempt <= checkout.MaxStartRetries+1; attempt++ {
		s = f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
		if s.Attempt != int32(attempt) || s.LeaseID == nil {
			t.Fatalf("attempt %d: %+v", attempt, s)
		}
		f.sys.set(*s.LeaseID, system.Granted, nil, false)
		f.pass()
		c.add(checkout.DefaultStartTimeout - time.Second)
		f.restart()
		f.pass()
		if got := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); got.Attempt != int32(attempt) || f.sys.endCount(*s.LeaseID) != 0 {
			t.Fatalf("timed out early: %+v", got)
		}
		c.add(2 * time.Second)
		f.pass()
		if f.sys.endCount(*s.LeaseID) != 1 || !strings.Contains(f.sys.ended[*s.LeaseID], "never started on target-1") {
			t.Fatalf("attempt %d: the lease was not ended: %v", attempt, f.sys.ended)
		}
		f.pass()
	}
	s = f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	if s.State.String() != apigen.ReleaseStepStateFailed.String() || !strings.Contains(detail(s.Detail), "its lease was granted and never started on target-1") ||
		f.failure(s.ID) != checkout.FailNotStarted || len(f.sys.leaseList()) != 3 {
		t.Fatalf("%+v %s", s, f.failure(s.ID))
	}
}

// Asked again after a lease that never started, a step still runs again
// as often as its lease may be lost.
func TestAStartRetryIsNotALostAttempt(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	f.s.StartTimeout = time.Minute
	f.s.MaxAttempts = 1
	r, _ := f.folded()
	f.pass()
	f.pass()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	f.sys.set(*s.LeaseID, system.Granted, nil, false)
	f.pass()
	c.add(2 * time.Minute)
	f.pass()
	f.pass()
	s = f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	if s.Attempt != 2 || s.LeaseID == nil {
		t.Fatalf("%+v", s)
	}
	f.sys.set(*s.LeaseID, system.Ended, nil, false)
	f.pass()
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); s.State.String() != apigen.ReleaseStepStateFailed.String() || !strings.Contains(detail(s.Detail), "lost the step 1 times") {
		t.Fatalf("%+v", s)
	}
}

// A step that runs longer than its limit fails, and its lease is ended. A
// restart keeps the limit.
func TestAStepThatRunsTooLong(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	r, _ := f.folded()
	f.pass()
	f.pass()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	f.sys.set(*s.LeaseID, system.Running, nil, false)
	f.sys.logs[*s.LeaseID] = "cloning\nstill cloning\n"
	f.pass()
	// The platform's checkout may run 900 s; a minute's grace on top.
	c.add(950 * time.Second)
	f.restart()
	f.pass()
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); s.State.String() != apigen.ReleaseStepStateRunning.String() {
		t.Fatalf("%+v", s)
	}
	c.add(20 * time.Second)
	f.pass()
	s = f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	if s.State.String() != apigen.ReleaseStepStateFailed.String() || !strings.Contains(detail(s.Detail), "ran longer than its limit of 900 s") ||
		!strings.Contains(detail(s.Detail), "still cloning") ||
		f.failure(s.ID) != checkout.FailTimeout {
		t.Fatalf("%+v", s)
	}
	if f.sys.endCount(*s.LeaseID) != 1 {
		t.Fatalf("its lease was not ended: %v", f.sys.ended)
	}
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); w.State.String() != checkout.Failed {
		t.Fatalf("%+v", w)
	}
}

// A step that ran before its limit was stored reads it from its plan; one
// whose plan cannot be read now runs on until it can.
func TestARunLimitFromBeforeItWasStored(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	r, _ := f.folded()
	f.pass()
	f.pass()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	f.sys.set(*s.LeaseID, system.Running, nil, false)
	f.pass()
	if _, err := f.s.DB.Exec(f.ctx, "update release_step_run set timeout_seconds = null where id = $1", s.ID); err != nil {
		t.Fatal(err)
	}
	f.restart()
	f.gh.setDown(true)
	c.add(2 * time.Hour)
	f.pass()
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); s.State.String() != apigen.ReleaseStepStateRunning.String() {
		t.Fatalf("%+v", s)
	}
	f.gh.setDown(false)
	f.pass()
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); s.State.String() != apigen.ReleaseStepStateFailed.String() || !strings.Contains(detail(s.Detail), "limit of 900 s") {
		t.Fatalf("%+v", s)
	}
}

// A step token lives as long as its step may need it: the queue allowance,
// the start limit for each time the lease may be asked for, the run limit
// and its grace; never longer than qits-idp gives.
func TestAStepTokenLivesAsLongAsItsStepNeeds(t *testing.T) {
	s := &checkout.Service{}
	if got := checkout.TokenLife(s, dsl.PlanStep{TimeoutSeconds: 600}); got != 30*time.Minute+45*time.Minute+10*time.Minute+time.Minute {
		t.Fatalf("a short step: %s", got)
	}
	if got := checkout.TokenLife(s, dsl.PlanStep{TimeoutSeconds: dsl.MaxTimeoutSeconds}); got != 30*time.Minute+45*time.Minute+2*time.Hour+time.Minute {
		t.Fatalf("a long step: %s", got)
	}
	// The checkout's repo-read token: 5460 s by default, never past the
	// 2 hours qits-idp gives the kind (qits-3509).
	fetch := dsl.PlanStep{Owner: dsl.OwnerPlatform, Phase: dsl.Checkout, Name: "checkout", TimeoutSeconds: 900}
	if got := checkout.TokenLife(s, fetch); got != 5460*time.Second {
		t.Fatalf("the checkout: %s", got)
	}
	s.StartTimeout = 10 * time.Hour
	if got := checkout.TokenLife(s, dsl.PlanStep{TimeoutSeconds: 600}); got != idptokens.MaxExpiresIn {
		t.Fatalf("past the idp's longest: %s", got)
	}
	if got := checkout.TokenLife(s, fetch); got != checkout.ReadCredentialMaxLife {
		t.Fatalf("the checkout past repo-read's longest: %s", got)
	}
}

// A start limit so long that the step needs more than a repo-read token
// can ever cover renews the token only once its queue allowance is spent,
// never on every pass.
func TestAFetchTokenIsNotRenewedForever(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	f.s.StartTimeout = 2 * time.Hour
	r, _ := f.folded()
	f.pass()
	f.pass()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	if len(f.creds.asked) != 1 || f.creds.asked[0]["expiresIn"] != checkout.ReadCredentialMaxLife {
		t.Fatalf("%v", f.creds.asked)
	}
	f.pass()
	if f.sys.endCount(*s.LeaseID) != 0 || len(f.creds.asked) != 1 {
		t.Fatalf("a fresh token renewed: %v", f.sys.ended)
	}
	c.add(tokenQueueForTests + time.Second)
	f.pass()
	if f.sys.ended[*s.LeaseID] != checkout.ReasonToken {
		t.Fatalf("the queued lease was not ended: %v", f.sys.ended)
	}
}

// tokenQueueForTests is the queue allowance of a step token (tokenQueue).
const tokenQueueForTests = 30 * time.Minute

// A lease still queued when its step token has too little life left is
// ended, and the step is asked for again with a new token; the old one is
// deleted. It is no failure, and a restart keeps the judgement.
func TestALeaseQueuedPastItsTokenIsAskedAgain(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	f.s.MaxAttempts = 1
	r, _ := f.folded()
	f.pass()
	f.pass()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	if len(f.creds.asked) != 1 {
		t.Fatalf("%v", f.creds.asked)
	}
	// The token lives 5460 s (30 min + 3 × 900 s + 900 s + 60 s); the step
	// needs 1860 s of it to start and run.
	c.add(3590 * time.Second)
	f.pass()
	if got := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); got.Attempt != 1 || f.sys.endCount(*s.LeaseID) != 0 {
		t.Fatalf("asked again early: %+v", got)
	}
	c.add(20 * time.Second)
	f.restart()
	f.pass()
	if f.sys.ended[*s.LeaseID] != checkout.ReasonToken {
		t.Fatalf("the queued lease was not ended: %v", f.sys.ended)
	}
	if !slices.Contains(f.creds.deleted, "tok-1") {
		t.Fatalf("the old token lives on: %v", f.creds.deleted)
	}
	f.pass()
	s = f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	if s.Attempt != 2 || s.State.String() != apigen.ReleaseStepStateLeased.String() || len(f.creds.asked) != 2 {
		t.Fatalf("%+v %d tokens", s, len(f.creds.asked))
	}
	// One lost lease still runs again as often as MaxAttempts says.
	f.sys.set(*s.LeaseID, system.Ended, nil, false)
	f.pass()
	if got := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); got.State.String() != apigen.ReleaseStepStateFailed.String() || !strings.Contains(detail(got.Detail), "lost the step 1 times") {
		t.Fatalf("%+v", got)
	}
}

// A lease first seen granted with too little token life left does not
// start into an expired token: it is asked for again; one with enough runs.
func TestAGrantedLeaseNeedsTokenLifeForItsRun(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	r, _ := f.folded()
	f.pass()
	f.pass()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	c.add(3700 * time.Second)
	f.sys.set(*s.LeaseID, system.Granted, nil, false)
	f.pass()
	if f.sys.ended[*s.LeaseID] != checkout.ReasonToken {
		t.Fatalf("the granted lease was not ended: %v", f.sys.ended)
	}
	f.pass()
	s = f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	f.sys.set(*s.LeaseID, system.Granted, nil, false)
	f.pass()
	f.sys.set(*s.LeaseID, system.Running, nil, false)
	f.pass()
	if got := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); got.Attempt != 2 || got.State.String() != apigen.ReleaseStepStateRunning.String() || f.sys.endCount(*s.LeaseID) != 0 {
		t.Fatalf("%+v", got)
	}
}

// A failed step's log is read before its lease ends. A read that fails is
// tried again on the next pass, the lease held; the tail then reaches the
// detail and the lease is ended after it.
func TestTheLogIsReadBeforeTheLeaseEnds(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	r, _ := f.folded()
	f.pass()
	f.pass()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	f.sys.logs[*s.LeaseID] = "fetching\nfatal: the end\n"
	f.sys.logErr = system.Unreachable("read the step log")
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout", 1, false)
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); s.State.String() == apigen.ReleaseStepStateFailed.String() ||
		!strings.Contains(detail(s.Detail), "its log is read again before its lease ends") {
		t.Fatalf("%+v %s", s, detail(s.Detail))
	}
	if n := f.sys.endCount(*s.LeaseID); n != 0 {
		t.Fatalf("the lease was ended before its log was read: %d", n)
	}
	// A restart keeps the time it first exited.
	c.add(time.Minute)
	f.restart()
	f.sys.logErr = nil
	f.pass()
	s = f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	if s.State.String() != apigen.ReleaseStepStateFailed.String() || !strings.Contains(detail(s.Detail), "fatal: the end") || *s.ExitCode != 1 {
		t.Fatalf("%+v %s", s, detail(s.Detail))
	}
	if f.sys.ended[*s.LeaseID] != checkout.ReasonExited || f.sys.endCount(*s.LeaseID) != 1 {
		t.Fatalf("the lease was not ended after its log: %v", f.sys.ended)
	}
}

// A log that cannot be read for the whole patience does not hold the
// lease: it is ended, and the detail says the log was lost.
func TestALogThatNeverComesStillEndsTheLease(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	r, _ := f.folded()
	f.pass()
	f.pass()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	f.sys.logErr = system.Unreachable("read the step log")
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout", 1, false)
	c.add(time.Minute)
	f.pass()
	if n := f.sys.endCount(*s.LeaseID); n != 0 {
		t.Fatalf("ended within the patience: %d", n)
	}
	c.add(70 * time.Second)
	f.pass()
	s = f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	if s.State.String() != apigen.ReleaseStepStateFailed.String() || !strings.Contains(detail(s.Detail), "its log cannot be read here") ||
		!strings.Contains(detail(s.Detail), "its lease was ended all the same") {
		t.Fatalf("%+v %s", s, detail(s.Detail))
	}
	if f.sys.endCount(*s.LeaseID) != 1 {
		t.Fatalf("the lease was not ended: %v", f.sys.ended)
	}
}

// A step that succeeds and prints nothing the platform reads waits for its log
// too (qits-5578): a read that failed holds the lease, and the next pass keeps
// the whole log.
func TestASucceededStepsUnreadLogIsReadAgain(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	r, _ := f.building()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	lease := f.leaseOf(s)
	f.sys.logs[lease] = "what the build printed\n"
	f.sys.logErr = system.Unreachable("read the step log")
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 0, false)
	s = f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	if s.State.String() == apigen.ReleaseStepStateSucceeded.String() || !strings.Contains(detail(s.Detail), "its log is read again before its lease ends") {
		t.Fatalf("%+v %s", s, detail(s.Detail))
	}
	if n := f.sys.endCount(lease); n != 0 {
		t.Fatalf("the lease was ended before its log was read: %d", n)
	}
	// A restart keeps the hold.
	c.add(time.Minute)
	f.restart()
	f.sys.logErr = nil
	f.pass()
	s = f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	if s.State.String() != apigen.ReleaseStepStateSucceeded.String() || detail(s.Detail) != "" || f.sys.endCount(lease) != 1 {
		t.Fatalf("%+v %s %v", s, detail(s.Detail), f.sys.ended)
	}
	if kept, err := f.q.GetStepLog(f.ctx, s.ID); err != nil || !strings.Contains(kept.Text, "what the build printed") {
		t.Fatalf("%+v %v", kept, err)
	}
}

// One whose log never comes succeeds all the same after two minutes, and says
// that its log is lost, on the step and in the place of the log (qits-5578).
func TestASucceededStepWhoseLogNeverComes(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	r, _ := f.building()
	lease := f.leaseOf(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build"))
	f.sys.logErr = system.Unreachable("read the step log")
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 0, false)
	c.add(110 * time.Second)
	f.pass()
	if n := f.sys.endCount(lease); n != 0 {
		t.Fatalf("ended within the patience: %d", n)
	}
	c.add(11 * time.Second)
	f.pass()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	if s.State.String() != apigen.ReleaseStepStateSucceeded.String() || *s.ExitCode != 0 || !strings.HasPrefix(detail(s.Detail), checkout.LogUnreadNote) ||
		!strings.Contains(detail(s.Detail), "read the step log") || f.sys.endCount(lease) != 1 {
		t.Fatalf("%+v %s %v", s, detail(s.Detail), f.sys.ended)
	}
	if p, err := f.s.StepLog(f.ctx, r.ID, s.ID, ""); err != nil || p.Source.String() != "STORED" || !strings.HasPrefix(p.Text, checkout.UnreadLogPrefix) || !strings.Contains(p.Text, "read the step log") {
		t.Fatalf("%+v %v", p, err)
	}
}

// A log that is not there, or is withheld for good, holds no step that passed.
func TestASucceededStepWithNoLogToReadHoldsNothing(t *testing.T) {
	parallel(t)
	for name, logErr := range map[string]error{"missing": system.ErrNoLog, "withheld": errWithheld} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			r, _ := f.building()
			lease := f.leaseOf(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build"))
			f.sys.logErr = logErr
			f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 0, false)
			s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
			if s.State.String() != apigen.ReleaseStepStateSucceeded.String() || detail(s.Detail) != "" || f.sys.endCount(lease) != 1 {
				t.Fatalf("%+v %s %v", s, detail(s.Detail), f.sys.ended)
			}
		})
	}
}

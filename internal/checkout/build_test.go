package checkout_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/deployedpacts"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/parity"
	"qits.wohlben.eu/qits-release-service/internal/reports"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// beforeBuild are the steps of the fold's worktree before its build phase.
var beforeBuild = []string{"checkout", "check lockfile origins", "check migration versions", "check go module origins", "fetch"}

// buildChecks are the platform's checks the build phase starts with, each a
// 0-MB step in the tools image.
var buildChecks = []string{"check application consistency", "check pact parity"}

// through lets each named step of the fold's worktree exit 0.
func (f *fixture) through(id string, names ...string) {
	f.t.Helper()
	for _, n := range names {
		f.exit(id, apigen.ReleaseWorktreeKindFold.String(), n, 0, false)
	}
}

// reportLog is what a report step that found one test prints.
var reportLog = reports.SummaryPrefix + `{"testResults":{"files":1,"tests":1,"failed":0,"skipped":0},"warnings":0}` + "\n"

// built lets the fold's build step pass, and then its report step, when
// it started.
func (f *fixture) built(id string) {
	f.t.Helper()
	f.exit(id, apigen.ReleaseWorktreeKindFold.String(), "build", 0, false)
	if s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), dsl.ReportsStep); s.LeaseID != nil && s.State.String() != apigen.ReleaseStepStateSkipped.String() {
		f.reported(id, reportLog)
	}
}

// reported lets the report step exit 0 having printed log.
func (f *fixture) reported(id, log string) {
	f.t.Helper()
	lease := f.leaseOf(f.step(id, apigen.ReleaseWorktreeKindFold.String(), dsl.ReportsStep))
	f.sys.mu.Lock()
	f.sys.logs[lease] = f.sys.bind(lease, log)
	f.sys.mu.Unlock()
	f.exit(id, apigen.ReleaseWorktreeKindFold.String(), dsl.ReportsStep, 0, false)
}

// noPacts is what a fetch of the deployed pacts that got none prints.
const noPacts = deployedpacts.CountPrefix + "0\n"

// fetchedPacts lets the fetch of the deployed pacts exit with c having
// printed log.
func (f *fixture) fetchedPacts(id, log string, c int) {
	f.t.Helper()
	lease := f.leaseOf(f.step(id, apigen.ReleaseWorktreeKindFold.String(), dsl.DeployedPactsStep))
	f.sys.mu.Lock()
	f.sys.logs[lease] = f.sys.bind(lease, log)
	f.sys.mu.Unlock()
	f.exit(id, apigen.ReleaseWorktreeKindFold.String(), dsl.DeployedPactsStep, c, false)
}

// prepared folds a request and runs it up to its build phase.
func (f *fixture) prepared() (store.ReleaseRequest, string) {
	f.t.Helper()
	r, sha := f.folded()
	f.pass()
	f.pass()
	f.through(r.ID, beforeBuild...)
	return r, sha
}

// building folds a request and runs it up to its build step's lease.
func (f *fixture) building() (store.ReleaseRequest, string) {
	f.t.Helper()
	r, sha := f.prepared()
	f.through(r.ID, buildChecks...)
	return r, sha
}

// started is the lease the fold's step asked for.
func (f *fixture) started(id, name string) system.StepLease {
	f.t.Helper()
	s := f.run(f.step(id, apigen.ReleaseWorktreeKindFold.String(), name))
	if s.OwnerRef == nil {
		f.t.Fatalf("%s asked for no lease: %+v", name, s)
	}
	for _, l := range f.sys.leaseList() {
		if l.OwnerRef == *s.OwnerRef {
			return l
		}
	}
	f.t.Fatalf("no lease for %s", name)
	return system.StepLease{}
}

// verdictOf is the stored build verdict of the request's fold at sha.
func (f *fixture) verdictOf(id, sha string) store.ReleaseBuildVerdict {
	f.t.Helper()
	v, err := f.q.GetVerdict(f.ctx, store.GetVerdictParams{RequestID: id, Sha: sha})
	if err != nil {
		f.t.Fatalf("no verdict of %s: %v", sha, err)
	}
	return v
}

func (f *fixture) run(s checkout.StepView) store.ReleaseStepRun {
	f.t.Helper()
	run, err := f.q.GetStepRun(f.ctx, s.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return run
}

// Acceptance: a build waits for memory, not for a slot. Its lease asks the
// step's MB; a lease qits-system queues is waited for, however long; two
// requests' builds run side by side when the memory allows.
func TestABuildWaitsForMemoryNotForASlot(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	a, shaA := f.building()
	b, shaB := f.building()
	la, lb := f.step(a.ID, apigen.ReleaseWorktreeKindFold.String(), "build"), f.step(b.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	if la.State.String() != apigen.ReleaseStepStateLeased.String() || lb.State.String() != apigen.ReleaseStepStateLeased.String() {
		t.Fatalf("%+v %+v", la, lb)
	}
	for _, l := range f.sys.leaseList() {
		if strings.Contains(l.Env["QITS_RELEASE_STEP"], "prologue: build/build ---") && l.MemoryMB != 100 {
			t.Fatalf("a build lease of %d MB", l.MemoryMB)
		}
	}
	// The step run says what its lease asks and where it was placed; a
	// checkout step asks 0 MB.
	if la.MemoryMb == nil || *la.MemoryMb != 100 || la.TargetName == nil || *la.TargetName != "target-1" {
		t.Fatalf("the build's placement: %v %v", la.MemoryMb, la.TargetName)
	}
	if co := f.step(a.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); co.MemoryMb == nil || *co.MemoryMb != 0 || co.TargetName == nil {
		t.Fatalf("the checkout's placement: %+v", co)
	}
	// A lease qits-system places elsewhere later is read so.
	f.sys.mu.Lock()
	f.sys.leases[*la.LeaseID].TargetID = "target-2"
	f.sys.mu.Unlock()
	f.pass()
	if s := f.step(a.ID, apigen.ReleaseWorktreeKindFold.String(), "build"); s.TargetName == nil || *s.TargetName != "target-2" {
		t.Fatalf("the build's target: %v", s.TargetName)
	}
	// One read shows it all: the volume, the worktrees and the steps.
	w, err := f.s.Watch(f.ctx, a.ID)
	if err != nil || w.Volume == nil || w.Volume.WorkKey == "" || len(w.Worktrees) == 0 || len(w.Steps) != len(f.steps(a.ID)) {
		t.Fatalf("watch: %+v %v", w, err)
	}
	// Queued at qits-system for hours: still waited for, never lost.
	for range 5 {
		c.add(time.Hour)
		f.pass()
	}
	if s := f.step(a.ID, apigen.ReleaseWorktreeKindFold.String(), "build"); s.State.String() != apigen.ReleaseStepStateLeased.String() || s.Attempt != 1 || *s.LeaseID != *la.LeaseID {
		t.Fatalf("%+v", s)
	}
	if v := f.verdictOf(a.ID, shaA); v.State != requests.VerdictRunning {
		t.Fatalf("%+v", v)
	}
	// Granted, then both run at once.
	f.sys.set(*la.LeaseID, system.Granted, nil, false)
	f.pass()
	f.sys.set(*la.LeaseID, system.Running, nil, false)
	f.sys.set(*lb.LeaseID, system.Running, nil, false)
	f.pass()
	if f.step(a.ID, apigen.ReleaseWorktreeKindFold.String(), "build").State.String() != apigen.ReleaseStepStateRunning.String() || f.step(b.ID, apigen.ReleaseWorktreeKindFold.String(), "build").State.String() != apigen.ReleaseStepStateRunning.String() {
		t.Fatalf("the two builds do not run together:%s", f.describe())
	}
	f.built(a.ID)
	f.built(b.ID)
	if f.verdictOf(a.ID, shaA).State != requests.VerdictGreen || f.verdictOf(b.ID, shaB).State != requests.VerdictGreen {
		t.Fatal("not green")
	}
}

// Acceptance: a verdict is per fold commit. A new fold ends the running
// build of the old one, its open verdict is superseded, and the new fold
// starts over from the dependency key check: the fetch is told its key did
// not change.
func TestAVerdictIsPerFold(t *testing.T) {
	f := newFixture(t)
	r, old := f.building()
	build := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	f.sys.set(*build.LeaseID, system.Running, nil, false)
	f.pass()
	if v := f.verdictOf(r.ID, old); v.State != requests.VerdictRunning {
		t.Fatalf("%+v", v)
	}
	sha := f.fold(f.request(r.ID), requests.Folded, map[string]string{"x.go": "package x\n"})
	f.pass()
	f.pass()
	if f.sys.ended[*build.LeaseID] != checkout.ReasonSuperseded {
		t.Fatalf("the old build's lease was not ended: %v", f.sys.ended)
	}
	f.sys.set(*build.LeaseID, system.Ended, nil, false)
	f.pass()
	if s := f.run(build); s.State != apigen.ReleaseStepStateSuperseded.String() {
		t.Fatalf("%+v", s)
	}
	if v := f.verdictOf(r.ID, old); v.State != requests.VerdictSuperseded {
		t.Fatalf("the old verdict still counts: %+v", v)
	}
	before := len(f.sys.leaseList())
	f.through(r.ID, "checkout", "check lockfile origins", "check migration versions", "check go module origins")
	// The install is told its key did not change (qits-3976).
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "fetch"); s.Generation != 2 || s.State.String() != apigen.ReleaseStepStateLeased.String() || f.kept(s) != "1" {
		t.Fatalf("the install was not told its key is unchanged: %+v", s)
	}
	if n := len(f.sys.leaseList()) - before; n != 4 {
		t.Fatalf("%d leases for the new fold, want its 3 origin checks and the fetch", n)
	}
	f.through(r.ID, "fetch")
	f.through(r.ID, buildChecks...)
	f.built(r.ID)
	if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictGreen {
		t.Fatalf("%+v", v)
	}
	if v := f.verdictOf(r.ID, old); v.State != requests.VerdictSuperseded {
		t.Fatalf("%+v", v)
	}
}

// reqGithost is the fixture's git repository as the request service reads
// it; the reads the gates do not make answer an error.
type reqGithost struct{ *gitGithost }

var errNotHere = errors.New("not read by the gates")

func (reqGithost) Repository(context.Context, string) (githost.Repository, error) {
	return githost.Repository{}, errNotHere
}
func (reqGithost) ProjectRepositories(context.Context, string) ([]githost.Repository, error) {
	return nil, errNotHere
}
func (reqGithost) Merge(context.Context, string, githost.Merge) (githost.MergeResult, error) {
	return githost.MergeResult{}, errNotHere
}
func (reqGithost) Log(context.Context, string, string, string) (githost.Log, error) {
	return githost.Log{}, errNotHere
}
func (reqGithost) ChangesFrom(context.Context, string, string, string, int) (githost.Changes, error) {
	return githost.Changes{}, errNotHere
}
func (reqGithost) Diff(context.Context, string, string, string, string) (githost.FileDiff, error) {
	return githost.FileDiff{}, errNotHere
}
func (reqGithost) DiffFrom(context.Context, string, string, string, string, string) (githost.FileDiff, error) {
	return githost.FileDiff{}, errNotHere
}
func (reqGithost) Submodule(context.Context, string, string, string, string) (githost.Submodule, error) {
	return githost.Submodule{}, errNotHere
}
func (reqGithost) SubmoduleDiff(context.Context, string, string, string, string, string) (githost.FileDiff, error) {
	return githost.FileDiff{}, errNotHere
}
func (reqGithost) KeepsGivenUp(context.Context, string, string, string) (bool, error) {
	return false, errNotHere
}
func (reqGithost) DeleteBranch(context.Context, string, string, string, string) error {
	return errNotHere
}

// handover records the requests handed over at READY.
type handover struct{ ready []string }

func (h *handover) Ready(_ context.Context, v requests.View) {
	h.ready = append(h.ready, v.QualifiedID)
}

// Acceptance: the approval of a green fold goes on at once, on the same
// volume: the request is READY and handed over, and no step runs after
// the approval, so nothing is checked out or installed again.
func TestApprovalOfAGreenFoldGoesOnAtOnce(t *testing.T) {
	f := newFixture(t)
	f.repo.Commit("main", ".config/qits/release-requests.yml", "manual-review: true\n")
	h := &handover{}
	rs := &requests.Service{DB: f.s.DB, Githost: reqGithost{f.gh}, Events: f.s.Events, Log: f.s.Log, Releaser: h}
	f.s.Gates = rs
	r, sha := f.building()
	f.built(r.ID)
	if got := f.request(r.ID); got.State != requests.Folded || !strings.Contains(*got.Detail, "Waiting for approval") {
		t.Fatalf("%s %v", got.State, got.Detail)
	}
	leases, steps, w := len(f.sys.leaseList()), len(f.steps(r.ID)), f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String())
	person := requests.Caller{Principal: "alice", Subject: "alice", Roles: []string{"qits:admin"}, CredentialType: "cli"}
	v, err := rs.Decide(f.ctx, "repo-1", r.ID, requests.DecisionApproved, sha, nil, person)
	if err != nil || v.State != requests.Ready || len(h.ready) != 1 || h.ready[0] != r.QualifiedID {
		t.Fatalf("%v %s %v", err, v.State, h.ready)
	}
	for range 3 {
		f.pass()
	}
	if len(f.sys.leaseList()) != leases || len(f.steps(r.ID)) != steps {
		t.Fatalf("steps ran after the approval:%s", f.describe())
	}
	if got := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); got.Generation != w.Generation || got.State.String() != checkout.Ready {
		t.Fatalf("%+v", got)
	}
	if got := f.request(r.ID); got.State != requests.Ready || len(h.ready) != 1 {
		t.Fatalf("%s %v", got.State, h.ready)
	}
}

// The build waits for the gates before it; a gate that cannot be read
// fails the pass, which comes again.
func TestTheBuildWaitsForItsGates(t *testing.T) {
	f := newFixture(t)
	g := f.s.Gates.(*gates)
	g.hold = "an upstream release is in flight"
	r, _ := f.prepared()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), buildChecks[0])
	if s.State.String() != apigen.ReleaseStepStateQueued.String() || s.LeaseID != nil || !strings.Contains(detail(s.Detail), "an upstream release") {
		t.Fatalf("%+v", s)
	}
	f.pass()
	g.mu.Lock()
	g.hold, g.err = "", errors.New("database gone")
	g.mu.Unlock()
	if err := f.s.Pass(f.ctx); err == nil || !strings.Contains(err.Error(), "database gone") {
		t.Fatalf("%v", err)
	}
	g.mu.Lock()
	g.err = nil
	g.mu.Unlock()
	f.pass()
	f.through(r.ID, buildChecks...)
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build"); s.State.String() != apigen.ReleaseStepStateLeased.String() {
		t.Fatalf("%+v", s)
	}
	if g.evaluated == 0 {
		t.Fatal("the gates were never read")
	}
}

// An image build through BuildKit is owed, not run: no build step gets a
// credential. The verdict is BLOCKED with its reason.
func TestAnImageBuildIsOwed(t *testing.T) {
	f := newFixture(t)
	f.repo.Commit("main", ".config/qits/release-steps.yml", strings.Replace(stepsYML, "    memory: 100\n", "    memory: 100\n    buildkit: true\n", 1))
	r, sha := f.building()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	if s.State.String() != apigen.ReleaseStepStateOwed.String() || s.LeaseID != nil || !strings.Contains(detail(s.Detail), "BuildKit") {
		t.Fatalf("%+v", s)
	}
	// The verdict waits for the steps after it, which still run.
	f.reported(r.ID, reportLog)
	if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictBlocked || *v.Reason != checkout.FailBuildkit {
		t.Fatalf("%+v", v)
	}
}

// Without the tools image the lockfile origin check cannot run: the
// worktree fails there, and no build starts.
func TestTheOriginCheckWithoutItsImage(t *testing.T) {
	f := newFixture(t)
	f.s.ToolsImage = ""
	r, sha := f.folded()
	f.pass()
	f.pass()
	f.through(r.ID, "checkout")
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check lockfile origins")
	if s.State.String() != apigen.ReleaseStepStateFailed.String() || !strings.Contains(detail(s.Detail), "QITS_RELEASE_TOOLS_IMAGE") {
		t.Fatalf("%+v", s)
	}
	if b := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build"); b.State.String() != apigen.ReleaseStepStateSkipped.String() {
		t.Fatalf("%+v", b)
	}
	if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictRed || *v.Reason != checkout.FailPlan {
		t.Fatalf("%+v", v)
	}
}

// A lockfile origin check that fails stops the fold before its build.
func TestTheOriginCheckFails(t *testing.T) {
	f := newFixture(t)
	r, sha := f.folded()
	f.pass()
	f.pass()
	f.through(r.ID, "checkout")
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check lockfile origins", 1, false)
	if b := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build"); b.State.String() != apigen.ReleaseStepStateSkipped.String() || b.LeaseID != nil {
		t.Fatalf("%+v", b)
	}
	if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictRed || *v.Reason != checkout.FailStep {
		t.Fatalf("%+v", v)
	}
}

// A build the kernel killed for its memory fails with reason MEMORY; its
// log tail is kept, redacted, and read before its lease ends.
func TestABuildKilledForItsMemory(t *testing.T) {
	f := newFixture(t)
	r, sha := f.building()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	f.sys.logs[*s.LeaseID] = "compiling\nAuthorization: Bearer qits_tok_secret123\nkilled\n"
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 137, true)
	run := f.run(s)
	if run.State != apigen.ReleaseStepStateFailed.String() || *run.Failure != checkout.FailMemory || run.LogTail == nil ||
		strings.Contains(*run.LogTail, "qits_tok_secret") || !strings.Contains(*run.LogTail, "killed") {
		t.Fatalf("%+v %v", run, text(run.LogTail))
	}
	if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictRed || *v.Reason != checkout.FailMemory {
		t.Fatalf("%+v", v)
	}
	if reads := f.sys.logReads; len(reads) == 0 || reads[len(reads)-1] != *s.LeaseID+"@" {
		t.Fatalf("%v", reads)
	}
}

// A build lease qits-system refuses fails the build; one it loses three
// times fails it too, each with its reason.
func TestABuildLeaseRefusedOrLost(t *testing.T) {
	parallel(t)
	t.Run("refused", func(t *testing.T) {
		f := newFixture(t)
		f.sys.startErr = nil
		r, sha := f.folded()
		f.pass()
		f.pass()
		f.through(r.ID, beforeBuild[:4]...)
		f.sys.startErr = system.Refusal("createLease", 400, "MEMORY_OVER_POOL")
		f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "fetch", 0, false)
		if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictRed || *v.Reason != checkout.FailLeaseRefused {
			t.Fatalf("%+v", v)
		}
	})

	t.Run("lost", func(t *testing.T) {
		g := newFixture(t)
		q, sha2 := g.building()
		for range checkout.DefaultMaxAttempts {
			s := g.step(q.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
			g.sys.set(*s.LeaseID, system.Ended, nil, false)
			g.pass()
			g.pass()
		}
		if v := g.verdictOf(q.ID, sha2); v.State != requests.VerdictRed || *v.Reason != checkout.FailLeaseLost {
			t.Fatalf("%+v %s", v, g.describe())
		}
	})
}

// QA rerun: the fold's build runs again on the standing checkout; the
// install is skipped. A fold not checked out, or one still building, is
// refused.
func TestRerunTheBuild(t *testing.T) {
	f := newFixture(t)
	r := f.open(requests.Pending)
	if err := f.s.Rerun(f.ctx, r.ID); !errors.Is(err, checkout.ErrNotRerunnable) {
		t.Fatal(err)
	}
	if err := f.s.Rerun(f.ctx, "nope"); err == nil {
		t.Fatal("a rerun of no request")
	}
	r, sha := f.building()
	if err := f.s.Rerun(f.ctx, r.ID); !errors.Is(err, checkout.ErrNotRerunnable) {
		t.Fatalf("a rerun while building: %v", err)
	}
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 1, false)
	if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictRed {
		t.Fatalf("%+v", v)
	}
	f.reported(r.ID, reportLog)
	if err := f.s.Rerun(f.ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.through(r.ID, "checkout")
	for _, name := range []string{"check lockfile origins", "check migration versions", "check go module origins"} {
		if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), name); s.Generation != 2 || s.State.String() != apigen.ReleaseStepStateSkipped.String() {
			t.Fatalf("%s: %+v", name, s)
		}
	}
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "fetch"); s.Generation != 2 || s.State.String() != apigen.ReleaseStepStateLeased.String() || f.kept(s) != "1" {
		t.Fatalf("%+v", s)
	}
	f.through(r.ID, "fetch")
	f.through(r.ID, buildChecks...)
	f.built(r.ID)
	if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictGreen {
		t.Fatalf("%+v", v)
	}
}

// A step's log: paged from qits-system while its lease has a container,
// redacted; nothing yet while its lease waits; the kept tail once the
// container is gone; refusals for a step of another request.
func TestAStepsLog(t *testing.T) {
	parallel(t)
	t.Run("leased and stored", func(t *testing.T) {
		f := newFixture(t)
		r, _ := f.building()
		s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
		// LEASED, qits-system has no log yet: not an error.
		f.sys.logErr = system.ErrNoLog
		if _, err := f.s.StepLog(f.ctx, r.ID, s.ID, ""); !errors.Is(err, checkout.ErrNoLogYet) {
			t.Fatal(err)
		}
		f.sys.logErr = errors.New("qits-system: 503")
		if _, err := f.s.StepLog(f.ctx, r.ID, s.ID, ""); err == nil || errors.Is(err, checkout.ErrNoLogYet) {
			t.Fatal(err)
		}
		f.sys.logErr = nil
		f.sys.pages = map[string][]system.LogPage{*s.LeaseID: {
			{Text: "one qits_tok_abc\n", Truncated: true, Next: "t1"},
			{Text: "two\n", Next: "t2"},
		}}
		p, err := f.s.StepLog(f.ctx, r.ID, s.ID, "")
		if err != nil || p.Source.String() != "LEASE" || p.Text != "one [redacted]\n" && strings.Contains(p.Text, "qits_tok_") || !p.Truncated || p.Next != "t1" {
			t.Fatalf("%+v %v", p, err)
		}
		if p, err = f.s.StepLog(f.ctx, r.ID, s.ID, "t1"); err != nil || p.Text != "two\n" || p.Truncated {
			t.Fatalf("%+v %v", p, err)
		}
		// It fails: both pages are read into its tail before the lease ends.
		f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 2, false)
		if run := f.run(s); !strings.Contains(text(run.LogTail), "one") || !strings.Contains(text(run.LogTail), "two") {
			t.Fatalf("%q", text(run.LogTail))
		}
		f.sys.logErr = system.ErrNoLog
		if p, err = f.s.StepLog(f.ctx, r.ID, s.ID, ""); err != nil || p.Source.String() != "STORED" || !strings.Contains(p.Text, "two") {
			t.Fatalf("%+v %v", p, err)
		}
		// Asked with the lease's cursor, it is still the stored tail, whole,
		// and the end of the log (qits-4003).
		if p, err = f.s.StepLog(f.ctx, r.ID, s.ID, "t1"); err != nil || p.Source.String() != "STORED" || p.Next != "" || !strings.Contains(p.Text, "two") {
			t.Fatalf("the stored tail after the lease's cursor: %+v %v", p, err)
		}
		// A step that never got a lease: queued has nothing yet, skipped
		// answers an empty page.
		other := f.open(requests.Pending)
		if _, err := f.s.StepLog(f.ctx, other.ID, s.ID, ""); !errors.Is(err, checkout.ErrNoStep) {
			t.Fatal(err)
		}
		if _, err := f.s.StepLog(f.ctx, r.ID, 99999, ""); !errors.Is(err, checkout.ErrNoStep) {
			t.Fatal(err)
		}
	})
	t.Run("queued and skipped", func(t *testing.T) {
		g := newFixture(t)
		q, _ := g.folded()
		g.pass()
		g.pass()
		queued := g.step(q.ID, apigen.ReleaseWorktreeKindFold.String(), "fetch")
		if _, err := g.s.StepLog(g.ctx, q.ID, queued.ID, ""); !errors.Is(err, checkout.ErrNoLogYet) {
			t.Fatal(err)
		}
		g.exit(q.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout", 1, false)
		if p, err := g.s.StepLog(g.ctx, q.ID, queued.ID, ""); err != nil || p.Source.String() != "STORED" || p.Text != "" {
			t.Fatalf("%+v %v", p, err)
		}
	})
}

// A long log of a failed step keeps its head and its newest whole lines,
// at most 512 KiB, with a line where the rest was left out (qits-3944);
// its whole log is kept besides, up to 8 MiB, and reads as cut
// (qits-4008). A log whose cursor is no byte offset (a lease's) is read
// for 32 pages at most; a command's is read at its end
// (TestTheEndOfAHugeLogIsReadBySeeking).
func TestALongLogKeepsItsTail(t *testing.T) {
	f := newFixture(t)
	r, _ := f.building()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	line := strings.Repeat("x", 99) + "\n"
	var pages []system.LogPage
	for i := range 40 {
		pages = append(pages, system.LogPage{Text: strings.Repeat(line, 1000), Truncated: true, Next: fmt.Sprintf("t%d", i)})
	}
	f.sys.pages = map[string][]system.LogPage{*s.LeaseID: pages}
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 1, false)
	tail := text(f.run(s).LogTail)
	if len(tail) > 513<<10 || len(tail) < 500<<10 || !strings.HasPrefix(tail, "x") ||
		!strings.Contains(tail, " lines cut here] …\n") || !strings.HasSuffix(tail, "the rest of the log, unread, cut here] …\n") {
		t.Fatalf("%d bytes", len(tail))
	}
	// 32 pages at most are read.
	n := 0
	for _, read := range f.sys.logReads {
		if strings.HasPrefix(read, *s.LeaseID+"@") {
			n++
		}
	}
	if n != 32 {
		t.Fatalf("%d pages read", n)
	}
	// The stored log is every page read, whole, then the line that says
	// the rest was not read; it reads as cut and pages by stored:<n>.
	f.sys.logErr = system.ErrNoLog
	var all strings.Builder
	after := ""
	for range 10 {
		p, err := f.s.StepLog(f.ctx, r.ID, s.ID, after)
		if err != nil || p.Source.String() != "STORED" || !p.Cut {
			t.Fatalf("%+v %v", p.Cut, err)
		}
		all.WriteString(p.Text)
		if !p.Truncated {
			break
		}
		after = p.Next
	}
	got := all.String()
	if want := strings.Repeat(line, 32*1000); !strings.HasPrefix(got, want) || !strings.HasSuffix(got, "the rest of the log, unread, cut here] …\n") || len(got) > len(want)+100 {
		t.Fatalf("%d bytes", len(got))
	}
}

// Every step that ends with an exit code keeps its log whole (qits-4008):
// one that passed too, read once before its lease ends, its bearers
// redacted.
func TestAPassedStepKeepsItsWholeLog(t *testing.T) {
	f := newFixture(t)
	r, _ := f.building()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	f.sys.pages = map[string][]system.LogPage{*s.LeaseID: {
		{Text: "one Bearer qits_tok_abc\n", Truncated: true, Next: "t1"},
		{Text: "\x1b[32mtwo\x1b[0m\n", Next: "t2"},
	}}
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 0, false)
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build"); s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("%+v", s)
	}
	f.sys.logErr = system.ErrNoLog
	p, err := f.s.StepLog(f.ctx, r.ID, s.ID, "")
	if err != nil || p.Source.String() != "STORED" || p.Cut || p.Truncated || p.Next != "" ||
		p.Text != "one Bearer <redacted>\n\x1b[32mtwo\x1b[0m\n" {
		t.Fatalf("%+v %v", p, err)
	}
	if f.sys.endCount(*s.LeaseID) != 1 {
		t.Fatalf("%v", f.sys.ended)
	}
}

func text(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// A build step that declares check-outputs: runs the kind's script after
// its own; the check <kind> step after it is a tokenless tool step told the
// kind and what the fold holds under its paths, read from the githost; its
// failure (stale output) makes the verdict red.
func TestTheOutputCheckSteps(t *testing.T) {
	withCheck := strings.Replace(stepsYML, "    memory: 100\n", "    memory: 100\n    check-outputs: [entity-diagram]\n", 1)
	const check = "check entity-diagram"
	f := newFixture(t)
	f.s.AutomationSteps = func(string) ([]dsl.PlanStep, bool) {
		return []dsl.PlanStep{{Name: "run entity-diagram", Script: "echo regenerating the diagram\n", MemoryMB: 4000}}, true
	}
	f.repo.Commit("main", ".config/qits/release-steps.yml", withCheck)
	f.repo.Commit("main", "docs/database/a.md", "a\n")
	r, sha := f.building()
	build := f.started(r.ID, "build")
	if !strings.Contains(build.Env["QITS_RELEASE_STEP"], "regenerating the diagram") || build.MemoryMB != 4000 {
		t.Fatalf("the build step: %d %s", build.MemoryMB, build.Env["QITS_RELEASE_STEP"])
	}
	f.built(r.ID)
	lease := f.started(r.ID, check)
	if _, refs := lease.Env[automations.EnvCheckReferences]; lease.Env[automations.EnvCheckKind] != "entity-diagram" ||
		!strings.HasSuffix(lease.Env[automations.EnvCheckManifest], " docs/database/a.md") || refs ||
		lease.Env["QITS_TOKEN"] != "" || lease.MemoryMB != 0 {
		t.Fatalf("%+v", lease)
	}
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), check, 1, false)
	if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictRed {
		t.Fatalf("%+v", v)
	}
}

// When an automation kind is already FRESH at the fold's commit, QA's build
// step skips regenerating it and the check <kind> step is skipped so the
// suite does not run twice on the same commit. When the automation row is
// DEFERRED or FAILED (not FRESH), QA still appends and runs the check.
func TestFreshAutomationSkipsOutputCheck(t *testing.T) {
	parallel(t)
	withCheck := strings.Replace(stepsYML, "    memory: 100\n", "    memory: 100\n    check-outputs: [entity-diagram]\n", 1)
	const check = "check entity-diagram"

	t.Run("fresh skips regeneration and check", func(t *testing.T) {
		f := newFixture(t)
		f.s.AutomationSteps = func(string) ([]dsl.PlanStep, bool) {
			return []dsl.PlanStep{{Name: "run entity-diagram", Script: "echo regenerating the diagram\n", MemoryMB: 4000}}, true
		}
		f.repo.Commit("main", ".config/qits/release-steps.yml", withCheck)
		f.repo.Commit("main", "docs/database/a.md", "a\n")
		r, sha := f.prepared()
		if _, err := f.q.InsertAutomation(f.ctx, store.InsertAutomationParams{
			ID: "entity-diagram-" + sha[:8], RequestID: r.ID, Sha: sha, Kind: "entity-diagram",
			State: automations.Fresh, Trigger: "FOLD", CreatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		f.through(r.ID, buildChecks...)
		build := f.started(r.ID, "build")
		if strings.Contains(build.Env["QITS_RELEASE_STEP"], "regenerating the diagram") || build.MemoryMB == 4000 {
			t.Fatalf("expected build step to skip fresh output check, got memory=%d script=%s", build.MemoryMB, build.Env["QITS_RELEASE_STEP"])
		}
		f.built(r.ID)
		f.until("check entity-diagram skipped", func() bool {
			return f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), check).State.String() == apigen.ReleaseStepStateSkipped.String()
		})
		st := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), check)
		if st.LeaseID != nil || !strings.Contains(detail(st.Detail), "already fresh") {
			t.Fatalf("unexpected skipped check step: %+v", st)
		}
		f.through(r.ID, dsl.ReportsStep)
		if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictGreen {
			t.Fatalf("expected GREEN verdict, got %+v", v)
		}
	})

	for _, state := range []string{automations.Deferred, automations.Failed} {
		t.Run(strings.ToLower(state)+" still runs check", func(t *testing.T) {
			f := newFixture(t)
			f.s.AutomationSteps = func(string) ([]dsl.PlanStep, bool) {
				return []dsl.PlanStep{{Name: "run entity-diagram", Script: "echo regenerating the diagram\n", MemoryMB: 4000}}, true
			}
			f.repo.Commit("main", ".config/qits/release-steps.yml", withCheck)
			f.repo.Commit("main", "docs/database/a.md", "a\n")
			r, sha := f.prepared()
			if _, err := f.q.InsertAutomation(f.ctx, store.InsertAutomationParams{
				ID: "entity-diagram-" + sha[:8], RequestID: r.ID, Sha: sha, Kind: "entity-diagram",
				State: state, Trigger: "FOLD", CreatedAt: time.Now(),
			}); err != nil {
				t.Fatal(err)
			}
			f.through(r.ID, buildChecks...)
			build := f.started(r.ID, "build")
			if !strings.Contains(build.Env["QITS_RELEASE_STEP"], "regenerating the diagram") || build.MemoryMB != 4000 {
				t.Fatalf("expected build step to run output check for %s, got memory=%d script=%s", state, build.MemoryMB, build.Env["QITS_RELEASE_STEP"])
			}
			f.built(r.ID)
			lease := f.started(r.ID, check)
			if lease.Env[automations.EnvCheckKind] != "entity-diagram" {
				t.Fatalf("expected check entity-diagram lease for %s, got %+v", state, lease)
			}
		})
	}
}

// The pact parity check of a repository that declares a mirror is told
// its counterpart, read here at the counterpart's newest release; a
// githost that cannot be read keeps it waiting. Without a mirror it is
// told nothing more than any step.
func TestThePactParityCheckIsToldItsCounterpart(t *testing.T) {
	parallel(t)
	t.Run("without mirror", func(t *testing.T) {
		f := newFixture(t)
		r, _ := f.prepared()
		f.through(r.ID, buildChecks[0])
		if _, ok := f.started(r.ID, "check pact parity").Env[parity.EnvCounterpart]; ok {
			t.Fatal("a counterpart without a mirror")
		}
	})

	t.Run("with mirror", func(t *testing.T) {
		f := newFixture(t)
		mirror := "artifacts: []\ncontracts:\n  pacts:\n    qits-ci-service: { packages: [maven] }\n  mirror: { repository: qits-x, framework: pact-go }\n"
		f.repo.Commit("main", ".config/qits/release.yml", mirror)
		f.repo.Commit("main", "pacts/qits-x_qits-ci-service.json", string(`{"provider":{"name":"qits-ci-service"},"interactions":[]}`))
		f.repo.Tag("2026.101.1")
		r, _ := f.prepared()
		f.gh.setDown(true)
		f.through(r.ID, buildChecks[0])
		s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check pact parity")
		if s.LeaseID != nil || !strings.Contains(detail(s.Detail), "Waiting for the githost") {
			t.Fatalf("%+v", s)
		}
		f.gh.setDown(false)
		f.pass()
		env := f.started(r.ID, "check pact parity").Env
		side, err := parity.Decode(env[parity.EnvCounterpart])
		if err != nil || side.Repository != "qits-x" || side.At != "release 2026.101.1" || side.Unavailable != "" || len(side.Failures) != 0 {
			t.Fatalf("%+v %v", side, err)
		}
		if _, ok := env["QITS_TOKEN"]; ok || !strings.Contains(env["QITS_RELEASE_STEP"], "exec qits-release-service check-pact-parity") {
			t.Fatal("not the tool step")
		}
	})
}

// A pact provider's fold fetches the deployed pacts in its dependencies
// phase, with a token of the step's own that is deleted when the lease
// ends; an automation's worktree does not fetch them and mints no token for it.
// The build steps after it get none.
func TestTheDeployedPactsFetchHasATokenOfItsOwn(t *testing.T) {
	f := newFixture(t)
	f.repo.Commit("main", ".config/qits/release.yml", "archetype: go-service\nartifacts: []\n"+
		"contracts:\n  provider: qits-x-goservice\n  former-providers: [qits-x-service, qits-y-service]\n")
	f.repo.Commit("main", ".config/qits/release-steps.yml", "memory: { build/build and test: 6000 }\n")
	r, _ := f.folded()
	f.pass()
	f.automate(r.ID, "openapi", "")
	f.pass()
	f.through(r.ID, "checkout", "check lockfile origins", "check migration versions", "check go module origins")
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), dsl.DeployedPactsStep)
	l := f.started(r.ID, dsl.DeployedPactsStep)
	if l.Env["QITS_TOKEN"] != gitserver.Token || l.MemoryMB != 0 || !strings.Contains(l.Env["QITS_RELEASE_STEP"], "deployed consumers' pacts") {
		t.Fatalf("%+v", l)
	}
	// contracts.provider and contracts.former-providers name the pacts it fetches.
	if l.Env["QITS_PACT_PROVIDER"] != "qits-x-goservice" || l.Env["QITS_PACT_FORMER_PROVIDERS"] != "qits-x-service qits-y-service" {
		t.Fatalf("provider %q, former %q", l.Env["QITS_PACT_PROVIDER"], l.Env["QITS_PACT_FORMER_PROVIDERS"])
	}
	// The automation's checkout, let go once the fold's checkout phase ended,
	// may have asked for its token since; the pacts fetch asked for one.
	if !slices.ContainsFunc(f.creds.asked, func(a map[string]any) bool {
		// A registry read: ci-run, not repo-read, whose one role is git read.
		return a["kind"] == checkout.CredentialKind && a["bound"] == false && a["contextId"] == "rel-qx-rr-1-step-"+itoa(s.ID)+"-1"
	}) {
		t.Fatalf("%+v", f.creds.asked)
	}
	id := f.run(s).CredentialID
	f.fetchedPacts(r.ID, noPacts, 0)
	if id == nil || !slices.Contains(f.creds.deleted, *id) {
		t.Fatalf("the token %v was not deleted when the lease ended: %v", id, f.creds.deleted)
	}
	for _, st := range f.steps(r.ID) {
		if st.Step == dsl.DeployedPactsStep && st.WorktreeID != s.WorktreeID {
			t.Fatalf("an automation fetches the deployed pacts: %+v", st)
		}
	}
	for _, l := range f.sys.leaseList() {
		if _, ok := l.Env["QITS_TOKEN"]; ok && !strings.Contains(l.Env["QITS_RELEASE_STEP"], "prologue: checkout/checkout ---") &&
			!strings.Contains(l.Env["QITS_RELEASE_STEP"], "prologue: dependencies/"+dsl.DeployedPactsStep+" ---") {
			t.Fatalf("another step got a token:\n%s", l.Env["QITS_RELEASE_STEP"])
		}
	}
}

// A build step is told whether the platform once had a deployed pact for its
// repository (qits-4846): from the build that first saw one on, also when
// that build or its fetch failed, and never because of a release alone. A
// platform step is told nothing.
func TestABuildStepIsToldWhetherThereWasEverADeployedPact(t *testing.T) {
	const onePact = deployedpacts.CountPrefix + "1\n"
	f := newFixture(t)
	f.repo.Commit("main", ".config/qits/release.yml", "archetype: go-service\nartifacts: []\ncontracts:\n  provider: qits-x-goservice\n")
	f.repo.Commit("main", ".config/qits/release-steps.yml", "memory: {}\n")
	fetching := func() string {
		t.Helper()
		f.open(requests.Finalized)
		r, _ := f.folded()
		f.pass()
		f.pass()
		f.through(r.ID, "checkout", "check lockfile origins", "check migration versions", "check go module origins")
		return r.ID
	}
	told := func(id string) string {
		t.Helper()
		f.drive(id, "build/build and test")
		if got, ok := f.started(id, dsl.DeployedPactsStep).Env[dsl.HadDeployedPactsEnv]; ok {
			t.Errorf("a platform step is told %q", got)
		}
		return f.started(id, "build and test").Env[dsl.HadDeployedPactsEnv]
	}
	id := fetching()
	f.fetchedPacts(id, noPacts, 0)
	if got := told(id); got != "false" {
		t.Fatalf("no pact yet: %q", got)
	}
	// A list that came though the fetch failed counts; one that did not, or a
	// line that is not the step's own, does not.
	f.fetchedPacts(fetching(), "could not list them\n", 1)
	id = fetching()
	lease := f.leaseOf(f.step(id, apigen.ReleaseWorktreeKindFold.String(), dsl.DeployedPactsStep))
	f.sys.mu.Lock()
	f.sys.logs[lease] = onePact + f.sys.bind(lease, noPacts)
	f.sys.mu.Unlock()
	f.exit(id, apigen.ReleaseWorktreeKindFold.String(), dsl.DeployedPactsStep, 0, false)
	if got := told(id); got != "false" {
		t.Fatalf("no pact yet, a forged line: %q", got)
	}
	id = fetching()
	f.fetchedPacts(id, onePact, 1)
	if s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), dsl.DeployedPactsStep); s.State.String() != apigen.ReleaseStepStateFailed.String() {
		t.Fatalf("%+v", s)
	}
	id = fetching()
	f.fetchedPacts(id, noPacts, 0)
	if got := told(id); got != "true" {
		t.Fatalf("after a failed fetch of one pact: %q", got)
	}

	// The build that first sees a pact is told so itself.
	f.sqlExec("delete from release_deployed_pacts")
	id = fetching()
	f.fetchedPacts(id, onePact, 0)
	if got := told(id); got != "true" {
		t.Fatalf("the build that saw it: %q", got)
	}
}

// A fetch that passed without saying how many pacts there are runs again: it
// is never taken for an empty list (qits-4846).
func TestAFetchThatDoesNotSayWhatItFetchedRunsAgain(t *testing.T) {
	f := newFixture(t)
	f.repo.Commit("main", ".config/qits/release.yml", "archetype: go-service\nartifacts: []\n")
	f.repo.Commit("main", ".config/qits/release-steps.yml", "memory: {}\n")
	r, _ := f.folded()
	f.pass()
	f.pass()
	f.through(r.ID, "checkout", "check lockfile origins", "check migration versions", "check go module origins")
	f.fetchedPacts(r.ID, "fetched\n", 0)
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), dsl.DeployedPactsStep)
	if s.State.String() == apigen.ReleaseStepStateSucceeded.String() || s.Attempt != 2 {
		t.Fatalf("%+v", s)
	}
	f.pass()
	f.fetchedPacts(r.ID, noPacts, 0)
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), dsl.DeployedPactsStep); s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("%+v", s)
	}
}

// hostClaims is a HostClaims that answers problems, or fails with err; it
// records what it was asked.
type hostClaims struct {
	problems []string
	// project are the problems of a check that names a project; nil: problems.
	project []string
	err     error
	asked   []string
}

func (h *hostClaims) CheckHostClaims(_ context.Context, repository, project, declaration string) ([]string, error) {
	h.asked = append(h.asked, repository+" of "+project+"\n"+declaration)
	if project != "" && h.project != nil {
		return slices.Clone(h.project), h.err
	}
	return slices.Clone(h.problems), h.err
}

// The project lets a host pass that another project holds, and never refuses
// a release by itself (qits-4995).
func TestTheProjectOnlyEverLetsAHostPass(t *testing.T) {
	parallel(t)
	const (
		clash   = "the dev host `landing` is claimed by both acme-site and qits-landing"
		other   = "the dev host `landing` is claimed by both acme-old and acme-site"
		unknown = "the project of this deployment cannot be determined: no project acme is known"
	)
	for name, c := range map[string]struct {
		project, without, want []string
		asks                   int
	}{
		"another project's host":               {[]string{}, []string{clash}, nil, 1},
		"its own project's host":               {[]string{other}, []string{other, clash}, []string{other}, 2},
		"an unknown project, a free host":      {[]string{unknown}, nil, nil, 2},
		"an unknown project, a host in use":    {[]string{unknown}, []string{clash}, []string{clash}, 2},
		"a deployer that knows no project":     {nil, []string{clash}, []string{clash}, 2},
		"a deployer that knows none, no clash": {nil, nil, nil, 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			hc := &hostClaims{project: c.project, problems: c.without}
			f.s.HostClaims = hc
			f.repo.Commit("main", ".config/qits/deployments.yml", "host: landing\n")
			r, _ := f.prepared()
			if len(hc.asked) != c.asks || strings.HasPrefix(hc.asked[0], "qits-x of \n") {
				t.Fatalf("asked %q", hc.asked)
			}
			if c.want == nil {
				f.started(r.ID, buildChecks[0])
				return
			}
			s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), buildChecks[0])
			if s.State.String() != apigen.ReleaseStepStateFailed.String() || !strings.HasSuffix(detail(s.Detail), "would be refused at deploy: "+strings.Join(c.want, "; ")) {
				t.Fatalf("%+v", s)
			}
		})
	}
}

// The consistency check of a fold whose deployments.yml claims a host
// another application holds fails before the build, in the deploy's words
// (qits-4001); one whose host is free starts as before. A fold with no
// deployments.yml is not asked about, and qits-deployments not answering
// keeps the step waiting rather than passing it.
func TestTheHostCheckRefusesAHostAnotherApplicationHolds(t *testing.T) {
	parallel(t)
	const declaration = "host: x\n"
	refusal := "the dev host `x` is claimed by both qits-x and qits-x-goservice"

	t.Run("no deployments.yml", func(t *testing.T) {
		f := newFixture(t)
		hc := &hostClaims{}
		f.s.HostClaims = hc
		r, _ := f.prepared()
		f.started(r.ID, buildChecks[0])
		if len(hc.asked) != 0 {
			t.Fatalf("a fold with no deployments.yml was checked: %q", hc.asked)
		}
	})

	t.Run("claimed host refused", func(t *testing.T) {
		f := newFixture(t)
		hc := &hostClaims{problems: []string{refusal}}
		f.s.HostClaims = hc
		f.repo.Commit("main", ".config/qits/deployments.yml", declaration)
		r, sha := f.prepared()
		s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), buildChecks[0])
		if s.State.String() != apigen.ReleaseStepStateFailed.String() || s.LeaseID != nil ||
			!strings.Contains(detail(s.Detail), ".config/qits/deployments.yml would be refused at deploy: "+refusal) {
			t.Fatalf("%+v", s)
		}
		if len(hc.asked) == 0 || !strings.HasPrefix(hc.asked[0], "qits-x of ") || !strings.HasSuffix(hc.asked[0], "\n"+declaration) {
			t.Fatalf("asked %q", hc.asked)
		}
		if b := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build"); b.State.String() != apigen.ReleaseStepStateSkipped.String() || b.LeaseID != nil {
			t.Fatalf("%+v", b)
		}
		if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictRed || *v.Reason != checkout.FailStep {
			t.Fatalf("%+v", v)
		}
	})

	t.Run("deployments unavailable", func(t *testing.T) {
		f := newFixture(t)
		hc := &hostClaims{err: errors.New("deployments answered 503")}
		f.s.HostClaims = hc
		f.repo.Commit("main", ".config/qits/deployments.yml", declaration)
		r, _ := f.prepared()
		s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), buildChecks[0])
		if s.State.String() == apigen.ReleaseStepStateFailed.String() || s.State.String() == apigen.ReleaseStepStateSucceeded.String() || s.LeaseID != nil ||
			!strings.Contains(detail(s.Detail), "Waiting for the host check") {
			t.Fatalf("%+v", s)
		}
		hc.err = nil
		f.pass()
		f.started(r.ID, buildChecks[0])
	})
}

// qits-5801: a declared artifact whose file no step of the release makes fails
// the build's first step before it runs, and nothing after it runs. While the
// githost does not answer, the step waits and says for what.
func TestTheBuildRefusesAReleaseThatWouldMissAFile(t *testing.T) {
	parallel(t)
	const npm = "artifacts:\n  - { type: npm, name: \"@qits/x\", path: dist/x, sbom: sbom.json }\n"
	t.Run("missing file fails", func(t *testing.T) {
		f := newFixture(t)
		f.s.Releases = tagReads{gitGithost: f.gh}
		f.repo.Commit("main", ".config/qits/release.yml", npm)
		r, sha := f.prepared()
		s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), buildChecks[0])
		if s.State.String() != apigen.ReleaseStepStateFailed.String() || s.LeaseID != nil ||
			!strings.Contains(detail(s.Detail), "release.yml's npm artifact @qits/x needs dist/x/qits-x-<version>.tgz") || !strings.Contains(detail(s.Detail), "sbom.json") {
			t.Fatalf("%+v", s)
		}
		if b := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build"); b.State.String() != apigen.ReleaseStepStateSkipped.String() || b.LeaseID != nil {
			t.Fatalf("%+v", b)
		}
		if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictRed || *v.Reason != checkout.FailStep {
			t.Fatalf("%+v", v)
		}
	})

	t.Run("githost unavailable waits", func(t *testing.T) {
		f := newFixture(t)
		f.s.Releases = tagReads{gitGithost: f.gh, treeErr: errors.New("githost answered 503")}
		r, _ := f.prepared()
		s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), buildChecks[0])
		if s.State.String() != apigen.ReleaseStepStateQueued.String() || s.LeaseID != nil ||
			!strings.Contains(detail(s.Detail), "Waiting to read whether the release would have every file") || !strings.Contains(detail(s.Detail), "githost answered 503") {
			t.Fatalf("%+v", s)
		}
		f.s.Releases = tagReads{gitGithost: f.gh}
		f.pass()
		f.started(r.ID, buildChecks[0])
	})
}

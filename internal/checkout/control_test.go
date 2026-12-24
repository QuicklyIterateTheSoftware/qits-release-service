package checkout_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// A person cancels a running build step (qits-3953): its lease ends, it
// fails as CANCELLED with who and why, the rest of the build is skipped and
// the verdict turns red; a QA rerun builds again. A step that ended, one
// of another request and one whose command cannot be stopped are refused.
func TestCancelAStep(t *testing.T) {
	f := newFixture(t)
	r, sha := f.building()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	if s.LeaseID == nil {
		t.Fatalf("the build holds no lease: %+v", s)
	}
	other := f.open(requests.Pending)
	if _, err := f.s.Cancel(f.ctx, other.ID, s.ID, "ann", ""); !errors.Is(err, checkout.ErrNoStep) {
		t.Fatalf("another request's step: %v", err)
	}
	f.sys.endErr = errors.New("qits-system: 503")
	if _, err := f.s.Cancel(f.ctx, r.ID, s.ID, "ann", ""); !errors.Is(err, checkout.ErrNotStopped) {
		t.Fatalf("a lease that does not end: %v", err)
	}
	if run := f.run(s); run.State == apigen.ReleaseStepStateFailed.String() {
		t.Fatalf("marked though its command may still run: %+v", run)
	}
	f.sys.endErr = nil
	f.sys.mu.Lock()
	f.sys.logs[*s.LeaseID] = "compiling\nAuthorization: Bearer qits_tok_secret123\nstill compiling\n"
	f.sys.mu.Unlock()

	run, err := f.s.Cancel(f.ctx, r.ID, s.ID, "ann", "it blocks a hotfix")
	if err != nil {
		t.Fatal(err)
	}
	if run.State != apigen.ReleaseStepStateFailed.String() || text(run.Failure) != checkout.FailCancelled || text(run.Detail) != "Cancelled by ann: it blocks a hotfix." {
		t.Fatalf("cancelled step %+v", run)
	}
	f.sys.mu.Lock()
	reason := f.sys.ended[*s.LeaseID]
	f.sys.mu.Unlock()
	if reason != "cancelled by ann" {
		t.Errorf("its lease ended for %q", reason)
	}
	// qits-4008: what it printed until the cancel is kept, as any ended
	// step's log is, redacted.
	if kept, err := f.q.GetStepLog(f.ctx, s.ID); err != nil || kept.Cut ||
		!strings.Contains(kept.Text, "compiling\n") || !strings.Contains(kept.Text, "still compiling") || strings.Contains(kept.Text, "qits_tok_secret") {
		t.Fatalf("a cancelled step's log: %+v %v", kept, err)
	}
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); w.State.String() != checkout.Failed {
		t.Errorf("its worktree %+v", w)
	}
	f.pass()
	if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictRed || text(v.Reason) != checkout.FailCancelled {
		t.Fatalf("verdict %+v", v)
	}
	if _, err := f.s.Cancel(f.ctx, r.ID, s.ID, "ann", ""); !errors.Is(err, checkout.ErrNotCancellable) || !strings.Contains(err.Error(), "ended already") {
		t.Fatalf("a cancelled step again: %v", err)
	}
	if err := f.s.Rerun(f.ctx, r.ID); err != nil {
		t.Fatalf("a QA rerun after a cancel: %v", err)
	}
}

// A step's event names its request's project, repository and qualified
// id, and the step's memory, so a project's views follow it, and its
// pipeline and job (qits-4251).
func TestAStepsEventNamesItsProject(t *testing.T) {
	f := newFixture(t)
	f.s.TargetNames = func(context.Context) map[string]string { return map[string]string{"target-1": "workstation"} }
	r, _ := f.building()
	jobs := map[int64]int64{}
	for _, p := range f.pipelines(r.ID) {
		for _, j := range p.Jobs {
			jobs[j.ID] = p.ID
		}
	}
	f.bus.mu.Lock()
	defer f.bus.mu.Unlock()
	var seen, named bool
	var checkouts int
	for _, e := range f.bus.events {
		if c, ok := e.Payload.(events.CheckoutChanged); ok {
			checkouts++
			if c.ReleaseRequestID != r.ID || c.ReleaseRequestQualifiedID != r.QualifiedID {
				t.Fatalf("checkout event %+v of %s", c, r.QualifiedID)
			}
		}
		if !strings.HasSuffix(e.Name, events.NameStepChanged) {
			continue
		}
		raw, _ := json.Marshal(e.Payload)
		var p events.StepChanged
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		if p.ReleaseRequestID != r.ID {
			continue
		}
		seen = true
		if p.ProjectID != r.ProjectID || p.RepoID != r.RepoID || p.ReleaseRequestQualifiedID != r.QualifiedID ||
			p.ProjectSlug != *r.ProjectSlug || p.RepoName != *r.RepoName {
			t.Fatalf("event %+v of %+v", p, r)
		}
		if (p.TargetID != nil) != (p.TargetName == "workstation") {
			t.Fatalf("event %s names its target wrongly", raw)
		}
		named = named || p.TargetName != ""
		if p.JobID == nil || p.PipelineID == nil || jobs[*p.JobID] != *p.PipelineID {
			t.Fatalf("event %+v names no pipeline and job of %v", p, jobs)
		}
		raw, _ = json.Marshal(e.Payload)
		if !strings.Contains(string(raw), `"pipelineId":`) || !strings.Contains(string(raw), `"jobId":`) {
			t.Fatalf("event %s", raw)
		}
	}
	if !seen || !named || checkouts == 0 {
		t.Fatalf("step events %v, with a target %v, checkout events %d", seen, named, checkouts)
	}
}

// A source's pipeline runs again once it ended; one that runs, and a fold,
// are refused.
func TestRerunASource(t *testing.T) {
	f := newFixture(t)
	f.repo.Commit("ticket/qits-1", "a.go", "1\n")
	r := f.open(requests.Pending, "ticket/qits-1")
	f.fold(r, requests.Folded, nil)
	f.pass()
	f.pass()
	src, err := f.q.GetWorktree(f.ctx, f.worktree(r.ID, apigen.ReleaseWorktreeKindSource.String()).ID)
	if err != nil {
		t.Fatal(err)
	}
	if src.State == checkout.Ready || src.State == checkout.Failed {
		t.Fatalf("the source's pipeline ended at once: %+v", src)
	}
	if err := f.s.RerunSource(f.ctx, src); !errors.Is(err, checkout.ErrNotRerunnableStep) {
		t.Fatalf("a running source: %v", err)
	}
	fold, err := f.q.GetWorktree(f.ctx, f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()).ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.RerunSource(f.ctx, fold); !errors.Is(err, checkout.ErrNotRerunnableStep) {
		t.Fatalf("a fold: %v", err)
	}
	f.foldCheckedOut(r.ID)
	for _, name := range []string{"checkout", "check lockfile origins", "check migration versions", "check go module origins", "fetch"} {
		f.exit(r.ID, apigen.ReleaseWorktreeKindSource.String(), name, 0, false)
	}
	f.pass()
	src, _ = f.q.GetWorktree(f.ctx, src.ID)
	if src.State != checkout.Ready {
		t.Fatalf("the source's pipeline did not end: %s", f.describe())
	}
	if err := f.s.RerunSource(f.ctx, src); err != nil {
		t.Fatal(err)
	}
	moved, _ := f.q.GetWorktree(f.ctx, src.ID)
	if moved.Generation != src.Generation+1 || text(moved.WantedSha) != text(src.WantedSha) {
		t.Fatalf("moved %+v from %+v", moved, src)
	}
}

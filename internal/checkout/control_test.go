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
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 1, false)
	jobs := map[int64]int64{}
	for _, p := range f.pipelines(r.ID) {
		for _, j := range p.Jobs {
			jobs[j.ID] = p.ID
		}
	}
	f.bus.mu.Lock()
	defer f.bus.mu.Unlock()
	var seen, named bool
	for _, e := range f.bus.events {
		if !strings.HasSuffix(e.Name, events.NameStepChanged) {
			continue
		}
		raw, _ := json.Marshal(e.Payload)
		var p events.StepChanged
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		seen = true
		if p.ReleaseRequestID != "" || p.ProjectID != "" || p.RepoID != r.RepoID || p.ReleaseRequestQualifiedID != r.QualifiedID ||
			p.ProjectSlug != *r.ProjectSlug || p.RepoName != *r.RepoName {
			t.Fatalf("event %+v of %+v", p, r)
		}
		if p.TargetID != "" {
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
	if !seen || !named {
		t.Fatalf("step events %v, with a target %v", seen, named)
	}
}

// Where a step's event knows no readable id of a thing, it has the technical one
// (qits-4928): the web app then reads again instead of missing it.
func TestAStepsEventFallsBackToTheIDs(t *testing.T) {
	f := newFixture(t)
	target := "a-target-not-read-yet"
	r, _ := f.building()
	run := f.run(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build"))
	run.TargetID = &target
	if e := checkout.StepEvent(f.s, f.ctx, run); e.TargetID != target || e.TargetName != "" || e.ReleaseRequestID != "" {
		t.Fatalf("with a target of no known name: %+v", e)
	}
	run.RequestID = "gone"
	if e := checkout.StepEvent(f.s, f.ctx, run); e.ReleaseRequestID != "gone" || e.ReleaseRequestQualifiedID != "" {
		t.Fatalf("of a request that cannot be read: %+v", e)
	}
	if _, err := f.s.DB.Exec(f.ctx, "update release_request set project_slug = null, repo_name = null where id = $1", r.ID); err != nil {
		t.Fatal(err)
	}
	run.RequestID = r.ID
	if e := checkout.StepEvent(f.s, f.ctx, run); e.ProjectID != r.ProjectID || e.ProjectSlug != "" || e.RepoID != r.RepoID || e.RepoName != "" {
		t.Fatalf("without slug and name: %+v", e)
	}
}

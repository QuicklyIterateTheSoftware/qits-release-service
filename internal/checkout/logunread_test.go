package checkout_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// targetGone is qits-system's answer to a log read while the lease's
// runner is disconnected (qword-rr-12, step run 49930).
var targetGone = system.Refusal("read the step log", http.StatusConflict, "TARGET_UNAVAILABLE")

// releaseAtPublish runs a go release's worktree up to its publish step,
// leased; the stage step recorded what it wrote.
func releaseAtPublish(f *fixture) (store.ReleaseRequest, store.ReleaseRelease) {
	return releaseAt(f, dsl.PublishArtifactsStep)
}

// releaseAt runs a go release's worktree up to its step at, leased.
func releaseAt(f *fixture, at string) (store.ReleaseRequest, store.ReleaseRelease) {
	f.t.Helper()
	return releaseOf(f, at, func(r store.ReleaseRequest) string { return goFold(f, r) })
}

// releaseOf is releaseAt for the release of the fold that fold commits.
func releaseOf(f *fixture, at string, fold func(store.ReleaseRequest) string) (store.ReleaseRequest, store.ReleaseRelease) {
	f.t.Helper()
	f.s.Releases = tagReads{gitGithost: f.gh}
	r := f.open(requests.Pending)
	rel := f.released(r, fold(r), true)
	publishing := func() requests.PublishOutcome {
		f.t.Helper()
		out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
		if err != nil || out.State != requests.PhasePending {
			f.t.Fatalf("%+v %v", out, err)
		}
		f.pass()
		return out
	}
	next := func() string {
		w := f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String())
		for _, s := range f.steps(r.ID) {
			if s.WorktreeID == w.ID && s.LeaseID != nil && s.FinishedAt == nil {
				return s.Step
			}
		}
		return ""
	}
	for range 40 {
		publishing()
		name := next()
		if name == at {
			break
		}
		if name == "" {
			continue
		}
		s := f.step(r.ID, apigen.ReleaseWorktreeKindRelease.String(), name)
		if name == dsl.StageArtifactsStep {
			lease := f.leaseOf(s)
			f.sys.mu.Lock()
			f.sys.logs[lease] = f.sys.bind(lease, "qits-release-staged: {\"files\":{}}\n")
			f.sys.mu.Unlock()
		}
		f.exit(r.ID, apigen.ReleaseWorktreeKindRelease.String(), name, 0, false)
		if s = f.step(r.ID, apigen.ReleaseWorktreeKindRelease.String(), name); s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
			f.t.Fatalf("%s: %+v %s", name, s, f.describe())
		}
	}
	f.leaseOf(f.step(r.ID, apigen.ReleaseWorktreeKindRelease.String(), at))
	return r, rel
}

// A publish step that exited 0 while its runner was disconnected is read
// again until its log comes back, past the patience a failed step gets,
// and is then settled from its log (qits-3937).
func TestAnExitedPublishStepWaitsForItsLog(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	r, rel := releaseAtPublish(f)
	s := f.step(r.ID, apigen.ReleaseWorktreeKindRelease.String(), dsl.PublishArtifactsStep)
	lease := f.leaseOf(s)
	f.sys.mu.Lock()
	f.sys.logs[lease] = f.sys.bind(lease, "qits-release-publish: {\"artifacts\":[{\"id\":\"a1\",\"type\":\"go\",\"name\":\"qits-x\",\"version\":\""+relGo+"\",\"outcome\":\"published\"}]}\n")
	f.sys.mu.Unlock()
	f.sys.logErr = targetGone
	f.exit(r.ID, apigen.ReleaseWorktreeKindRelease.String(), dsl.PublishArtifactsStep, 0, false)
	c.add(5 * time.Minute)
	f.pass()
	s = f.step(r.ID, apigen.ReleaseWorktreeKindRelease.String(), dsl.PublishArtifactsStep)
	if s.State.String() == apigen.ReleaseStepStateSucceeded.String() || s.State.String() == apigen.ReleaseStepStateFailed.String() || f.sys.endCount(lease) != 0 ||
		!strings.Contains(detail(s.Detail), "its log is read again") {
		t.Fatalf("settled within the patience: %+v %s", s, detail(s.Detail))
	}
	f.sys.logErr = nil
	f.pass()
	s = f.step(r.ID, apigen.ReleaseWorktreeKindRelease.String(), dsl.PublishArtifactsStep)
	if s.State.String() != apigen.ReleaseStepStateSucceeded.String() || detail(s.Detail) != "" || f.sys.endCount(lease) != 1 {
		t.Fatalf("%+v %s", s, detail(s.Detail))
	}
	out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
	if err != nil || out.State != requests.PhasePassed || !strings.Contains(out.Detail, "go qits-x "+relGo+": published") {
		t.Fatalf("%+v %v", out, err)
	}
}

// A step that exited non-zero with its log unreadable still fails.
func TestAFailedStepWithItsLogUnreadStillFails(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	r, _ := releaseAtPublish(f)
	f.sys.logErr = targetGone
	f.exit(r.ID, apigen.ReleaseWorktreeKindRelease.String(), dsl.PublishArtifactsStep, 3, false)
	c.add(3 * time.Minute)
	f.pass()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindRelease.String(), dsl.PublishArtifactsStep)
	if s.State.String() != apigen.ReleaseStepStateFailed.String() || !strings.Contains(detail(s.Detail), "it exited with 3") ||
		!strings.Contains(detail(s.Detail), "its log cannot be read here") {
		t.Fatalf("%+v %s", s, detail(s.Detail))
	}
}

// A stage step that exited 0 with its log unread left no record for the
// publish step to hold its files to: it stages again rather than fail.
func TestAnExitedStageStepWhoseLogNeverComesStagesAgain(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	r, _ := releaseAt(f, dsl.StageArtifactsStep)
	f.sys.logErr = targetGone
	f.exit(r.ID, apigen.ReleaseWorktreeKindRelease.String(), dsl.StageArtifactsStep, 0, false)
	c.add(11 * time.Minute)
	f.pass()
	s := f.run(f.step(r.ID, apigen.ReleaseWorktreeKindRelease.String(), dsl.StageArtifactsStep))
	if s.State == apigen.ReleaseStepStateFailed.String() || s.Attempt != 2 || !strings.Contains(text(s.Detail), "what it staged is unknown") {
		t.Fatalf("%+v %s", s, text(s.Detail))
	}
}

// A report step that exited 0 with its log unread succeeded, with the
// note; nothing is sent.
func TestAnExitedReportStepWhoseLogNeverComesSucceeds(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	r, sha := f.building()
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 0, false)
	f.sys.logErr = targetGone
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), dsl.ReportsStep, 0, false)
	c.add(11 * time.Minute)
	f.pass()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), dsl.ReportsStep)
	if s.State.String() != apigen.ReleaseStepStateSucceeded.String() || !strings.HasPrefix(detail(s.Detail), checkout.LogUnreadNote) ||
		!strings.HasSuffix(detail(s.Detail), "; no report stored: its log is unread") {
		t.Fatalf("%+v %s", s, detail(s.Detail))
	}
	if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictGreen {
		t.Fatalf("%+v", v)
	}
}

// A failed step whose log is gone stores a step log that says which
// command and what the read answered, never an empty one (qits-3969: three
// automation publish steps on ws-proof stored none, and why they failed was
// learned only from the binary).
func TestAFailedStepWhoseLogIsGoneStoresWhy(t *testing.T) {
	f := newFixture(t)
	r, _ := f.building()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	f.sys.logErr = fmt.Errorf("%w: command %s in lease c1: the step daemon of c1 holds no log of it", system.ErrNoLog, *s.LeaseID)
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 2, false)
	run := f.run(s)
	tail := text(run.LogTail)
	if run.State != apigen.ReleaseStepStateFailed.String() || !strings.HasPrefix(tail, checkout.UnreadLogPrefix) ||
		!strings.Contains(tail, *s.LeaseID) || !strings.Contains(tail, "holds no log of it") {
		t.Fatalf("%+v %q", run, tail)
	}
	p, err := f.s.StepLog(f.ctx, r.ID, s.ID, "")
	if err != nil || p.Source.String() != "STORED" || p.Text != tail {
		t.Fatalf("%+v %v", p, err)
	}
}

// qits-5044 (qplam-rr-127, step 272392): the preparer's container was
// replaced after an automation's publish step ended and before its log was
// read. The step runs again, a bounded number of times, and the branch stands
// at the commit the last run names. A log that was read and holds no summary
// is no reason to run it again.
func TestAnAutomationsPublishStepWhoseLogIsGoneRunsAgain(t *testing.T) {
	parallel(t)
	gone := fmt.Errorf("%w: the step daemon of c1 holds no log of it", system.ErrNoLog)
	for _, c := range []struct {
		name     string
		lost     int // how many of its runs lose their log
		silent   bool
		attempts int32
		failure  string
	}{
		{"once", 1, false, 2, ""},
		{"always", 100, false, checkout.DefaultMaxAttempts, "what it published is unknown"},
		{"read", 0, true, 1, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.sys.run = true
			f.s.Automations = rules{}
			gitserver.Git(t, f.repo.Bare(), "config", "http.receivepack", "true")
			lost := map[string]bool{}
			f.sys.readLog = func(id, log string) (string, error) {
				isPublish := strings.Contains(log, automations.SummaryPrefix)
				switch {
				case isPublish && c.silent:
					return "nothing\n", nil
				case isPublish && (lost[id] || len(lost) < c.lost):
					lost[id] = true
					return "", gone
				}
				return log, nil
			}
			r := f.open(requests.Pending)
			f.fold(r, requests.Folded, nil)
			o := f.automation(r, "dependency-bump", "mkdir -p docs\necho '{}' > docs/entities.json\n")
			s := f.run(f.step(r.ID, apigen.ReleaseWorktreeKindAutomation.String(), "publish dependency-bump"))
			if s.Attempt != c.attempts {
				t.Fatalf("%d attempts: %s\n%s", s.Attempt, text(s.Detail), f.describe())
			}
			switch {
			case c.failure != "":
				if s.State != apigen.ReleaseStepStateFailed.String() || !strings.Contains(text(s.Detail), c.failure) || o.Failure == nil {
					t.Fatalf("%s %s %+v", s.State, text(s.Detail), o)
				}
			case c.silent:
				if s.State != apigen.ReleaseStepStateSucceeded.String() || o.Failure != nil || o.Summary != nil {
					t.Fatalf("%s %+v", s.State, o)
				}
			case o.Failure != nil || o.Summary == nil || o.Summary.Commit == nil ||
				f.repo.Head(requests.AutomationBranch(r, "dependency-bump")) != *o.Summary.Commit:
				t.Fatalf("%+v %+v", o.Failure, o.Summary)
			}
		})
	}
}

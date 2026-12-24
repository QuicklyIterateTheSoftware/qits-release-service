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
	"qits.wohlben.eu/qits-release-service/internal/publish"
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
	f.s.Releases = tagReads{gitGithost: f.gh}
	r := f.open(requests.Pending)
	rel := f.released(r, goFold(f, r), true)
	publishing := func() requests.PublishOutcome {
		f.t.Helper()
		out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
		if err != nil {
			f.t.Fatal(err)
		}
		f.pass()
		return out
	}
	publishing()
	for _, name := range []string{"checkout", "check lockfile origins", "check migration versions", "check go module origins", "fetch", dsl.StageArtifactsStep} {
		publishing()
		if name == at {
			break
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
	if at == dsl.PublishArtifactsStep {
		publishing()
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

// A publish step that exited 0 and whose log never comes back succeeded:
// the run says its log could not be read, the phase passes, and a later attempt's record counts it as stored
// (qits-3936).
func TestAnExitedPublishStepWhoseLogNeverComesSucceeds(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	r, rel := releaseAtPublish(f)
	s := f.step(r.ID, apigen.ReleaseWorktreeKindRelease.String(), dsl.PublishArtifactsStep)
	lease := f.leaseOf(s)
	f.sys.logErr = targetGone
	f.exit(r.ID, apigen.ReleaseWorktreeKindRelease.String(), dsl.PublishArtifactsStep, 0, false)
	c.add(11 * time.Minute)
	f.pass()
	s = f.step(r.ID, apigen.ReleaseWorktreeKindRelease.String(), dsl.PublishArtifactsStep)
	if s.State.String() != apigen.ReleaseStepStateSucceeded.String() || s.ExitCode == nil || *s.ExitCode != 0 ||
		!strings.HasPrefix(detail(s.Detail), checkout.LogUnreadNote) || !strings.Contains(detail(s.Detail), "TARGET_UNAVAILABLE") ||
		f.sys.endCount(lease) != 1 {
		t.Fatalf("%+v %s", s, detail(s.Detail))
	}
	out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
	// The go module is if-changed: whether it was published or left
	// unchanged is unknown, so it is named and not announced.
	if err != nil || out.State != requests.PhasePassed || !strings.Contains(out.Detail, "its log could not be read") ||
		!strings.Contains(out.Detail, "go qits-x") || len(out.Published) != 0 {
		t.Fatalf("%+v %v", out, err)
	}
	w, err := f.q.GetWorktree(f.ctx, f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String()).ID)
	if err != nil {
		t.Fatal(err)
	}
	later := f.run(s)
	later.ID++
	if e, err := checkout.EarlierPublishes(f.s, f.ctx, w, later); err != nil || !e.Completed {
		t.Fatalf("%+v %v", e, err)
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

// The publish outcome of a step that exited 0 with its log unread names
// the if-changed artifacts it cannot vouch for and announces only the
// others.
func TestPublishedOfAnUnreadLog(t *testing.T) {
	f := newFixture(t)
	r, _ := releaseAtPublish(f)
	if _, err := f.s.DB.Exec(f.ctx, "update release_step_run set state = 'SUCCEEDED', detail = $1 where step = $2",
		checkout.LogUnreadNote+"gone", dsl.PublishArtifactsStep); err != nil {
		t.Fatal(err)
	}
	w, err := f.q.GetWorktree(f.ctx, f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String()).ID)
	if err != nil {
		t.Fatal(err)
	}
	m := publish.Manifest{Version: "1.2.3", GoVersion: "v1.2.3", Artifacts: []publish.Artifact{
		{ID: "a1", Type: publish.TypeMaven, Name: "g:a"},
		{ID: "a2", Type: publish.TypeNpm, Name: "@qits/x", IfChanged: true},
	}}
	state, why, published, err := checkout.PublishOutcome(f.s, f.ctx, w, m)
	if err != nil || state != requests.PhasePassed || !strings.Contains(why, "npm @qits/x") ||
		len(published) != 1 || published[0].Name != "g:a" || published[0].Version != "1.2.3" || published[0].Outcome != publish.OutcomePublished {
		t.Fatalf("%s %q %+v %v", state, why, published, err)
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
	if s.State.String() != apigen.ReleaseStepStateSucceeded.String() || !strings.HasPrefix(detail(s.Detail), checkout.LogUnreadNote) {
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
	f.sys.logErr = fmt.Errorf("%w: command %s in lease c1: EXEC_LOG_GONE", system.ErrNoLog, *s.LeaseID)
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 2, false)
	run := f.run(s)
	tail := text(run.LogTail)
	if run.State != apigen.ReleaseStepStateFailed.String() || !strings.HasPrefix(tail, checkout.UnreadLogPrefix) ||
		!strings.Contains(tail, *s.LeaseID) || !strings.Contains(tail, "EXEC_LOG_GONE") {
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
	gone := fmt.Errorf("%w: EXEC_LOG_GONE", system.ErrNoLog)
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

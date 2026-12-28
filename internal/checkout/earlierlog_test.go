package checkout_test

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// secondAttempt is a build step whose first attempt failed with log and whose
// second one has its lease.
func (f *fixture) secondAttempt(log string) (store.ReleaseRequest, checkout.StepView) {
	f.t.Helper()
	r, _ := f.building()
	f.knownTests(r, "TestA")
	f.red(r.ID, log)
	f.pass()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	if s.LeaseID == nil || s.Attempt != 2 {
		f.t.Fatalf("no second attempt: %+v", s)
	}
	return r, s
}

// lineTime is the time the fake qits-system puts before each line of a log.
var lineTime = regexp.MustCompile(`(?m)^\d{4}-\d\d-\d\dT[0-9:.]+Z `)

func untimed(log string) string { return lineTime.ReplaceAllString(log, "") }

// between is what the log of attempt 1 reads as when attempt last left none.
func between(log string, last int32) string {
	return fmt.Sprintf("qits-release: this is the log of attempt 1. No log of attempt %d, the last one, was kept.\n%s"+
		"qits-release: end of the log of attempt 1. No log of attempt %d was kept.\n", last, log, last)
}

// qits-5622: a step that ran again and whose last attempt left no log that
// could be read shows the log of its first one, between lines that say so, and
// then why the last one's is missing. A log that was read is shown alone.
func TestTheLogOfAnEarlierAttemptSaysSo(t *testing.T) {
	parallel(t)
	fold := apigen.ReleaseWorktreeKindFold.String()
	// More than one page.
	first := strings.Repeat(strings.Repeat("y", 1023)+"\n", 1536) + failedLog("TestA")
	const seeDetail = "qits-release: the step's detail says how that attempt ended.\n"
	for _, c := range []struct {
		name          string
		end           func(f *fixture, c *clock, id string, s checkout.StepView)
		state, detail string
		note          string // what follows the log; "" for the note that it could not be read
	}{
		{"failed", func(f *fixture, c *clock, id string, _ checkout.StepView) {
			f.sys.logErr = targetGone
			f.exit(id, fold, "build", 1, false)
			c.add(3 * time.Minute)
			f.pass()
		}, "FAILED", "it exited with 1", ""},
		{"cancelled", func(f *fixture, _ *clock, id string, s checkout.StepView) {
			f.sys.logErr = targetGone
			if _, err := f.s.Cancel(f.ctx, id, s.ID, "ann", "too slow"); err != nil {
				f.t.Fatal(err)
			}
		}, "FAILED", "Cancelled by ann: too slow", ""},
		{"overran", func(f *fixture, c *clock, _ string, _ checkout.StepView) {
			f.sys.logErr = targetGone
			c.add(24 * time.Hour)
			f.pass()
		}, "FAILED", "it ran longer than its limit", ""},
		{"passed unread", func(f *fixture, c *clock, id string, _ checkout.StepView) {
			f.sys.logErr = targetGone
			f.exit(id, fold, "build", 0, false)
			c.add(3 * time.Minute)
			f.pass()
		}, "SUCCEEDED", checkout.LogUnreadNote, ""},
		{"passed withheld", func(f *fixture, _ *clock, id string, _ checkout.StepView) {
			f.sys.logErr = errWithheld
			f.exit(id, fold, "build", 0, false)
		}, "SUCCEEDED", "", ""},
		{"never started", func(f *fixture, c *clock, id string, _ checkout.StepView) {
			f.sys.logErr = system.ErrNoLog
			for range checkout.MaxStartRetries + 1 {
				f.sys.set(f.leaseOf(f.step(id, fold, "build")), system.Granted, nil, false)
				f.pass()
				c.add(checkout.DefaultStartTimeout + time.Second)
				f.pass()
				f.pass()
			}
		}, "FAILED", "never started", seeDetail},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			clk := f.clock()
			r, s := f.secondAttempt(first)
			if c.name != "never started" {
				f.sys.set(*s.LeaseID, system.Running, nil, false)
				f.pass()
			}
			c.end(f, clk, r.ID, s)
			s = f.step(r.ID, fold, "build")
			if s.State.String() != c.state || !strings.Contains(detail(s.Detail), c.detail) || len(s.Failures) != 0 {
				t.Fatalf("%s %q %+v", s.State, detail(s.Detail), s.Failures)
			}
			for _, after := range []string{"", "stored:0"} {
				got, pages := f.allPages(r.ID, s.ID, after)
				note, ok := strings.CutPrefix(untimed(got), between(first, s.Attempt))
				if !ok || pages != 2 {
					t.Fatalf("after %q: %d pages, %.200q … %q", after, pages, got, got[max(0, len(got)-600):])
				}
				if c.note != "" && note != c.note || c.note == "" && (!strings.HasPrefix(note, checkout.UnreadLogPrefix) || !strings.Contains(note, *s.LeaseID)) {
					t.Fatalf("after %q: the note is %q", after, note)
				}
			}
			// A row that does not say its attempt is answered as it is.
			f.sqlExec(`update release_step_log set attempt = null where step_run_id = $1`, s.ID)
			if got, _ := f.allPages(r.ID, s.ID, ""); untimed(got) != first {
				t.Fatalf("without an attempt: %.200q", got)
			}
		})
	}
	t.Run("read", func(t *testing.T) {
		f := newFixture(t)
		r, s := f.secondAttempt(first)
		f.sys.logs[*s.LeaseID] = "the second\n"
		f.exit(r.ID, fold, "build", 0, false)
		if got, _ := f.allPages(r.ID, s.ID, "stored:0"); untimed(got) != "the second\n" {
			t.Fatalf("%.200q", got)
		}
	})
}

// A reader that asks while the last attempt ends, and finds its container
// gone, is told whose log it reads as well.
func TestTheLogOfAnEarlierAttemptSaysSoAsTheStepEnds(t *testing.T) {
	f := newFixture(t)
	r, s := f.secondAttempt(failedLog("TestA"))
	f.sys.set(*s.LeaseID, system.Running, nil, false)
	f.pass()
	sys := f.s.System
	f.s.System = endsMeanwhile{sys, func() {
		f.s.System = sys
		f.sys.logErr = targetGone
		if _, err := f.s.Cancel(f.ctx, r.ID, s.ID, "ann", ""); err != nil {
			t.Fatal(err)
		}
	}, system.ErrNoLog}
	if p, err := f.s.StepLog(f.ctx, r.ID, s.ID, ""); err != nil || !strings.HasPrefix(untimed(p.Text), between(failedLog("TestA"), 2)+checkout.UnreadLogPrefix) {
		t.Fatalf("%+v %v", p, err)
	}
}

// The ticket of a flaky test points to the log of the attempt that failed when
// the retry left none.
func TestAFlakyTicketPointsToALogThatIsStillThere(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	b := &board{}
	f.s.Tickets = b
	r, _ := f.secondAttempt(failedLog("TestA"))
	f.sys.logErr = targetGone
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 0, false)
	c.add(3 * time.Minute)
	f.pass()
	if err := f.s.FlakyPass(f.ctx); err != nil || len(b.filed) != 1 {
		t.Fatal(err, b.filed)
	}
	if d := b.filed[0].Description; !strings.Contains(d, "--logs") || strings.Contains(d, "replaced") {
		t.Fatal(d)
	}
}

// The failure of a step that was ended with its log unread names the end, not
// the note that the log could not be read.
func TestAFailureNeverQuotesTheUnreadNote(t *testing.T) {
	parallel(t)
	t.Run("release commit", func(t *testing.T) {
		f := newFixture(t)
		r := f.open(requests.Pending)
		rel := f.cutting(r, f.fold(r, requests.Released, map[string]string{"package.json": packageJSON}), nil)
		kind := apigen.ReleaseWorktreeKindReleaseCommit.String()
		f.until("the step has its lease", func() bool {
			if _, err := f.s.CommitRelease(f.ctx, r, rel); err != nil {
				t.Fatal(err)
			}
			for _, s := range f.steps(r.ID) {
				if s.Step == automations.ReleaseCommitStepName && s.LeaseID != nil {
					return true
				}
			}
			return false
		})
		s := f.step(r.ID, kind, automations.ReleaseCommitStepName)
		f.sys.set(*s.LeaseID, system.Running, nil, false)
		f.pass()
		f.sys.logErr = targetGone
		if _, err := f.s.Cancel(f.ctx, r.ID, s.ID, "ann", ""); err != nil {
			t.Fatal(err)
		}
		if tail := text(f.run(s).LogTail); !strings.HasPrefix(tail, checkout.UnreadLogPrefix) {
			t.Fatalf("%q", tail)
		}
		out, err := f.s.CommitRelease(f.ctx, r, rel)
		if err != nil || out.State != requests.PhaseFailed || !strings.HasSuffix(out.Detail, "failed: Cancelled by ann.") {
			t.Fatalf("%+v %v", out, err)
		}
	})
	t.Run("automation", func(t *testing.T) {
		f := newFixture(t)
		f.sys.run = true
		gitserver.Git(t, f.repo.Bare(), "config", "http.receivepack", "true")
		f.s.Automations = rules{}
		r := f.open(requests.Pending)
		f.fold(r, requests.Folded, nil)
		if o := f.automation(r, "cli-tapes", "echo broken\nexit 3\n"); o.Failure == nil || !strings.Contains(o.Failure.Excerpt, "broken") {
			t.Fatalf("%+v", o.Failure)
		}
		f.sqlExec(`update release_step_run set detail = 'Cancelled by ann.', log_tail = $1 where state = 'FAILED'`, checkout.UnreadLogPrefix+".\n")
		o, err := f.s.Outcome(f.ctx, r.ID, "cli-tapes", f.worktree(r.ID, apigen.ReleaseWorktreeKindAutomation.String()).Generation)
		if err != nil || o.Failure == nil || o.Failure.Excerpt != "Cancelled by ann." {
			t.Fatalf("%+v %v", o.Failure, err)
		}
	})
}

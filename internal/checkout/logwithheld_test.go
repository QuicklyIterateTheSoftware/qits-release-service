package checkout_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// errWithheld is the target's answer to the log of a step that took a
// secret once its step daemon restarted (daemontarget.Log).
var errWithheld = fmt.Errorf("%w: the step daemon of c1: %s", target.ErrLogWithheld, daemonproto.Withheld)

// allPages reads s's stored log from after to its end, page by page.
func (f *fixture) allPages(id string, stepRun int64, after string) (string, int) {
	f.t.Helper()
	var all strings.Builder
	for n := 1; n < 20; n++ {
		p, err := f.s.StepLog(f.ctx, id, stepRun, after)
		if err != nil || p.Source.String() != "STORED" || p.Cut {
			f.t.Fatalf("page %d after %q: %s cut %v: %v", n, after, p.Source, p.Cut, err)
		}
		all.WriteString(p.Text)
		if !p.Truncated {
			return all.String(), n
		}
		after = p.Next
	}
	f.t.Fatal("the stored log has no end")
	return "", 0
}

// qits-4763: an ended step whose log is withheld answers the log
// stored when it ended, whole and masked, from its start to its end, passed
// or failed (exit 5 too, an automation superseded before it started); a
// lease's cursor starts it anew.
func TestAWithheldLogOfAnEndedStepIsReadFromTheStore(t *testing.T) {
	parallel(t)
	for _, exit := range []int{0, 1, 5} {
		t.Run(fmt.Sprint(exit), func(t *testing.T) {
			f := newFixture(t)
			r, _ := f.building()
			s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
			lines := strings.Repeat(strings.Repeat("y", 1023)+"\n", 1536) // 1.5 MiB
			f.sys.pages = map[string][]system.LogPage{*s.LeaseID: {
				{Text: "one Bearer qits_tok_abc\n", Truncated: true, Next: "t1"},
				{Text: lines, Truncated: true, Next: "t2"},
				{Text: "the end\n"},
			}}
			f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", exit, false)
			f.sys.logErr = errWithheld
			want := "one Bearer <redacted>\n" + lines + "the end\n"
			for _, after := range []string{"", "t1", "262078"} {
				if got, n := f.allPages(r.ID, s.ID, after); got != want || n != 2 {
					t.Fatalf("after %q: %d pages, %d of %d bytes", after, n, len(got), len(want))
				}
			}
			// Any other refusal answers it as well (qits-5602).
			f.sys.logErr = system.Refusal("read", 409, "TARGET_UNAVAILABLE")
			if got, n := f.allPages(r.ID, s.ID, ""); got != want || n != 2 {
				t.Fatalf("%d pages, %d of %d bytes", n, len(got), len(want))
			}
		})
	}
}

// The code reaches StepLog through a container's command too: the preparer
// or the request's container lives on after the step.
func TestAWithheldCommandLogIsReadFromTheStore(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(4)
	tgt.Capacity = 20000
	ownVolumes(t, tgt)
	cg := fakeCgroup(t)
	tgt.Env = append(tgt.Env, "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
	f.repo.Commit("main", ".config/qits/release-steps.yml", pagedLogSteps)
	id := f.readyRequest()
	s := f.testStep(id)
	tgt.LogHook = func(string, target.LogPage) (target.LogPage, error) { return target.LogPage{}, errWithheld }
	if got, _ := f.allPages(id, s.ID, "4096"); !strings.Contains(got, "line 1\nline 2\n") || !strings.Contains(got, "line 3000\nTHE END\n") {
		t.Fatalf("%d bytes", len(got))
	}
}

// A running step whose log is withheld says so, never an earlier attempt's
// stored log; when it ends, that log is shown as what it is (qits-5622), and why
// its own is missing.
func TestAWithheldLogOfARunningStep(t *testing.T) {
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
	f.sys.logErr = errWithheld
	for _, after := range []string{"", "t1"} {
		if p, err := f.s.StepLog(f.ctx, r.ID, s.ID, after); !errors.Is(err, checkout.ErrLogWithheld) {
			t.Fatalf("after %q: %+v %v", after, p, err)
		}
	}
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 0, false)
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build"); s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("%+v", s)
	}
	p, err := f.s.StepLog(f.ctx, r.ID, s.ID, "")
	if err != nil || p.Source.String() != "STORED" || !strings.HasPrefix(untimed(p.Text), between(failedLog("TestA"), 2)+checkout.UnreadLogPrefix) || !strings.Contains(p.Text, daemonproto.Withheld) {
		t.Fatalf("%+v %v", p, err)
	}
}

// An ended step with no stored log says that it is lost, never an empty log;
// one that wrote nothing is known to have, and answers that.
func TestAWithheldLogNeverStored(t *testing.T) {
	f := newFixture(t)
	r, _ := f.building()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	f.sys.pages = map[string][]system.LogPage{*s.LeaseID: {{Text: ""}}}
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 0, false)
	f.sys.logErr = errWithheld
	if p, err := f.s.StepLog(f.ctx, r.ID, s.ID, ""); err != nil || p.Source.String() != "STORED" || p.Text != "" {
		t.Fatalf("a step that wrote nothing: %+v %v", p, err)
	}
	if _, err := f.s.DB.Exec(f.ctx, `delete from release_step_log where step_run_id = $1`, s.ID); err != nil {
		t.Fatal(err)
	}
	if p, err := f.s.StepLog(f.ctx, r.ID, s.ID, ""); !errors.Is(err, checkout.ErrLogLost) {
		t.Fatalf("%+v %v", p, err)
	}
}

// endsMeanwhile ends the step while its log is asked for.
type endsMeanwhile struct {
	system.System
	end func()
	err error
}

func (e endsMeanwhile) LogPage(context.Context, string, string) (system.LogPage, error) {
	e.end()
	return system.LogPage{}, e.err
}

// A step that ends between the two reads answers its stored log at once.
func TestAStepThatEndsWhileItsLogCannotBeRead(t *testing.T) {
	parallel(t)
	for name, unread := range map[string]error{"withheld": errWithheld, "not connected": errAway} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			r, _ := f.building()
			s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
			f.sys.pages = map[string][]system.LogPage{*s.LeaseID: {{Text: "done\n"}}}
			sys := f.s.System
			f.s.System = endsMeanwhile{sys, func() {
				f.s.System = sys
				f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 0, false)
			}, unread}
			if p, err := f.s.StepLog(f.ctx, r.ID, s.ID, ""); err != nil || p.Source.String() != "STORED" || p.Text != "done\n" {
				t.Fatalf("%+v %v", p, err)
			}
		})
	}
}

// A step ended by its time limit keeps its whole log, and one cancelled while
// its log is withheld a log that says so.
func TestAWithheldLogOfAStepEndedByTheService(t *testing.T) {
	parallel(t)
	t.Run("time limit", func(t *testing.T) {
		f := newFixture(t)
		c := f.clock()
		r, _ := f.folded()
		f.pass()
		f.pass()
		s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
		f.sys.set(*s.LeaseID, system.Running, nil, false)
		f.sys.pages = map[string][]system.LogPage{*s.LeaseID: {{Text: "cloning\n"}}}
		f.pass()
		c.add(20 * time.Minute)
		f.pass()
		f.sys.logErr = errWithheld
		if got, _ := f.allPages(r.ID, s.ID, ""); got != "cloning\n" {
			t.Fatalf("%q", got)
		}
	})

	t.Run("cancelled", func(t *testing.T) {
		g := newFixture(t)
		q, _ := g.building()
		b := g.step(q.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
		g.sys.logErr = errWithheld
		if _, err := g.s.Cancel(g.ctx, q.ID, b.ID, "ann", ""); err != nil {
			t.Fatal(err)
		}
		if got, _ := g.allPages(q.ID, b.ID, ""); !strings.HasPrefix(got, checkout.UnreadLogPrefix) {
			t.Fatalf("%q", got)
		}
	})
}

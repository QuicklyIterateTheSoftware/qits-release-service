package checkout_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// pagedLogSteps print a log of many pages and end with a line of their own.
const pagedLogSteps = "build:\n  - name: test\n    memory: 100\n    script: |\n" +
	"      echo 734003200 > \"$QITS_MEMORY_CGROUP/memory.current\"\n" +
	"      seq 1 3000 | sed 's/^/line /'\n" +
	"      echo 'THE END'\n"

// qits-3990: a command's log is paged by byte offset, each page's Next the
// after of the next, until its last line; a cursor of another kind is
// refused as such, never read as a log that cannot be read.
func TestACommandsLogIsPagedToItsLastLine(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(4)
	tgt.Capacity = 20000
	tgt.PageBytes = 4 << 10
	ownVolumes(t, tgt)
	cg := fakeCgroup(t)
	tgt.Env = append(tgt.Env, "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
	f.repo.Commit("main", ".config/qits/release-steps.yml", pagedLogSteps)
	id := f.readyRequest()
	s := f.testStep(id)

	var want strings.Builder
	for i := 1; i <= 3000; i++ {
		fmt.Fprintf(&want, "line %d\n", i)
	}
	want.WriteString("THE END\n")

	var got strings.Builder
	after, pages := "", 0
	for ; pages < 100; pages++ {
		p, err := f.s.StepLog(f.ctx, id, s.ID, after)
		if err != nil || p.Source.String() != "LEASE" {
			t.Fatalf("page %d after %q: %+v %v", pages, after, p, err)
		}
		got.WriteString(p.Text)
		if p.Next == "" || p.Next == after && p.Text != "" {
			t.Fatalf("page %d: next %q after %q, truncated %v", pages, p.Next, after, p.Truncated)
		}
		after = p.Next
		if !p.Truncated {
			break
		}
	}
	// The last page names where the log ends now (qits-4008): asked from
	// there, the page is empty and names the same place, so a reader that
	// follows the log reads only what comes after.
	if after != fmt.Sprint(got.Len()) {
		t.Fatalf("the end is %q, the log %d bytes", after, got.Len())
	}
	if p, err := f.s.StepLog(f.ctx, id, s.ID, after); err != nil || p.Text != "" || p.Truncated || p.Next != after {
		t.Fatalf("at the end: %+v %v", p, err)
	}
	// Every line once, in order, to the last (the step's own wrapper adds
	// its lines after the script's).
	if pages < 2 || !strings.Contains(got.String(), want.String()) || strings.Count(got.String(), "line 1500\n") != 1 {
		t.Fatalf("%d pages, %d of %d bytes, ending %q", pages+1, got.Len(), want.Len(), got.String()[max(got.Len()-40, 0):])
	}
	if _, err := f.s.StepLog(f.ctx, id, s.ID, "2026-12-08T10:00:00Z"); !errors.Is(err, checkout.ErrBadCursor) {
		t.Fatalf("an instant for a command's log: %v", err)
	}
}

// qits-3990: a lease's own log (an image build's) pages by whatever cursor
// qits-system answers, to its last page; a stored tail is one page that
// ends with the log's last line and names no next.
func TestALeasesLogIsPagedToItsLastLine(t *testing.T) {
	f := newFixture(t)
	r, _ := f.building()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	f.sys.pages = map[string][]system.LogPage{*s.LeaseID: {
		{Text: "one\n", Truncated: true, Next: "2026-12-08T10:00:00Z"},
		{Text: "two\n", Truncated: true, Next: "2026-12-08T10:00:01.5Z"},
		{Text: "three\n", Next: ""},
	}}
	var got strings.Builder
	after := ""
	for range 10 {
		p, err := f.s.StepLog(f.ctx, r.ID, s.ID, after)
		if err != nil || p.Source.String() != "LEASE" {
			t.Fatalf("after %q: %+v %v", after, p, err)
		}
		got.WriteString(p.Text)
		if !p.Truncated || p.Next == "" {
			break
		}
		after = p.Next
	}
	if got.String() != "one\ntwo\nthree\n" {
		t.Fatalf("%q", got.String())
	}
	// qits-system refuses an after it cannot read (400): the caller's
	// cursor, not qits-system, is at fault.
	f.sys.logErr = fmt.Errorf("%w: 400", system.ErrBadCursor)
	if _, err := f.s.StepLog(f.ctx, r.ID, s.ID, "262078"); !errors.Is(err, checkout.ErrBadCursor) {
		t.Fatalf("%v", err)
	}
	f.sys.logErr = nil
	// It fails; once its container is gone, its stored tail is one page
	// to the last line.
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 2, false)
	f.sys.logErr = system.ErrNoLog
	p, err := f.s.StepLog(f.ctx, r.ID, s.ID, "")
	if err != nil || p.Source.String() != "STORED" || p.Next != "" || !strings.HasSuffix(p.Text, "three\n") {
		t.Fatalf("%+v %v", p, err)
	}
}

// qits-4003: a reader that paged a lease's log and asks with the lease's
// cursor once its container is gone is answered the stored tail, marked
// STORED and with no next: the end of the log, not a continuation. Both of
// a command's cursor (a byte offset) and a lease's own (an instant).
func TestALeasesCursorAfterTheLeaseEndedReadsTheStoredTail(t *testing.T) {
	for _, cursor := range []string{"262078", "2026-12-08T10:00:01.5Z"} {
		f := newFixture(t)
		r, _ := f.building()
		s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
		f.sys.pages = map[string][]system.LogPage{*s.LeaseID: {
			{Text: "one\n", Truncated: true, Next: cursor},
			{Text: "two\nfailed: exit 2\n", Next: ""},
		}}
		p, err := f.s.StepLog(f.ctx, r.ID, s.ID, "")
		if err != nil || p.Source.String() != "LEASE" || p.Next != cursor {
			t.Fatalf("%+v %v", p, err)
		}
		f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 2, false)
		f.sys.logErr = system.ErrNoLog
		p, err = f.s.StepLog(f.ctx, r.ID, s.ID, cursor)
		if err != nil || p.Source.String() != "STORED" || p.Next != "" || !strings.HasSuffix(p.Text, "failed: exit 2\n") {
			t.Fatalf("after %q: %+v %v", cursor, p, err)
		}
	}
}

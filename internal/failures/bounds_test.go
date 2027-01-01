package failures

import (
	"fmt"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
)

// computing answers how long this test has computed since: the processor time of
// its thread, which stays the same on a loaded node, where a step waits for its
// turn (qits-5641).
func computing(t *testing.T) func() time.Duration {
	t.Helper()
	runtime.LockOSThread()
	t.Cleanup(runtime.UnlockOSThread)
	used := func() time.Duration {
		var u syscall.Rusage
		if err := syscall.Getrusage(syscall.RUSAGE_THREAD, &u); err != nil {
			t.Fatal(err)
		}
		return time.Duration(u.Utime.Nano() + u.Stime.Nano())
	}
	start := used()
	return func() time.Duration { return used() - start }
}

// TestAHugeLogIsReadInBoundedTime: a log of 200,000 lines, with many
// failure headings of every runner and long stretches between them, is read
// in bounded work (it runs in the shared pass that ends a step, qits-3984).
func TestAHugeLogIsReadInBoundedTime(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 20000; i++ {
		switch i % 5 {
		case 0:
			fmt.Fprintf(&b, "=== FAIL: example.com/p TestA%d/sub/leaf (0.00s)\n    a_test.go:1: boom\n", i)
		case 1:
			fmt.Fprintf(&b, "    --- FAIL: TestB%d/sub (0.00s)\n        b_test.go:2: boom\n", i)
		case 2:
			// A heading whose error lines never come: the old reader looked
			// to the end of the log from each one.
			fmt.Fprintf(&b, "  %d) [chromium] › a.spec.ts:1:1 › suite › test %d\n", i, i)
		case 3:
			fmt.Fprintf(&b, " FAIL  src/a%d.spec.ts > suite > test\n", i)
		case 4:
			fmt.Fprintf(&b, "[ERROR] eu.example.C%d.m -- Time elapsed: 0.1 s <<< FAILURE!\n", i)
		}
		for j := 0; j < 9; j++ {
			b.WriteString("some output line of the build\n")
		}
	}
	log := b.String()
	if n := strings.Count(log, "\n"); n < 200000 {
		t.Fatalf("the log has %d lines, want 200000", n)
	}
	took := computing(t)
	s := Summarize(log)
	// The readers themselves, on all the lines MaxRead lets through.
	c := collector{}
	lines := strings.Split(log[:MaxRead], "\n")
	gotestsum(lines, nil, &c)
	goTest(lines, &c)
	for _, read := range []func([]string, *collector){maven, vitest, jest, playwright, compilers} {
		read(lines, &collector{})
	}
	// Linear work takes well under a second; the quadratic readers took minutes.
	if took := took(); took > 5*time.Second {
		t.Errorf("reading the log took %s", took)
	}
	if len(s.Failures) != MaxFailures || !s.Cut || s.More < MaxSeen-MaxFailures {
		t.Errorf("kept %d, more %d, cut %v; want %d kept, at least %d more, cut", len(s.Failures), s.More, s.Cut, MaxFailures, MaxSeen-MaxFailures)
	}
	if !strings.Contains(s.Text(0), "- and at least ") {
		t.Errorf("the text does not say the count is a lower bound:\n%s", s.Text(0))
	}
}

// TestALogPastMaxReadIsReadAtItsHeadAndTail: the middle of a log past
// MaxRead is not read; a failure in its head or its tail is.
func TestALogPastMaxReadIsReadAtItsHeadAndTail(t *testing.T) {
	filler := strings.Repeat("some output line of the build\n", 2*MaxRead/30)
	log := "--- FAIL: TestHead (0.00s)\n    h_test.go:1: head\n" + filler +
		"--- FAIL: TestMiddle (0.00s)\n    m_test.go:1: middle\n" + filler +
		"--- FAIL: TestTail (0.00s)\n    t_test.go:1: tail\nFAIL\n"
	var names []string
	for _, f := range Summarize(log).Failures {
		names = append(names, f.Name)
	}
	if strings.Join(names, ",") != "TestHead,TestTail" {
		t.Errorf("read %v, want TestHead and TestTail", names)
	}
	if got := bounded(log); len(got) > MaxRead || !strings.HasPrefix(got, "--- FAIL: TestHead") || !strings.HasSuffix(got, "FAIL\n") {
		t.Errorf("bounded kept %d bytes, from %q to %q", len(got), got[:20], got[len(got)-20:])
	}
}

// TestDeepSubtestsLeaveOnlyTheLeaf: a parent of any depth is left out.
func TestDeepSubtestsLeaveOnlyTheLeaf(t *testing.T) {
	log := "=== Failed\n" +
		"=== FAIL: p TestX/a/b (0.00s)\n    x_test.go:1: leaf\n" +
		"=== FAIL: p TestX/a (0.00s)\n" +
		"=== FAIL: p TestX (0.00s)\n" +
		"=== FAIL: q TestX (0.00s)\n    x_test.go:2: other package\n" +
		"DONE 3 tests, 2 failures\n"
	var names []string
	for _, f := range Summarize(log).Failures {
		names = append(names, f.Name)
	}
	if strings.Join(names, ",") != "p TestX/a/b,q TestX" {
		t.Errorf("read %v", names)
	}
}

// TestAHugeLineIsRedactedInBoundedTime: what is kept is redacted before it is
// cut, at the cost of the start of a line and not of all of it (qits-5561).
func TestAHugeLineIsRedactedInBoundedTime(t *testing.T) {
	line := "Error: " + strings.Repeat("eyJabcd.", MaxRead/8)
	took := computing(t)
	for range 500 {
		c := collector{}
		c.add(apigen.ReleaseStepFailureDtoKindTest.String(), "a "+line, []string{line})
		if f := c.failures[0]; strings.Contains(f.Name+f.Lines[0], "eyJ") {
			t.Fatalf("kept %+v", f)
		}
	}
	// Under a second; the whole lines took more than ten.
	if took := took(); took > 5*time.Second {
		t.Errorf("keeping the line took %s", took)
	}
}

// TestManyUnknownBlocksAreReadInBoundedTime: thousands of collateral (unknown)
// blocks around a package timeout are scanned in bounded linear time without
// losing real failures at the end.
func TestManyUnknownBlocksAreReadInBoundedTime(t *testing.T) {
	var b strings.Builder
	b.WriteString("=== Failed\n")
	b.WriteString("=== FAIL: internal/checkout  (0.00s)\n")
	b.WriteString("panic: test timed out after 30m0s\n")
	b.WriteString("\trunning tests:\n")
	b.WriteString("\t\tTestHang (30m0s)\n\n")
	for i := range 10000 {
		fmt.Fprintf(&b, "=== FAIL: internal/checkout TestParked%05d (unknown)\n\n", i)
	}
	b.WriteString("=== FAIL: internal/other TestReal (0.02s)\n")
	b.WriteString("    other_test.go:10: boom\n\n")
	b.WriteString("DONE 10002 tests, 10002 failures in 1800s\n")
	log := b.String()

	took := computing(t)
	s := Summarize(log)
	if took := took(); took > 5*time.Second {
		t.Errorf("reading %d bytes took %s", len(log), took)
	}
	if len(s.Failures) != 2 || s.More != 0 || s.Cut {
		t.Fatalf("got %d failures (More=%d Cut=%v): %+v", len(s.Failures), s.More, s.Cut, s.Failures)
	}
	if s.Failures[0].Name != "internal/checkout TestHang" || s.Failures[1].Name != "internal/other TestReal" {
		t.Fatalf("got %q and %q", s.Failures[0].Name, s.Failures[1].Name)
	}
}

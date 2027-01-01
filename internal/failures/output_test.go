package failures_test

import (
	"fmt"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/failures"
)

// marked reads a log with marked lines as a step's log is read: they are read,
// left out, and then the failures are.
func marked(log string) failures.Summary {
	return failures.SummarizeWith(failures.DropGoErrors(log), failures.ReadGoErrors(log))
}

func outputOf(t *testing.T, s failures.Summary, name string) string {
	t.Helper()
	for _, f := range s.Failures {
		if f.Name == name {
			return f.Output
		}
	}
	t.Fatalf("no failure %q in %+v", name, s.Failures)
	return ""
}

// qits-5594: what go1.27.4 and gotestsum printed of a module whose tests log
// before and after their assertions, in the root and below it, and the events
// go test marked. The test that panics has no marked line.
func TestGoErrorsAreTheFailedAssertion(t *testing.T) {
	log := read(t, "go-errors.log")
	s := marked(log)
	root := outputOf(t, s, ". TestRoot")
	if !strings.HasPrefix(root, "    x_test.go:10: step 0\n") || strings.Count(root, ": step ") != 60 || !strings.HasSuffix(root, "        want 2\n    x_test.go:13: after") {
		t.Errorf("the output of TestRoot is\n%s", root)
	}
	if out := outputOf(t, s, "internal/gc TestSame"); !strings.HasPrefix(out, "panic: boom") || !strings.Contains(out, "testing.go:2260") {
		t.Errorf("the output of the panic is\n%s", out)
	}
	if dropped := failures.DropGoErrors(log); strings.Contains(dropped, failures.GoErrorPrefix) || !strings.HasSuffix(dropped, "DONE 9 tests, 8 failures in 0.005s\n") {
		t.Errorf("without the marked lines the log is\n%s", dropped)
	}
	panics := test("internal/gc TestSame", "panic: boom [recovered, repanicked]", "goroutine 10 [running]:", "testing.tRunner.func1.2({0x6b59e0, 0x564660})")
	check(t, s,
		test(". TestRoot", "x_test.go:12: the root is wrong:", "got 1", "want 2"),
		test(". TestSlog", "x_test.go:19: bad state"),
		test(". TestA/sub", "a_test.go:3: subfatal"),
		test("internal/gc TestSweep/a_b", "gc_test.go:8: kept 1 of 2 with an index:", `got  "a & b"`, "want <b>"),
		test("internal/gc TestHelper", "gc_test.go:16: from a helper"),
		panics)
	// Without the marks: the lines as before, and the panic.
	check(t, failures.Summarize(failures.DropGoErrors(log)),
		test(". TestRoot", "x_test.go:10: step 0", "x_test.go:10: step 1", "x_test.go:10: step 2"),
		test(". TestSlog", "x_test.go:19: bad state"),
		test(". TestA/sub", "a_test.go:3: sublog", "a_test.go:3: subfatal"),
		test("internal/gc TestSweep/a_b", "gc_test.go:7: before", "gc_test.go:8: kept 1 of 2 with an index:", "gc_test.go:9: after"),
		test("internal/gc TestHelper", "gc_test.go:16: from a helper"),
		panics)
}

// A test that logs, then runs into the time limit: the panic, not its log.
func TestAPanicAfterLogLinesIsTheError(t *testing.T) {
	log := "=== Failed\n=== FAIL: p TestSlow (unknown)\n" + strings.Repeat("    a_test.go:1: waiting\n", 60) +
		"panic: test timed out after 30m0s\n\trunning tests:\n\t\tTestSlow (30m0s)\n\nDONE 1 tests, 1 failure in 1800s\n"
	check(t, failures.Summarize(log), test("p TestSlow", "panic: test timed out after 30m0s", "running tests:", "TestSlow (30m0s)"))
}

// A single-test timeout block drops parked (unknown) blocks both before (even
// past 2*MaxSeen) and after it, preserves its own log and panic output, and
// does not stop scanning before a later package's failure.
func TestSingleTestTimeoutDropsParkedBeforeAndAfter(t *testing.T) {
	var b strings.Builder
	b.WriteString("=== Failed\n")
	for i := range 220 {
		fmt.Fprintf(&b, "=== FAIL: p TestBefore%03d (unknown)\n\n", i)
	}
	b.WriteString("=== FAIL: p TestSlow (unknown)\n")
	b.WriteString("    a_test.go:1: waiting\n")
	b.WriteString("panic: test timed out after 30m0s\n")
	b.WriteString("\trunning tests:\n")
	b.WriteString("\t\tTestSlow (30m0s)\n\n")
	b.WriteString("goroutine 5 [running]:\n\n")
	for i := range 50 {
		fmt.Fprintf(&b, "=== FAIL: p TestAfter%03d (unknown)\n\n", i)
	}
	b.WriteString("=== FAIL: q TestLater (0.01s)\n")
	b.WriteString("    q_test.go:9: boom\n\n")
	b.WriteString("DONE 272 tests, 272 failures in 1800s\n")

	s := failures.Summarize(b.String())
	if s.More != 0 || s.Cut {
		t.Fatalf("got More=%d Cut=%v, want 0 and false", s.More, s.Cut)
	}
	out := outputOf(t, s, "p TestSlow")
	if !strings.Contains(out, "a_test.go:1: waiting") || !strings.Contains(out, "goroutine 5 [running]:") {
		t.Errorf("single-test timeout output missing log or stack:\n%s", out)
	}
	check(t, s,
		test("p TestSlow", "panic: test timed out after 30m0s", "running tests:", "TestSlow (30m0s)"),
		test("q TestLater", "q_test.go:9: boom"))
}

// Separate non-blank (unknown) output of a running test is preserved alongside
// the package timeout dump, and non-running (unknown) blocks with a panic or
// marked Go error are not dropped as collateral.
func TestPackageTimeoutCombinesSeparateOutputAndKeepsMarkedOrPanickingUnknowns(t *testing.T) {
	log := "=== Failed\n" +
		"=== FAIL: internal/pkg  (0.00s)\n" +
		"panic: test timed out after 30m0s\n" +
		"\trunning tests:\n" +
		"\t\tTestHang (30m0s)\n\n" +
		"goroutine 42 [running]:\n" +
		"internal/pkg.TestHang()\n\n" +
		"=== FAIL: internal/pkg TestHang (unknown)\n" +
		"    hang_test.go:10: waiting on lock\n\n" +
		"=== FAIL: internal/pkg TestParked (unknown)\n\n" +
		"=== FAIL: internal/pkg TestPanicked (unknown)\n" +
		"panic: nil pointer dereference\n" +
		"goroutine 12 [running]:\n\n" +
		"=== FAIL: internal/pkg TestMarked (unknown)\n" +
		"    m_test.go:1: noise\n" +
		"    m_test.go:2: failed assertion\n\n" +
		"DONE 4 tests, 4 failures in 1800s\n" +
		failures.GoErrorPrefix + `{"Action":"output","Package":"example.com/x/internal/pkg","Test":"TestMarked","Output":"    m_test.go:2: failed assertion\n","OutputType":"error"}` + "\n"

	s := marked(log)
	out := outputOf(t, s, "internal/pkg TestHang")
	if !strings.Contains(out, "hang_test.go:10: waiting on lock") || !strings.Contains(out, "goroutine 42 [running]:") {
		t.Errorf("combined timeout output missing test log or goroutine dump:\n%s", out)
	}
	check(t, s,
		test("internal/pkg TestHang", "panic: test timed out after 30m0s", "running tests:", "TestHang (30m0s)"),
		test("internal/pkg TestPanicked", "panic: nil pointer dereference", "goroutine 12 [running]:"),
		test("internal/pkg TestMarked", "m_test.go:2: failed assertion"))
}

// One test name in three packages: each gets its own lines, though gotestsum
// shows the end of the package's path only.
func TestGoErrorsOfTheSameTestInSeveralPackages(t *testing.T) {
	log := "=== Failed\n"
	for _, p := range []string{".", "gc", "internal/gc", "quiet"} {
		log += "=== FAIL: " + p + " TestX (0.00s)\n    x_test.go:1: log\n\n"
	}
	log += "DONE 4 tests, 4 failures in 1s\n"
	for _, p := range []string{"example.com/x/internal/gc", "example.com/x", "example.com/x/gc"} {
		log += failures.GoErrorPrefix + `{"Action":"output","Package":"` + p + `","Test":"TestX","Output":"    x_test.go:2: of ` + p + `\n","OutputType":"error"}` + "\n"
	}
	log += failures.GoErrorPrefix + "no event\n"
	check(t, marked(log), test(". TestX", "x_test.go:2: of example.com/x"), test("gc TestX", "x_test.go:2: of example.com/x/gc"),
		test("internal/gc TestX", "x_test.go:2: of example.com/x/internal/gc"), test("quiet TestX", "x_test.go:1: log"))
}

// The output of a failed test is its block, whatever the runner: to the next
// heading or the runner's end, with stack, diff and code frame, though its error
// lines come from a list.
func TestTheOutputOfAFailedTest(t *testing.T) {
	long := strings.Repeat("    a line of the diff\n", 80)
	for name, c := range map[string]struct{ log, test, first, last, not string }{
		"surefire": {`[ERROR] eu.example.AlphaTest.addsUp -- Time elapsed: 0.01 s <<< FAILURE!
org.opentest4j.AssertionFailedError: expected: <3> but was: <4>
` + long + `	at eu.example.AlphaTest.addsUp(AlphaTest.java:12)

[INFO] 
[ERROR] Failures: 
[ERROR]   AlphaTest.addsUp:12 expected: <3> but was: <4>
[INFO] 
`, "AlphaTest.addsUp", "org.opentest4j", "(AlphaTest.java:12)", "[INFO]"},
		"vitest": {" FAIL  src/a.spec.ts > adds\nAssertionError: expected 4 to be 3\n\n- Expected\n+ Received\n\n" + long + "\n- 3\n+ 4\n\n ❯ src/a.spec.ts:5:3\n      4|\n      5|   expect(4).toBe(3)\n\n⎯⎯⎯⎯⎯⎯[1/2]⎯\n\n FAIL  src/a.spec.ts > other\nError: b\n",
			"src/a.spec.ts > adds", "AssertionError", "expect(4).toBe(3)", "other"},
		"vitest's last":         {" FAIL  src/a.spec.ts > adds\nError: a\n\n Test Files  1 failed (1)\n", "src/a.spec.ts > adds", "Error: a", "Error: a", "Files"},
		"vitest's shared error": {" FAIL  src/a.spec.ts > one\n FAIL  src/a.spec.ts > two\nError: both\n\n⎯⎯⎯⎯⎯⎯[1/2]⎯\n", "src/a.spec.ts > one", "Error: both", "Error: both", "FAIL"},
		"jest": {"FAIL src/sum.test.js\n  ● Sum › adds up\n\n    expect(received).toBe(expected)\n\n" + long + "      at Object.<anonymous> (src/sum.test.js:4:17)\n\nTest Suites: 1 failed, 1 total\n",
			"Sum › adds up", "    expect(received)", "(src/sum.test.js:4:17)", "Suites"},
		"playwright": {"  1) [chromium] › tests/a.spec.ts:12:5 › login ───\n\n    Error: not visible\n\n" + long + "      > 12 | await x()\n\n  1 failed\n    [chromium] › tests/a.spec.ts:12:5 › login\n",
			"tests/a.spec.ts:12:5 › login", "    Error: not visible", "> 12 | await x()", "failed"},
		"go test": {"--- FAIL: TestA (0.00s)\n    a_test.go:1: a\n        more\nFAIL\nFAIL\tp\t0.1s\n", "TestA", "    a_test.go:1: a", "        more", "FAIL"},
	} {
		t.Run(name, func(t *testing.T) {
			got := outputOf(t, failures.Summarize(c.log), c.test)
			if !strings.HasPrefix(got, c.first) || !strings.HasSuffix(got, c.last) || strings.Contains(got, c.not) || strings.Contains(c.log, long) && !strings.Contains(got, long) {
				t.Errorf("the output is\n%s", got)
			}
		})
	}
}

// An output past MaxOutput keeps its start and its end, and says so; a token in
// it is redacted, also where a cut goes through it.
func TestALongOutputIsCutInItsMiddle(t *testing.T) {
	block := func(body string) string {
		return outputOf(t, failures.Summarize("=== Failed\n=== FAIL: p TestA (0.00s)\n"+body+"\nDONE 1 tests, 1 failure in 1s\n"), "p TestA")
	}
	whole := strings.Repeat("x", 16384)
	if got := block(whole); got != whole {
		t.Errorf("an output of the limit is cut to %d bytes", len(got))
	}
	// The numbers, not the constants: a changed limit is to be noticed (4 and 12 KiB).
	head, tail := strings.Repeat("h", 4096), strings.Repeat("t", 12288)
	if got, want := block(head+strings.Repeat("m", 1234)+tail), head+"\n… [qits-release: 1234 bytes cut here] …\n"+tail; got != want {
		t.Errorf("kept %d bytes, want %d: %.80q", len(got), len(want), got[4096-10:])
	}
	token := "eyJ" + strings.Repeat("aB3", 12) + "." + strings.Repeat("Pay1", 60) + "." + strings.Repeat("Sg", 20)
	for _, at := range []int{0, failures.OutputHead - 50} {
		got := block(strings.Repeat("h", at) + " " + token + " " + strings.Repeat("y", 2*failures.MaxOutput))
		if !strings.Contains(got, "<redacted>") || strings.Contains(got, "eyJ") || strings.Contains(got, "Pay1") {
			t.Errorf("a token at %d: %q", at, got[:min(len(got), failures.OutputHead+100)])
		}
	}
}

// The marks of a test are bounded, whatever the log says.
func TestGoErrorsAreBounded(t *testing.T) {
	line := func(output, kind string) string {
		return fmt.Sprintf("%s{\"Package\":\"p\",\"Test\":\"TestA\",\"Output\":\"%s\\n\",\"OutputType\":\"%s\"}\n", failures.GoErrorPrefix, output, kind)
	}
	log := line("    x_test.go:1: line 0", "error")
	for i := range 100 {
		log += line(fmt.Sprintf("        line %d", i+1), "error-continue")
	}
	got := failures.ReadGoErrors(log)
	if len(got) != 1 {
		t.Fatalf("the errors of one test are %v", got)
	}
	for id, lines := range got {
		if len(lines) != failures.MaxLines {
			t.Errorf("%v has %d lines", id, len(lines))
		}
	}
}

// go test cuts a long line in pieces: the first stands for it, and no part of
// a token in a later one is an error line. Those of other tests, and of the same
// test in another package, stand between them.
func TestTheRestOfALineIsNoErrorLine(t *testing.T) {
	event := func(pkg, test, kind, output string) string {
		return failures.GoErrorPrefix + `{"Action":"output","Package":"` + pkg + `","Test":"` + test + `","Output":"` + output + `","OutputType":"` + kind + `"}` + "\n"
	}
	log := "=== Failed\n=== FAIL: a TestX (0.00s)\n    x_test.go:1: log\n\n=== FAIL: a TestY (0.00s)\n\n=== FAIL: b TestX (0.00s)\n\nDONE 3 tests, 3 failures in 1s\n" +
		event("m/a", "TestX", "error", "    x_test.go:2: got qits_") +
		event("m/b", "TestX", "error", "    x_test.go:3: got eyJhbGciOmade.up") +
		event("m/a", "TestY", "error", `    x_test.go:4: y\n`) +
		event("m/b", "TestX", "error-continue", `Payload7Payload7.Sig7Sig7\n`) +
		event("m/a", "TestX", "error-continue", "tok_Secret7Secret7") +
		event("m/a", "TestX", "error-continue", `Secret7Secret7 end\n`) +
		event("m/a", "TestX", "error-continue", `        want 2\n`) +
		// Its line end came without a mark; the next message is one of its own.
		event("m/a", "TestY", "error", "    x_test.go:5: whole") +
		event("m/a", "TestY", "error", `    x_test.go:6: next\n`)
	check(t, marked(log), test("a TestX", "x_test.go:2: got qits_", "want 2"),
		test("a TestY", "x_test.go:4: y", "x_test.go:5: whole", "x_test.go:6: next"),
		test("b TestX", "x_test.go:3: got <redacted>"))
}

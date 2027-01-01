package failures_test

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/failures"
)

// read is a step log kept in testdata: each is the log of a real failed
// step, or the real output of the tool on a broken file.
func read(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func test(name string, lines ...string) failures.Failure {
	return failures.Failure{Kind: apigen.ReleaseStepFailureDtoKindTest.String(), Name: name, Lines: append([]string{}, lines...)}
}

func compile(name string, lines ...string) failures.Failure {
	return failures.Failure{Kind: apigen.ReleaseStepFailureDtoKindCompile.String(), Name: name, Lines: append([]string{}, lines...)}
}

func check(t *testing.T, got failures.Summary, want ...failures.Failure) {
	t.Helper()
	// What each printed is looked at in output_test.go.
	for i := range got.Failures {
		got.Failures[i].Output = ""
	}
	if !reflect.DeepEqual(got.Failures, want) {
		t.Fatalf("got\n%#v\nwant\n%#v", got.Failures, want)
	}
}

// qargs-rr-27's build and test step (step 88481): gotestsum's summary
// names two failing tests, under a coverage table that the log's last
// lines showed instead. A test whose subtest failed is left out.
func TestGotestsum(t *testing.T) {
	check(t, failures.Summarize(read(t, "gotestsum.log")),
		test("internal/contracts TestConsumerPacts/daemons/qits-landing-app/download-artifact-daemon:_getDaemon/Provider_pact_verification",
			"verifier.go:105: the verifier failed to execute (this is most likely a defect in the framework): Verifying a pact between qits-landing-app and qits-artifacts-goservice Given a daemon with two versions - download-artifact-daemon: getDaemon - One or more of the setup state change handlers has failed"),
		test("internal/httpkit TestSendFileStallTimeout", "httpkit_test.go:227: the stalled download was not ended"))
}

// Plain go test: the --- FAIL lines, nested by indent, and the message
// lines of the test.
func TestGoTest(t *testing.T) {
	log := `=== RUN   TestOuter
=== RUN   TestOuter/inner
    outer_test.go:12: want 3, got 4
    outer_test.go:13: and more
--- FAIL: TestOuter (0.00s)
    --- FAIL: TestOuter/inner (0.00s)
=== RUN   TestOther
    other_test.go:7: broken
--- FAIL: TestOther (0.01s)
FAIL
FAIL	example.org/m/pkg	0.012s
`
	// go test prints a test's lines above its --- FAIL line.
	got := failures.Summarize(log)
	if len(got.Failures) != 2 || got.Failures[0].Name != "TestOuter/inner" || got.Failures[1].Name != "TestOther" {
		t.Fatalf("%#v", got.Failures)
	}
}

// go vet and gotestsum on a package that does not build: the compiler
// errors, each once, and no test.
func TestGoCompile(t *testing.T) {
	check(t, failures.Summarize(read(t, "go-compile.log")),
		compile("greet/greet.go:4:18", `cannot use "hello " + name (value of type string) as int value in variable declaration`),
		compile("greet/greet.go:4:6", "declared and not used: count"),
		compile("greet/greet.go:5:9", "undefined: missing"))
}

func TestGoToolErrors(t *testing.T) {
	log := "go: downloading example.org/x v1.0.0\ngo: updates to go.mod needed; to update it:\n\tgo mod tidy\n"
	check(t, failures.Summarize(log), failures.Failure{Kind: apigen.ReleaseStepFailureDtoKindError.String(), Name: "go",
		Lines: []string{"updates to go.mod needed; to update it:"}})
}

// qobss-rr-32's golden-recordings-maven step (step 77490): surefire's list
// has the line and the message.
func TestMavenSurefire(t *testing.T) {
	check(t, failures.Summarize(read(t, "maven-surefire.log")),
		test("NativeConfigResolutionTest.theCertificateClientResolvesToTheReloadInMemory",
			"line 127: expected: <https://dev-qits-certificates:8443/certificates/api/public-certificate> but was: <Optional.empty>"))
}

// Without the list at the end (the run was cut off): the blocks, with
// their exception line and no stack; a class whose set-up failed.
func TestMavenBlocks(t *testing.T) {
	log := `[ERROR] Tests run: 3, Failures: 1, Errors: 0, Skipped: 0, Time elapsed: 0.5 s <<< FAILURE! -- in eu.example.AlphaTest
[ERROR] eu.example.AlphaTest.addsUp -- Time elapsed: 0.01 s <<< FAILURE!
org.opentest4j.AssertionFailedError: expected: <3> but was: <4>
	at org.junit.jupiter.api.AssertionFailureBuilder.build(AssertionFailureBuilder.java:151)
	at eu.example.AlphaTest.addsUp(AlphaTest.java:12)

[ERROR] Tests run: 1, Failures: 0, Errors: 1, Skipped: 0, Time elapsed: 2.1 s <<< FAILURE! -- in eu.example.BootIT
[INFO]
`
	check(t, failures.Summarize(log),
		test("AlphaTest.addsUp", "org.opentest4j.AssertionFailedError: expected: <3> but was: <4>"),
		test("BootIT", "the class failed before its tests ran"))
}

// javac through Maven: each error once (Maven prints them twice), with
// its symbol and location lines.
func TestMavenJavac(t *testing.T) {
	check(t, failures.Summarize(read(t, "maven-javac.log")),
		compile("Greeter.java:5:30", "incompatible types: java.lang.String cannot be converted to int"),
		compile("Greeter.java:6:16", "cannot find symbol", "symbol:   method missing(java.lang.String)", "location: class eu.example.Greeter"))
}

// qlana-rr-52's screenshot-baselines step (step 83424): vitest's three
// FAIL blocks, the project label left out, the error lines without frames.
func TestVitest(t *testing.T) {
	check(t, failures.Summarize(read(t, "vitest.log")),
		test("src/app/routes/system/targets/system-targets.page.browser.spec.ts > SystemTargetsPage (screenshots) > start-, submit-, cancel-target-sign-in sent: a sign-in is followed until it is cancelled",
			"Error: Test timed out in 15000ms.",
			`If this is a long-running test, pass a timeout value as the last argument or configure it globally with "testTimeout".`),
		test("src/app/routes/system/targets/system-targets.page.browser.spec.ts > SystemTargetsPage (screenshots) > reads the targets again on Refresh, and after a runner connected",
			"Error: Cannot configure the test module when the test module has already been instantiated. Make sure you are not using `inject` before `TestBed.configureTestingModule`."),
		test("src/app/routes/projects/[slug]/releases/agents/[agentId]/chat/agent-chat.page.browser.spec.ts > AgentChatPage (screenshots) > picked-reference: a pick from the Files tab, under the prompt",
			"Error: Expected no open requests, found 1: GET https://workspaces.test/workspaces/agent/00000000-0000-4000-8000-0000000000a1/log?channel=TRANSCRIPT"))
}

// A vitest run that ended before its summary: the × lines of its tree.
func TestVitestTree(t *testing.T) {
	log := " ❯ src/a.spec.ts (2 tests | 1 failed) 51ms\n   ✓ passes 3ms\n   × adds up 4ms\n"
	check(t, failures.Summarize(log), test("adds up"))
}

func TestJestAndPlaywright(t *testing.T) {
	jest := `FAIL src/sum.test.js
  ● Sum › adds up

    expect(received).toBe(expected) // Object.is equality

    Expected: 3
    Received: 4

      at Object.<anonymous> (src/sum.test.js:4:17)
`
	check(t, failures.Summarize(jest), test("Sum › adds up", "expect(received).toBe(expected) // Object.is equality", "Expected: 3", "Received: 4"))
	pw := `  1) [chromium] › tests/login.spec.ts:12:5 › login › signs in ─────────────────────

    Error: expect(locator).toBeVisible() failed

    Locator: getByRole('heading', { name: 'Welcome' })
`
	check(t, failures.Summarize(pw), test("tests/login.spec.ts:12:5 › login › signs in", "Error: expect(locator).toBeVisible() failed"))
}

func TestTsc(t *testing.T) {
	check(t, failures.Summarize(read(t, "tsc.log")),
		compile("src/greet.ts:2:9", "TS2322: Type 'string' is not assignable to type 'number'."),
		compile("src/greet.ts:3:10", "TS2304: Cannot find name 'missing'."))
}

func TestAngularBuild(t *testing.T) {
	log := "\x1b[31m✘ [ERROR] TS2322: Type 'string' is not assignable to type 'number'. [plugin angular-compiler]\x1b[0m\n\n    src/app/greet.ts:2:8:\n      2 │   const count: number = 'hello';\n"
	check(t, failures.Summarize(log), compile("src/app/greet.ts:2:8", "TS2322: Type 'string' is not assignable to type 'number'."))
}

// A log no runner wrote: nothing, so the caller keeps the log's last lines.
func TestNothingMatches(t *testing.T) {
	s := failures.Summarize("building\nsomething went wrong\nexit 1\n")
	if !s.Empty() || s.Text(0) != "" || s.Failures == nil {
		t.Fatalf("%#v", s)
	}
}

// Compiler-shaped lines in a log whose tests failed are the tests' output.
func TestTestsWinOverCompilerLines(t *testing.T) {
	log := "=== Failed\n=== FAIL: pkg TestX (0.00s)\n    x_test.go:3: boom\n\nmain.go:3:1: not a compiler error here\n"
	check(t, failures.Summarize(log), test("pkg TestX", "x_test.go:3: boom"))
}

func TestTextAndBounds(t *testing.T) {
	var b strings.Builder
	b.WriteString("=== Failed\n")
	for i := range failures.MaxFailures + 2 {
		b.WriteString("=== FAIL: pkg TestN" + string(rune('a'+i)) + " (0.00s)\n    n_test.go:1: " + strings.Repeat("x", 400) + "\n\n")
	}
	s := failures.Summarize(b.String())
	if len(s.Failures) != failures.MaxFailures || s.More != 2 {
		t.Fatalf("%d failures, %d more", len(s.Failures), s.More)
	}
	if n := len([]rune(s.Failures[0].Lines[0])); n != failures.MaxLineLength {
		t.Fatalf("a line of %d runes", n)
	}
	text := s.Text(80)
	for _, want := range []string{"10 tests failed (the first 10 shown):", "\n- pkg TestNa\n    n_test.go:1: xxx", "…", "\n- and 2 more"} {
		if !strings.Contains(text, want) {
			t.Fatalf("%q not in\n%s", want, text)
		}
	}
	two := failures.Summarize("=== FAIL: p TestA (0s)\n    a_test.go:1: a\n=== FAIL: p TestB (0s)\n").Text(0)
	if two != "2 tests failed:\n- p TestA\n    a_test.go:1: a\n- p TestB" {
		t.Fatalf("%q", two)
	}
}

// Colours and carriage returns are drawn away before reading.
func TestEscapes(t *testing.T) {
	log := "\x1b[31m=== FAIL: pkg TestX (0.00s)\x1b[0m\r\n    x_test.go:3: \x1b[1mboom\x1b[0m\r\nprogress 10%\rprogress 100%\n"
	check(t, failures.Summarize(log), test("pkg TestX", "x_test.go:3: boom"))
}

// A vitest file that failed to load has no test: the file is the failure.
func TestVitestFileThatFailedToLoad(t *testing.T) {
	log := " FAIL  src/a.spec.ts [ src/a.spec.ts ]\nError: Failed to resolve import \"./b\" from \"src/a.spec.ts\". Does the file exist?\n ❯ src/a.spec.ts:1:1\n"
	check(t, failures.Summarize(log), test("src/a.spec.ts", `Error: Failed to resolve import "./b" from "src/a.spec.ts". Does the file exist?`))
}

// A lease's log (an image build) leads each line with docker's timestamp.
func TestTimestampedLines(t *testing.T) {
	log := "2026-12-09T01:50:18.552706123Z === FAIL: pkg TestX (0.00s)\n2026-12-09T01:50:18.552706123Z     x_test.go:3: boom\n"
	check(t, failures.Summarize(log), test("pkg TestX", "x_test.go:3: boom"))
}

// A second report of a failure that has more lines replaces the first one's,
// redacted and cut as those are (qits-5561).
func TestTheLinesOfASecondReportAreRedactedAndCut(t *testing.T) {
	jwt := "eyJ" + strings.Repeat("aB3", 12) + "." + strings.Repeat("Pay1", 60) + "." + strings.Repeat("Sg", 20)
	pad := strings.Repeat("x ", 100)
	long := strings.Repeat("y", 400)
	log := "=== FAIL: pkg TestX (0.00s)\n    x_test.go:3: boom\n\n" +
		"=== FAIL: pkg TestX (0.00s)\n    x_test.go:3: " + pad + jwt + "\n    x_test.go:4: " + long + "\n"
	check(t, failures.Summarize(log), test("pkg TestX", "x_test.go:3: "+pad+"<redacted>",
		("x_test.go:4: " + long)[:failures.MaxLineLength-1]+"…"))
}

// qits-6124 (qrels-rr-540 step 672014): a package timeout emits over 200
// collateral (unknown) blocks for parked parallel tests, plus the running
// test's own (unknown) block with only coverage output, before a real failure
// in a later package. Only the hanging test and the later failure are reported.
func TestGotestsumPackageTimeoutDropsCollateralAndKeepsLaterFailures(t *testing.T) {
	var b strings.Builder
	b.WriteString("=== Failed\n")
	b.WriteString("=== FAIL: internal/checkout  (0.00s)\n")
	b.WriteString("panic: test timed out after 30m0s\n")
	b.WriteString("\trunning tests:\n")
	b.WriteString("\t\tTestAMeasuredScriptKeepsItsExitCodeAndReportsItsPeak (30m0s)\n\n")
	b.WriteString("goroutine 99 [running]:\n")
	b.WriteString("testing.(*M).startAlarm.func1()\n")
	b.WriteString("\t/usr/local/go/src/testing/testing.go:2484 +0x394\n\n")
	for i := 1; i <= 227; i++ {
		if i == 78 {
			b.WriteString("=== FAIL: internal/checkout TestAMeasuredScriptKeepsItsExitCodeAndReportsItsPeak (unknown)\n")
			b.WriteString("coverage: 12.2% of statements in ./...\n\n")
			continue
		}
		fmt.Fprintf(&b, "=== FAIL: internal/checkout TestParked%03d (unknown)\n\n", i)
	}
	b.WriteString("=== FAIL: internal/stepdaemon TestAStepTheNodeMirrorWasStoppedUnderIsLost/it_was_cancelled (0.05s)\n")
	b.WriteString("    mirror_test.go:123: expected cancelled, got running\n\n")
	b.WriteString("=== FAIL: internal/stepdaemon TestAStepTheNodeMirrorWasStoppedUnderIsLost (0.05s)\n\n")
	b.WriteString("DONE 229 tests, 229 failures in 1800s\n")

	s := failures.Summarize(b.String())
	if s.More != 0 || s.Cut {
		t.Fatalf("got More=%d Cut=%v, want 0 and false", s.More, s.Cut)
	}
	out := outputOf(t, s, "internal/checkout TestAMeasuredScriptKeepsItsExitCodeAndReportsItsPeak")
	if !strings.Contains(out, "panic: test timed out after 30m0s") || !strings.Contains(out, "goroutine 99 [running]:") {
		t.Errorf("timeout output missing panic/goroutine dump:\n%s", out)
	}
	check(t, s,
		test("internal/checkout TestAMeasuredScriptKeepsItsExitCodeAndReportsItsPeak",
			"panic: test timed out after 30m0s",
			"running tests:",
			"TestAMeasuredScriptKeepsItsExitCodeAndReportsItsPeak (30m0s)"),
		test("internal/stepdaemon TestAStepTheNodeMirrorWasStoppedUnderIsLost/it_was_cancelled",
			"mirror_test.go:123: expected cancelled, got running"))
}

// A real timed failure in the same package that later timed out is kept
// alongside the hanging test, while collateral (unknown) blocks are dropped.
func TestGotestsumPackageTimeoutSamePackageTimedFailure(t *testing.T) {
	log := "=== Failed\n" +
		"=== FAIL: internal/checkout  (0.00s)\n" +
		"panic: test timed out after 30m0s\n" +
		"\trunning tests:\n" +
		"\t\tTestHang (30m0s)\n\n" +
		"goroutine 7 [running]:\n\n" +
		"=== FAIL: internal/checkout TestParked (unknown)\n\n" +
		"=== FAIL: internal/checkout TestRealTimed (0.05s)\n" +
		"    checkout_test.go:42: wrong status\n\n" +
		"DONE 3 tests, 3 failures in 1800s\n"
	check(t, failures.Summarize(log),
		test("internal/checkout TestHang", "panic: test timed out after 30m0s", "running tests:", "TestHang (30m0s)"),
		test("internal/checkout TestRealTimed", "checkout_test.go:42: wrong status"))
}

// Running tests with subtests keep only leaf tests, preserve parentheses in
// subtest names, accept space or tab indentation, and are not suppressed by
// dropped collateral subtests.
func TestGotestsumPackageTimeoutRunningSubtestsAndIndentation(t *testing.T) {
	log := "=== Failed\n" +
		"=== FAIL: internal/doors  (0.00s)\n" +
		"panic: test timed out after 10m0s\n" +
		"    running tests:\n" +
		"        TestDoors (10m0s)\n" +
		"        TestDoors/a_service_reads(own) (9m59s)\n" +
		"        TestOther (10m0s)\n\n" +
		"goroutine 11 [running]:\n\n" +
		"=== FAIL: internal/doors TestDoors (unknown)\n\n" +
		"=== FAIL: internal/doors TestDoors/a_service_reads(own) (unknown)\n\n" +
		"=== FAIL: internal/doors TestOther/parked (unknown)\n\n" +
		"=== FAIL: internal/doors TestDoors/a_service_reads(other) (0.02s)\n" +
		"    doors_test.go:19: forbidden\n\n" +
		"DONE 5 tests, 5 failures in 600s\n"
	check(t, failures.Summarize(log),
		test("internal/doors TestDoors/a_service_reads(own)",
			"panic: test timed out after 10m0s",
			"running tests:",
			"TestDoors (10m0s)"),
		test("internal/doors TestOther",
			"panic: test timed out after 10m0s",
			"running tests:",
			"TestDoors (10m0s)"),
		test("internal/doors TestDoors/a_service_reads(other)",
			"doors_test.go:19: forbidden"))
}

// A package timeout with no "running tests:" list (e.g. a TestMain hang) keeps
// reporting the package-level failure while still dropping collateral blocks.
func TestGotestsumPackageTimeoutWithoutRunningTests(t *testing.T) {
	log := "=== Failed\n" +
		"=== FAIL: internal/checkout  (0.00s)\n" +
		"panic: test timed out after 30m0s\n\n" +
		"goroutine 1 [chan receive]:\n" +
		"internal/checkout.TestMain(0xc000123456)\n\n" +
		"=== FAIL: internal/checkout TestParked1 (unknown)\n\n" +
		"=== FAIL: internal/checkout TestParked2 (unknown)\n\n" +
		"DONE 3 tests, 3 failures in 1800s\n"
	s := failures.Summarize(log)
	if out := outputOf(t, s, "internal/checkout"); !strings.Contains(out, "TestMain") {
		t.Errorf("package timeout output missing TestMain stack:\n%s", out)
	}
	check(t, s, test("internal/checkout",
		"panic: test timed out after 30m0s",
		"goroutine 1 [chan receive]:",
		"internal/checkout.TestMain(0xc000123456)"))
}

// Multiple timed-out packages each drop their own collateral blocks, while
// (unknown) blocks in packages that did not time out keep existing behavior.
func TestGotestsumMultipleTimedOutPackagesAndNonTimeoutUnknowns(t *testing.T) {
	log := "=== Failed\n" +
		"=== FAIL: pkg/killed TestOOM (unknown)\n" +
		"    oom_test.go:7: allocating\n\n" +
		"=== FAIL: pkg/a  (0.00s)\n" +
		"panic: test timed out after 5m0s\n" +
		"\trunning tests:\n" +
		"\t\tTestHangA (5m0s)\n\n" +
		"=== FAIL: pkg/a TestParkedA (unknown)\n\n" +
		"=== FAIL: pkg/b  (0.00s)\n" +
		"panic: test timed out after 5m0s\n" +
		"\trunning tests:\n" +
		"\t\tTestHangB (5m0s)\n\n" +
		"=== FAIL: pkg/b TestParkedB (unknown)\n\n" +
		"DONE 6 tests, 6 failures in 300s\n"
	check(t, failures.Summarize(log),
		test("pkg/killed TestOOM", "oom_test.go:7: allocating"),
		test("pkg/a TestHangA", "panic: test timed out after 5m0s", "running tests:", "TestHangA (5m0s)"),
		test("pkg/b TestHangB", "panic: test timed out after 5m0s", "running tests:", "TestHangB (5m0s)"))
}

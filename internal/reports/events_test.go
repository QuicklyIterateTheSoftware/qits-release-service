package reports

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
)

// goEventsReal is what go 1.27's go test -json writes, shortened, and without
// the times: a package that does not compile, parallel subtests, a panic, and
// the same test name in two packages.
const goEventsReal = `{"ImportPath":"example.test/x/broken [example.test/x/broken.test]","Action":"build-output","Output":"broken/b_test.go:3:28: undefined: nope\n"}
{"ImportPath":"example.test/x/broken [example.test/x/broken.test]","Action":"build-fail"}
{"Time":"2026-12-25T22:27:44.1Z","Action":"start","Package":"example.test/x/a"}
{"Action":"start","Package":"example.test/x/b"}
{"Action":"start","Package":"example.test/x/broken"}
{"Action":"output","Package":"example.test/x/broken","Output":"FAIL\texample.test/x/broken [build failed]\n","OutputType":"frame"}
{"Action":"fail","Package":"example.test/x/broken","Elapsed":0.001,"FailedBuild":"example.test/x/broken [example.test/x/broken.test]"}
{"Action":"run","Package":"example.test/x/a","Test":"TestSilent"}
{"Action":"output","Package":"example.test/x/a","Test":"TestSilent","Output":"=== RUN   TestSilent\n","OutputType":"frame"}
{"Action":"output","Package":"example.test/x/a","Test":"TestSilent","Output":"--- PASS: TestSilent (0.00s)\n","OutputType":"frame"}
{"Action":"pass","Package":"example.test/x/a","Test":"TestSilent","Elapsed":0}
{"Action":"run","Package":"example.test/x/a","Test":"TestNoNewline"}
{"Action":"output","Package":"example.test/x/a","Test":"TestNoNewline","Output":"=== RUN   TestNoNewline\n","OutputType":"frame"}
{"Action":"output","Package":"example.test/x/a","Test":"TestNoNewline","Output":"--- PASS: fake (0.00s)\n"}
{"Action":"output","Package":"example.test/x/a","Test":"TestNoNewline","Output":"no newline"}
{"Action":"output","Package":"example.test/x/a","Test":"TestNoNewline","Output":"--- PASS: TestNoNewline (0.00s)\n","OutputType":"frame"}
{"Action":"pass","Package":"example.test/x/a","Test":"TestNoNewline","Elapsed":0}
{"Action":"run","Package":"example.test/x/a","Test":"TestSkips"}
{"Action":"output","Package":"example.test/x/a","Test":"TestSkips","Output":"=== RUN   TestSkips\n","OutputType":"frame"}
{"Action":"output","Package":"example.test/x/a","Test":"TestSkips","Output":"    a_test.go:7: not here\n"}
{"Action":"output","Package":"example.test/x/a","Test":"TestSkips","Output":"--- SKIP: TestSkips (0.00s)\n","OutputType":"frame"}
{"Action":"skip","Package":"example.test/x/a","Test":"TestSkips","Elapsed":0}
{"Action":"run","Package":"example.test/x/a","Test":"TestSame"}
{"Action":"output","Package":"example.test/x/a","Test":"TestSame","Output":"=== RUN   TestSame\n","OutputType":"frame"}
{"Action":"run","Package":"example.test/x/a","Test":"TestSame/x"}
{"Action":"output","Package":"example.test/x/a","Test":"TestSame/x","Output":"=== RUN   TestSame/x\n","OutputType":"frame"}
{"Action":"output","Package":"example.test/x/a","Test":"TestSame/x","Output":"=== PAUSE TestSame/x\n","OutputType":"frame"}
{"Action":"pause","Package":"example.test/x/a","Test":"TestSame/x"}
{"Action":"run","Package":"example.test/x/a","Test":"TestSame/y_z"}
{"Action":"output","Package":"example.test/x/a","Test":"TestSame/y_z","Output":"=== RUN   TestSame/y_z\n","OutputType":"frame"}
{"Action":"cont","Package":"example.test/x/a","Test":"TestSame/x"}
{"Action":"output","Package":"example.test/x/a","Test":"TestSame/x","Output":"=== CONT  TestSame/x\n","OutputType":"frame"}
{"Action":"output","Package":"example.test/x/a","Test":"TestSame/x","Output":"    a_test.go:8: in x\n"}
{"Action":"run","Package":"example.test/x/b","Test":"TestSame"}
{"Action":"output","Package":"example.test/x/b","Test":"TestSame","Output":"=== RUN   TestSame\n","OutputType":"frame"}
{"Action":"output","Package":"example.test/x/b","Test":"TestSame","Output":"    b_test.go:3: same in b\n"}
{"Action":"output","Package":"example.test/x/a","Test":"TestSame/y_z","Output":"    a_test.go:8: in y z\n"}
{"Action":"output","Package":"example.test/x/b","Test":"TestSame","Output":"--- PASS: TestSame (0.00s)\n","OutputType":"frame"}
{"Action":"pass","Package":"example.test/x/b","Test":"TestSame","Elapsed":0}
{"Action":"output","Package":"example.test/x/b","Output":"PASS\n","OutputType":"frame"}
{"Action":"output","Package":"example.test/x/b","Output":"ok  \texample.test/x/b\t0.002s\n"}
{"Action":"pass","Package":"example.test/x/b","Elapsed":0.004}
{"Action":"output","Package":"example.test/x/a","Test":"TestSame/x","Output":"    a_test.go:8: out x\n"}
{"Action":"output","Package":"example.test/x/a","Test":"TestSame/x","Output":"    --- PASS: TestSame/x (0.02s)\n","OutputType":"frame"}
{"Action":"pass","Package":"example.test/x/a","Test":"TestSame/x","Elapsed":0.02}
{"Action":"output","Package":"example.test/x/a","Test":"TestSame/y_z","Output":"    --- PASS: TestSame/y_z (0.02s)\n","OutputType":"frame"}
{"Action":"pass","Package":"example.test/x/a","Test":"TestSame/y_z","Elapsed":0.02}
{"Action":"output","Package":"example.test/x/a","Test":"TestSame","Output":"--- PASS: TestSame (0.02s)\n","OutputType":"frame"}
{"Action":"pass","Package":"example.test/x/a","Test":"TestSame","Elapsed":0.02}
{"Action":"run","Package":"example.test/x/a","Test":"TestPanics"}
{"Action":"output","Package":"example.test/x/a","Test":"TestPanics","Output":"=== RUN   TestPanics\n","OutputType":"frame"}
{"Action":"output","Package":"example.test/x/a","Test":"TestPanics","Output":"--- FAIL: TestPanics (0.00s)\n","OutputType":"frame"}
{"Action":"output","Package":"example.test/x/a","Test":"TestPanics","Output":"panic: boom [recovered, repanicked]\n"}
{"Action":"fail","Package":"example.test/x/a","Test":"TestPanics","Elapsed":0}
{"Action":"output","Package":"example.test/x/a","Output":"FAIL\texample.test/x/a\t0.434s\n","OutputType":"frame"}
{"Action":"fail","Package":"example.test/x/a","Elapsed":0.435}
`

// junitOfEvents is the JUnit file gotestsum 1.13.0 writes for goEventsReal.
const junitOfEvents = `<testsuites tests="8" failures="2" errors="1" time="0.434415">
	<testsuite name="example.test/x/a">
		<testcase classname="example.test/x/a" name="TestPanics" time="0.000000"><failure message="Failed" type="">=== RUN   TestPanics&#xA;--- FAIL: TestPanics (0.00s)&#xA;panic: boom [recovered, repanicked]&#xA;</failure></testcase>
		<testcase classname="example.test/x/a" name="TestSkips" time="0.000000"><skipped message="=== RUN   TestSkips&#xA;    a_test.go:7: not here&#xA;--- SKIP: TestSkips (0.00s)&#xA;"></skipped></testcase>
		<testcase classname="example.test/x/a" name="TestSilent" time="0.000000"></testcase>
		<testcase classname="example.test/x/a" name="TestNoNewline" time="0.000000"></testcase>
		<testcase classname="example.test/x/a" name="TestSame/x" time="0.020000"></testcase>
		<testcase classname="example.test/x/a" name="TestSame/y_z" time="0.020000"></testcase>
		<testcase classname="example.test/x/a" name="TestSame" time="0.020000"></testcase>
	</testsuite>
	<testsuite name="example.test/x/b"><testcase classname="example.test/x/b" name="TestSame" time="0.000000"></testcase></testsuite>
	<testsuite name="example.test/x/broken">
		<testcase classname="" name="TestMain" time="0.000000"><failure message="Failed" type="">FAIL&#x9;example.test/x/broken [build failed]&#xA;</failure></testcase>
	</testsuite>
</testsuites>`

const (
	unitXML  = ".qits-reports/go-root.xml"
	unitJSON = ".qits-reports/go-root.json"
)

// outputs are the tests' outputs by suite and name.
func outputs(r apigen.StepReport) map[string]string {
	got := map[string]string{}
	for _, t := range r.Tests {
		got[strings.TrimPrefix(t.Suite, "example.test/x/")+" "+t.Name] += t.Output
	}
	return got
}

func TestPassedAndSkippedGoTestsGetTheirOutput(t *testing.T) {
	want := map[string]string{
		"a TestSilent":    "",
		"a TestNoNewline": "--- PASS: fake (0.00s)\nno newline",
		"a TestSkips":     "    a_test.go:7: not here",
		"a TestSame/x":    "    a_test.go:8: in x\n    a_test.go:8: out x",
		"a TestSame/y_z":  "    a_test.go:8: in y z",
		"a TestSame":      "",
		"a TestPanics":    "=== RUN   TestPanics\n--- FAIL: TestPanics (0.00s)\npanic: boom [recovered, repanicked]",
		"b TestSame":      "    b_test.go:3: same in b",
		"broken TestMain": "FAIL\texample.test/x/broken [build failed]",
	}
	before, sum := full(t, fstest.MapFS{unitXML: file(junitOfEvents)})
	for name, events := range map[string]string{
		"go 1.27":  goEventsReal,
		"older go": strings.ReplaceAll(goEventsReal, `,"OutputType":"frame"`, ""),
	} {
		f := &Full{}
		s := collect(fstest.MapFS{unitXML: file(junitOfEvents), unitJSON: file(events)}, f, func(w string) { t.Error(w) })
		size := 0
		for _, x := range f.report.Tests {
			size += sizeOf(x)
		}
		if f.size != size {
			t.Errorf("%s: a size of %d, want %d", name, f.size, size)
		}
		r, err := f.finish(s)
		if err != nil {
			t.Fatal(err)
		}
		if got := outputs(r); !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n%q\nwant\n%q", name, got, want)
		}
		if !reflect.DeepEqual(s, sum) {
			t.Errorf("%s: the summary changed: %+v, want %+v", name, s, sum)
		}
		for i := range r.Tests {
			r.Tests[i].Output = before.Tests[i].Output
		}
		if !reflect.DeepEqual(r, before) {
			t.Errorf("%s: more than the output changed", name)
		}
	}
}

// Without events, or with ones that cannot be used, the report is what the
// JUnit file says; only the warning counts.
func TestEventsThatCannotBeReadChangeNothing(t *testing.T) {
	want, _ := full(t, fstest.MapFS{unitXML: file(junitOfEvents)})
	want.Warnings = 1
	many := strings.Repeat(`{"Action":"run","Package":"p","Test":"T"}`+"\n", MaxTests)
	for name, c := range map[string]struct{ events, why string }{
		"cut in an event":     {goEventsReal[:len(goEventsReal)-20], "ends before the tests do"},
		"cut after an event":  {goEventsReal[:strings.LastIndex(goEventsReal, `{"Action":"fail"`)], "ends before the tests do"},
		"a broken line":       {strings.Replace(goEventsReal, `{"Action":"start"`, `{"Action":start`, 1), "line 4 is not an event of go test"},
		"no events":           {"[\n1]\n", "line 1 is not an event of go test"},
		"a line without end":  {goEventsReal + strings.Repeat("x", maxEvent+1), "too long"},
		"too many tests":      {many, "more than 50000 tests"},
		"larger than a file":  {goEventsReal + strings.Repeat(" ", maxFile), "larger than 64 MB"},
		"an unfinished event": {goEventsReal + "{", "ends before the tests do"},
	} {
		var warned []string
		f := &Full{}
		s := collect(fstest.MapFS{unitXML: file(junitOfEvents), unitJSON: file(c.events)}, f, func(w string) { warned = append(warned, w) })
		r, err := f.finish(s)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(r, want) {
			t.Errorf("%s: the report changed", name)
		}
		if len(warned) != 1 || !strings.HasPrefix(warned[0], unitJSON+" is skipped: ") || !strings.Contains(warned[0], c.why) {
			t.Errorf("%s: %.300q", name, warned)
		}
	}
}

// A test that ran more than once (-count, --rerun-fails, a package run
// twice) keeps each run's own output.
func TestEveryRunOfATestKeepsItsOutput(t *testing.T) {
	run := func(end, output string) string {
		return `{"Action":"run","Package":"p","Test":"T"}` + "\n" + `{"Action":"output","Package":"p","Test":"T","Output":"` + output + `\n"}` + "\n" +
			`{"Action":"` + end + `","Package":"p","Test":"T","Elapsed":1}` + "\n"
	}
	const end = `{"Action":"pass","Package":"p"}` + "\n"
	const c = `<testcase classname="p" name="T" time="1">`
	r, _ := full(t, fstest.MapFS{
		unitXML: file(`<testsuites><testsuite name="p">` + c + `<failure>red</failure></testcase>` + c + `</testcase>` + c + `</testcase></testsuite></testsuites>`),
		// Red, then green twice, in two runs of the package.
		unitJSON: file(run("fail", "red from the events") + run("pass", "second") + end + run("pass", "third") + end),
	})
	var got []string
	for _, x := range r.Tests {
		got = append(got, x.Output)
	}
	if want := []string{"red", "second", "third"}; !reflect.DeepEqual(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
}

// A build stopped while its tests ran leaves events and no JUnit file, or
// that of an earlier attempt.
func TestAStoppedBuildsTestsComeFromTheEvents(t *testing.T) {
	stopped := goEventsReal[:strings.Index(goEventsReal, `{"Action":"output","Package":"example.test/x/a","Test":"TestSame/x","Output":"    a_test.go:8: out x`)+30]
	passed, failed, broke := apigen.StepReportTestStatusPassed, apigen.StepReportTestStatusFailed, apigen.StepReportTestStatusError
	const why = "it did not end: the build was stopped while it ran"
	want := []apigen.StepReportTest{
		one("example.test/x/a", "TestSilent", "", passed, 0, "", "", ""),
		one("example.test/x/a", "TestNoNewline", "", passed, 0, "", "", "--- PASS: fake (0.00s)\nno newline"),
		one("example.test/x/a", "TestSkips", "", apigen.StepReportTestStatusSkipped, 0, "", "", "    a_test.go:7: not here"),
		one("example.test/x/a", "TestSame", "", broke, 0, why, "", ""),
		one("example.test/x/a", "TestSame/x", "", broke, 0, why, "", "    a_test.go:8: in x"),
		one("example.test/x/a", "TestSame/y_z", "", broke, 0, why, "", "    a_test.go:8: in y z"),
		one("example.test/x/b", "TestSame", "", passed, 0, "", "", "    b_test.go:3: same in b"),
		one("example.test/x/broken", "TestMain", "", failed, 0, "the package failed, and none of its tests did", "", "FAIL\texample.test/x/broken [build failed]"),
	}
	older, newer := file(junitOfEvents), file(stopped)
	older.ModTime, newer.ModTime = time.Unix(1, 0), time.Unix(2, 0)
	for name, c := range map[string]struct {
		files    fstest.MapFS
		warnings int
	}{
		"no JUnit file":          {fstest.MapFS{unitJSON: file(stopped)}, 0},
		"an earlier attempt's":   {fstest.MapFS{unitXML: older, unitJSON: newer}, 0},
		"a JUnit file cut short": {fstest.MapFS{unitXML: file(junitOfEvents[:500]), unitJSON: file(stopped)}, 1},
	} {
		r, s := full(t, c.files)
		if !reflect.DeepEqual(r.Tests, want) {
			t.Errorf("%s:\n%+v\nwant\n%+v", name, r.Tests, want)
		}
		got := *s.TestResults
		if len(got.Passed) != 3 || strings.Join(got.FailedTests, " ") != "example.test/x/a.TestSame example.test/x/a.TestSame/x example.test/x/a.TestSame/y_z example.test/x/broken.TestMain" {
			t.Errorf("%s: %q %q", name, got.Passed, got.FailedTests)
		}
		if got.Files != 1 || got.Tests != 8 || got.Failed != 4 || got.Skipped != 1 || s.Warnings != c.warnings {
			t.Errorf("%s: %+v, %d warnings", name, got, s.Warnings)
		}
		// The summary needs no full report.
		if bare := Collect(c.files, func(string) {}); !reflect.DeepEqual(bare, s) {
			t.Errorf("%s: %+v without the full report", name, bare)
		}
	}
	// One that was stopped before its first test says nothing.
	if s := Collect(fstest.MapFS{unitJSON: file(goEventsReal[:20])}, func(w string) { t.Error(w) }); s.TestResults != nil {
		t.Errorf("%+v", s.TestResults)
	}
	newer.Data = nil
	if r, s := full(t, fstest.MapFS{unitXML: older, unitJSON: newer}); len(r.Tests) != 9 || s.Warnings != 0 {
		t.Errorf("%d tests, %d warnings", len(r.Tests), s.Warnings)
	}
	// A test that never ended in a package that did, as after os.Exit.
	r, _ := full(t, fstest.MapFS{unitJSON: file(`{"Action":"run","Package":"p","Test":"T"}` + "\n" + `{"Action":"fail","Package":"p"}` + "\n")})
	if x := []apigen.StepReportTest{one("p", "T", "", failed, 0, "it did not end: its package failed while it ran", "", "")}; !reflect.DeepEqual(r.Tests, x) {
		t.Errorf("%+v", r.Tests)
	}
}

// The events' output goes before a failed test's, as any passed test's does,
// and leaves every other report its share of the total.
func TestTheEventsAreBounded(t *testing.T) {
	var junit, events strings.Builder
	junit.WriteString(`<testsuite name="p"><testcase classname="p" name="Red"><failure>` + strings.Repeat("r ", 20_000) + `</failure></testcase>`)
	line := strings.Repeat("0123456789 ", 90) + `\n`
	for i := range 400 {
		fmt.Fprintf(&junit, `<testcase classname="p" name="T%d"/>`, i)
		fmt.Fprintf(&events, `{"Action":"run","Package":"p","Test":"T%d"}`+"\n", i)
		for range 70 {
			fmt.Fprintf(&events, `{"Action":"output","Package":"p","Test":"T%d","Output":"%s"}`+"\n", i, line)
		}
		fmt.Fprintf(&events, `{"Action":"pass","Package":"p","Test":"T%d"}`+"\n", i)
	}
	junit.WriteString("</testsuite>")
	events.WriteString(`{"Action":"pass","Package":"p"}`)
	files := fstest.MapFS{unitXML: file(junit.String()), unitJSON: file(events.String())}
	r, s := full(t, files)
	whole := 0
	for _, x := range r.Tests[1:] {
		if len(x.Output) > maxOutput || !strings.Contains(x.Output, "cut here") {
			t.Fatalf("%s has %d bytes of output", x.Name, len(x.Output))
		}
		if len(x.Output) > maxOutput/2 {
			whole++
		}
	}
	if size := sizeOf(r); len(r.Tests) != 401 || s.Warnings != 0 || size > fitReport || whole < 200 || whole == 400 || len(r.Tests[0].Output) != 40_000 {
		t.Errorf("%d tests, %d warnings, %d bytes, %d outputs, %d bytes of the failed test", len(r.Tests), s.Warnings, size, whole, len(r.Tests[0].Output))
	}
	big := &fstest.MapFile{Data: append([]byte("{}"), make([]byte, 60<<20)...)}
	for i := range big.Data[2:] {
		big.Data[2+i] = ' '
	}
	for i := range 4 {
		files[fmt.Sprintf("pacts/p%d.json", i)] = big
	}
	if r, s = full(t, files); s.Contracts.Pacts != 4 || s.Warnings != 1 || len(r.Tests) != 401 || r.Tests[1].Output != "" {
		t.Errorf("%+v, %d warnings, %q", s.Contracts, s.Warnings, r.Tests[1].Output)
	}
}

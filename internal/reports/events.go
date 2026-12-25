package reports

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
)

// gotestsum's JUnit file has the output of failed tests only. Beside it the
// Go archetypes write `go test -json`'s events (--jsonfile), which have the
// output of every test. The JUnit file says which tests there are; the
// events add the output of those that passed or were skipped, and stand
// alone only for a build that was stopped before it wrote its JUnit file.

// maxEvent is the longest line of events read. go test writes at most 1 KB
// of output in one, and gotestsum takes none past 64 KB.
const maxEvent = 1 << 20

// goEvent is what is read of one event (go doc test2json).
type goEvent struct {
	Action, Package, Test, Output, OutputType string
	Elapsed                                   float64
}

// framing says that an event's output is go test's own line about the test
// (=== RUN, --- PASS), not the test's. Go before 1.27 does not mark it.
func (e goEvent) framing() bool {
	if e.OutputType == "frame" {
		return true
	}
	line := strings.TrimLeft(e.Output, " ")
	if !strings.HasPrefix(line, "=== ") && !strings.HasPrefix(line, "--- ") {
		return false
	}
	f := strings.Fields(line)
	return len(f) > 2 && f[2] == e.Test && slices.Contains([]string{"RUN", "PAUSE", "CONT", "NAME", "ATTR", "ARTIFACTS", "PASS:", "FAIL:", "SKIP:", "BENCH:"}, f[1])
}

// goPackage is a package whose tests run: the output of each that did not
// end, its own, and whether one of its tests failed.
type goPackage struct {
	running map[string]*capped
	output  capped
	failed  bool
}

// readEvents reads the tests of the event file p, in the order they ended,
// their texts within a report's limits. whole is false when the file ends
// inside an event or before the end of a package, as a stopped build leaves
// it: a test that ran then has the status error. As in gotestsum, a package
// that failed with no failed test has a failed TestMain.
func readEvents(src *source, p string) (tests []apigen.StepReportTest, whole bool, err error) {
	f, _, err := src.open(p)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	var got Full
	add := func(pkg, name string, status apigen.StepReportTestStatus, seconds float64, message string, output *capped) {
		t := apigen.StepReportTest{Suite: label(pkg), Name: label(name), Status: status, DurationMs: milliseconds(fmt.Sprint(seconds)), File: "", Message: message, Stack: "", Output: ""}
		if output != nil {
			t.Output = strings.Trim(output.text(), "\r\n")
		}
		got.add(t)
	}
	packages := map[string]*goPackage{}
	started, cut := 0, false
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), maxEvent)
	for n := 1; sc.Scan(); n++ {
		var e goEvent
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			if cut = !sc.Scan() && sc.Err() == nil; cut {
				break
			}
			return nil, false, fmt.Errorf("line %d is not an event of go test: %w", n, cmp.Or(sc.Err(), err))
		}
		if e.Package == "" {
			continue // what the compiler said
		}
		pkg := packages[e.Package]
		if pkg == nil {
			pkg = &goPackage{running: map[string]*capped{}, output: capped{max: maxOutput}}
			packages[e.Package] = pkg
			started++
		}
		output := pkg.running[e.Test]
		var status apigen.StepReportTestStatus
		switch e.Action {
		case "run":
			pkg.running[e.Test] = &capped{max: maxOutput}
			started++
		case "output":
			if e.Test == "" {
				pkg.output.write([]byte(e.Output))
			} else if output != nil && !e.framing() {
				output.write([]byte(e.Output))
			}
		case "pass":
			status = apigen.StepReportTestStatusPassed
		case "skip":
			status = apigen.StepReportTestStatusSkipped
		case "fail":
			status = apigen.StepReportTestStatusFailed
		}
		switch {
		case started > MaxTests:
			return nil, false, fmt.Errorf("it names more than %d tests and packages", MaxTests)
		case status.IsZero():
		case e.Test != "":
			add(e.Package, e.Test, status, e.Elapsed, "", output)
			pkg.failed = pkg.failed || status == apigen.StepReportTestStatusFailed
			delete(pkg.running, e.Test)
		default:
			if status == apigen.StepReportTestStatusFailed {
				for _, name := range slices.Sorted(maps.Keys(pkg.running)) {
					add(e.Package, name, status, 0, "it did not end: its package failed while it ran", pkg.running[name])
					pkg.failed = true
				}
				if !pkg.failed {
					add(e.Package, "TestMain", status, 0, "the package failed, and none of its tests did", &pkg.output)
				}
			}
			delete(packages, e.Package)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, false, err
	}
	for _, name := range slices.Sorted(maps.Keys(packages)) {
		for _, test := range slices.Sorted(maps.Keys(packages[name].running)) {
			add(name, test, apigen.StepReportTestStatusError, 0, "it did not end: the build was stopped while it ran", packages[name].running[test])
		}
	}
	return got.report.Tests, !cut && len(packages) == 0, nil
}

// joined are the tests of a JUnit file, by their place in the report, and
// the event file of the same run.
type joined struct {
	events   string
	from, to int
}

// join gives the passed and skipped tests of j the output the events have.
// A test is found by package, name and status; one that ran more than once
// has its runs in the same order in both files. Any error leaves the tests
// as they are.
func (f *Full) join(src *source, j joined) error {
	tests, whole, err := readEvents(src, j.events)
	if err != nil {
		return err
	}
	if !whole {
		return errors.New("it ends before the tests do")
	}
	type key struct {
		suite, name string
		status      apigen.StepReportTestStatus
	}
	outputs := map[key][]string{}
	for _, t := range tests {
		k := key{t.Suite, t.Name, t.Status}
		outputs[k] = append(outputs[k], t.Output)
	}
	for at := j.from; at < j.to; at++ {
		t := &f.report.Tests[at]
		k := key{t.Suite, t.Name, t.Status}
		if t.Status != apigen.StepReportTestStatusPassed && t.Status != apigen.StepReportTestStatusSkipped || len(outputs[k]) == 0 {
			continue
		}
		output := outputs[k][0]
		if outputs[k] = outputs[k][1:]; output == "" || t.Output != "" {
			continue
		}
		f.size -= sizeOf(*t)
		t.Output = output
		f.size += sizeOf(*t)
		f.loosen(at)
		f.fit(fitReport)
	}
	return nil
}

// alone reads the tests of an event file no JUnit file belongs to.
func alone(src *source, p string, full *Full) (Tests, error) {
	tests, _, err := readEvents(src, p)
	if err != nil {
		return Tests{}, err
	}
	// Packages run beside each other; gotestsum lists one after the other.
	slices.SortStableFunc(tests, func(a, b apigen.StepReportTest) int { return cmp.Compare(a.Suite, b.Suite) })
	var got Tests
	for _, t := range tests {
		if full != nil {
			full.add(t)
		}
		got.count(t.Suite+"."+t.Name, t.Status != apigen.StepReportTestStatusPassed && t.Status != apigen.StepReportTestStatusSkipped, t.Status == apigen.StepReportTestStatusSkipped)
	}
	return got, nil
}

// newer says that a was written after b, and so belongs to a later run:
// gotestsum writes the JUnit file last.
func newer(fsys fs.FS, a, b string) bool {
	ofA, errA := fs.Stat(fsys, a)
	ofB, errB := fs.Stat(fsys, b)
	return errA == nil && errB == nil && ofA.ModTime().After(ofB.ModTime())
}

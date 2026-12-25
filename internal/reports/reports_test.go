package reports

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

const surefire = `<?xml version="1.0"?>
<testsuite name="a" tests="3">
  <testcase classname="eu.A" name="passes"/>
  <testcase classname="eu.A" name="fails"><failure message="x"/></testcase>
  <testcase classname="eu.A" name="skips"><skipped/></testcase>
</testsuite>`

const gotestsum = `<testsuites><testsuite name="p">
  <testcase classname="p" name="TestOne"/><testcase classname="p" name="TestTwo"><error/></testcase>
</testsuite></testsuites>`

const goCover = "mode: atomic\nqits/x/a.go:3.10,5.2 2 1\nqits/x/a.go:7.1,8.2 1 0\n\nqits/x/b.go:1.1,1.9 1 4\n"

const istanbul = `{"/w/src/a.ts":{"path":"/w/src/a.ts","statementMap":{"0":{"start":{"line":1},"end":{"line":1}},
  "1":{"start":{"line":2},"end":{"line":3}}},"s":{"0":2,"1":0}}}`

func file(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s)} }

// Every kind the CLI submits, from the paths it reads them at.
func TestCollect(t *testing.T) {
	var warned []string
	s := Collect(fstest.MapFS{
		"svc/target/surefire-reports/TEST-eu.A.xml":         file(surefire),
		"target/failsafe-reports/TEST-eu.B.xml":             file(`<testsuite><testcase name="it"/></testsuite>`),
		".qits-reports/go-unit.xml":                         file(gotestsum),
		".qits-reports/vitest-unit.xml":                     file(`not xml <`),
		".qits-reports/go-cover.out":                        file(goCover),
		".qits-reports/go-cover-it.out":                     file("mode: set\nqits/x/a.go:7.1,8.2 1 1\n"),
		"coverage/coverage-final.json":                      file(istanbul),
		".qits-reports/coverage/web/coverage-final.json":    file(`[]`),
		".qits-reports/jacoco.exec":                         file("\xc0\xc0"),
		"pacts/qits-x_qits-ci-service.json":                 file(`{}`),
		"pacts/broken.json":                                 file(`{`),
		".qits-reports/pact-verification/a.json":            file(`{"ok":true}`),
		"golden-masters/index.json":                         file(`{}`),
		".qits-reports/uncovered-operations.tsv":            file("listRuns\tGET\t/ci/api/runs\nbad line\n\ngetRun\tGET\t/ci/api/runs/{id}\n"),
		"node_modules/x/target/surefire-reports/TEST-n.xml": file(surefire),
		"README.md": file("x"),
	}, func(w string) { warned = append(warned, w) })
	if s.TestResults == nil || s.TestResults.Files != 3 || s.TestResults.Tests != 6 || s.TestResults.Failed != 2 || s.TestResults.Skipped != 1 ||
		strings.Join(s.TestResults.FailedTests, ",") != "p.TestTwo,eu.A.fails" {
		t.Fatalf("%+v", s.TestResults)
	}
	// a.go: 3,4,5 hit; 7,8 hit by the second profile; b.go 1 hit; a.ts 1 hit, 2 not.
	if c := s.Coverage; c == nil || c.Lines != 8 || c.Covered != 7 || strings.Join(c.Unmeasured, ",") != ".qits-reports/jacoco.exec" {
		t.Fatalf("%+v", s.Coverage)
	}
	if c := s.Contracts; c == nil || c.Pacts != 1 || c.Verifications != 1 || !c.GoldenMasters {
		t.Fatalf("%+v", s.Contracts)
	}
	if u := s.GoldenMasterCoverage; u == nil || u.Operations != 2 || strings.Join(u.First, ",") != "listRuns,getRun" {
		t.Fatalf("%+v", u)
	}
	if s.Warnings != 4 || len(warned) != 4 {
		t.Fatalf("%d %q", s.Warnings, warned)
	}
	lines := strings.Join(s.Lines(), "\n")
	for _, want := range []string{"test-results: collected (6 tests, 2 failed, 1 skipped)", "coverage: collected (8 lines, 87.5% covered)",
		"contracts: collected (1 pacts, 1 verification reports, golden masters)", "golden-master-coverage: collected (2 uncovered operations)",
		"warnings: 4 file(s) skipped"} {
		if !strings.Contains(lines, want) {
			t.Fatalf("%q in\n%s", want, lines)
		}
	}
}

// Nothing found is "not reported" kind by kind, as the CLI says it;
// contracts go with test results only; JaCoCo alone is not measured.
func TestNothingIsNotReported(t *testing.T) {
	s := Collect(fstest.MapFS{"pacts/a.json": file(`{}`)}, func(string) {})
	if s.TestResults != nil || s.Coverage != nil || s.Contracts != nil || s.GoldenMasterCoverage != nil || s.Text() != "no reports" {
		t.Fatalf("%+v %q", s, s.Text())
	}
	lines := strings.Join(s.Lines(), "\n")
	for _, want := range []string{"test-results: not reported (no inputs)", "coverage: not reported (no inputs)", "contracts: not reported",
		"entity-changes: not reported", "screenshots: not reported", "stale-outputs: not reported"} {
		if !strings.Contains(lines, want) {
			t.Fatal(want)
		}
	}
	s = Collect(fstest.MapFS{".qits-reports/jacoco.exec": file("x"), "target/surefire-reports/TEST-a.xml": file(`<testsuite/>`)}, func(string) {})
	if !strings.Contains(s.Text(), "coverage: not measured (.qits-reports/jacoco.exec needs the class files") || s.Contracts != nil {
		t.Fatal(s.Text())
	}
}

// A file that does not parse is skipped with a warning naming why.
func TestMalformedFilesAreSkipped(t *testing.T) {
	for path, content := range map[string]string{
		"target/surefire-reports/TEST-a.xml":     `<html/>`,
		".qits-reports/go-cover.out":             "no mode\n",
		".qits-reports/go-cover-a.out":           "mode: set\nnot a block\n",
		".qits-reports/go-cover-b.out":           "mode: set\na.go:x.1,2.1 1 1\n",
		".qits-reports/go-cover-c.out":           "mode: set\na.go:3.1,2.1 1 1\n",
		".qits-reports/go-cover-d.out":           "mode: set\na.go:1.1 1 1\n",
		".qits-reports/go-cover-e.out":           "mode: set\n:1.1,2.1 1 1\n",
		".qits-reports/go-cover-f.out":           "mode: set\n" + strings.Repeat("x", 2<<20) + "\n",
		"coverage/coverage-final.json":           `{"a":{"statementMap":{"0":{"start":{"line":0},"end":{"line":0}}}}}`,
		"coverage/x/coverage-final.json":         `{"a":1}`,
		".qits-reports/pact-verification/a.json": `nope`,
	} {
		var warned []string
		s := Collect(fstest.MapFS{path: file(content), "target/surefire-reports/TEST-ok.xml": file(`<testsuite/>`)},
			func(w string) { warned = append(warned, w) })
		if s.Warnings != 1 || len(warned) != 1 || !strings.HasPrefix(warned[0], path+" is skipped: ") {
			t.Fatalf("%s: %+v %q", path, s, warned)
		}
	}
}

// An istanbul statement counts for its start line, wherever it ends, and
// one without a start line is left out.
func TestIstanbulStatementsCountByTheirStartLine(t *testing.T) {
	for name, c := range map[string]struct {
		content                  string
		lines, covered, warnings int
	}{
		"an end above the start":    {`{"/w/src/app.ts":{"path":"/w/src/app.ts","statementMap":{"0":{"start":{"line":9,"column":6},"end":{"line":5,"column":null}},"1":{"start":{"line":10,"column":29},"end":{"line":10,"column":null}}},"s":{"0":1,"1":0}}}`, 2, 1, 0},
		"some without a start line": {`{"a":{"statementMap":{"0":{"start":{},"end":{}},"1":{"start":{"line":0},"end":{"line":0}},"2":{"start":{"line":3},"end":{"line":3}}},"s":{"0":1,"1":1,"2":0}}}`, 1, 0, 0},
		"none with a start line":    {`{"a":{"statementMap":{"0":{"start":{},"end":{}}},"s":{"0":1}}}`, 0, 0, 1},
	} {
		s, warned := collected(fstest.MapFS{"coverage/coverage-final.json": file(c.content)})
		var lines, covered int
		if s.Coverage != nil {
			lines, covered = s.Coverage.Lines, s.Coverage.Covered
		}
		if (s.Coverage != nil) != (c.lines > 0) || lines != c.lines || covered != c.covered || s.Warnings != c.warnings {
			t.Errorf("%s: %+v %q", name, s.Coverage, warned)
		}
	}
}

func TestTooLargeAndUnreadable(t *testing.T) {
	big := fstest.MapFS{"pacts/a.json": &fstest.MapFile{Data: make([]byte, maxFile+1)}, "target/surefire-reports/TEST-a.xml": file(`<testsuite/>`)}
	var warned []string
	Collect(big, func(w string) { warned = append(warned, w) })
	if len(warned) != 1 || !strings.Contains(warned[0], "larger than 64 MB") {
		t.Fatal(warned)
	}
	none := &source{fsys: fstest.MapFS{}, left: maxTotal}
	for name, read := range map[string]func() error{
		"junit":     func() error { _, err := readJUnit(none, "x", nil); return err },
		"go cover":  func() error { return readGoCover(none, "x", &lineSet{}) },
		"istanbul":  func() error { return readIstanbul(none, "x", &lineSet{}) },
		"json":      func() error { return readJSON(none, "x", nil) },
		"uncovered": func() error { _, err := readUncovered(none, "x", nil); return err },
	} {
		if read() == nil {
			t.Errorf("%s of nothing", name)
		}
	}
	s := Collect(fstest.MapFS{".qits-reports/uncovered-operations.tsv": &fstest.MapFile{Data: make([]byte, maxFile+1)}}, func(string) {})
	if s.GoldenMasterCoverage != nil || s.Warnings != 1 {
		t.Fatalf("%+v", s)
	}
}

// The walk goes no deeper than maxDepth and follows no link.
func TestTheWalkIsBounded(t *testing.T) {
	deep := strings.Repeat("d/", maxDepth) + "target/surefire-reports/TEST-a.xml"
	s := Collect(fstest.MapFS{deep: file(surefire), "link/target/surefire-reports/TEST-b.xml": &fstest.MapFile{Mode: os.ModeSymlink}}, func(string) {})
	if s.TestResults != nil {
		t.Fatalf("%+v", s.TestResults)
	}
}

func TestParse(t *testing.T) {
	s := Summary{TestResults: &Tests{Files: 1, Tests: 4, Failed: 1, FailedTests: []string{"a"}}, Warnings: 2}
	b, _ := json.Marshal(s)
	got, ok := Parse("noise\n" + SummaryPrefix + `{"warnings":9}` + "\n  " + SummaryPrefix + string(b) + "  \ntrailing\n")
	if !ok || got.TestResults.Failed != 1 || got.Warnings != 2 {
		t.Fatalf("%+v %v", got, ok)
	}
	for _, log := range []string{"", "nothing here", SummaryPrefix + "{", SummaryPrefix + `{"extra":1}`, SummaryPrefix + `{} {}`} {
		if _, ok := Parse(log); ok {
			t.Fatalf("%q parsed", log)
		}
	}
}

// The command prints the summary and writes nothing: no volume state is
// needed, and none is made (qits-4252; it wrote state/reports/<sha>.json,
// which nothing read).
func TestTheCommand(t *testing.T) {
	volume := t.TempDir()
	fold := filepath.Join(volume, "fold")
	sha := strings.Repeat("a", 40)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(fold, "target/surefire-reports"), 0o755))
	must(os.WriteFile(filepath.Join(fold, "target/surefire-reports/TEST-a.xml"), []byte(surefire), 0o644))
	vars := map[string]string{"QITS_WORKTREE": fold, "QITS_CI_SHA": sha}
	run := func() (int, string, string) {
		var out, errs bytes.Buffer
		code := Main(func(k string) string { return vars[k] }, &out, &errs)
		return code, out.String(), errs.String()
	}
	code, out, errs := run()
	if s, ok := Parse(out); code != 0 || errs != "" || !ok || s.TestResults.Tests != 3 ||
		!strings.Contains(out, "test-results: collected (3 tests, 1 failed, 1 skipped)") {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	if left, err := os.ReadDir(volume); err != nil || len(left) != 1 {
		t.Fatalf("written to the volume: %v %v", left, err)
	}
	must(os.Mkdir(filepath.Join(fold, ".qits-reports"), 0o755))
	must(os.WriteFile(filepath.Join(fold, ".qits-reports/uncovered-operations.tsv"), []byte(strings.Repeat("bad\n", 3*maxWarned)), 0o644))
	code, out, errs = run()
	if s, ok := Parse(out); code != 0 || !ok || s.Warnings != 3*maxWarned || strings.Count(errs, "\n") != maxWarned+1 {
		t.Fatalf("%d %q %d", code, out, strings.Count(errs, "\n"))
	}
	for name, change := range map[string]func(){
		"no commit":   func() { vars["QITS_CI_SHA"] = "HEAD" },
		"no worktree": func() { vars["QITS_WORKTREE"] = "/etc" },
	} {
		vars = map[string]string{"QITS_WORKTREE": fold, "QITS_CI_SHA": sha}
		change()
		if code, _, _ := run(); code != 2 {
			t.Fatalf("%s: %d", name, code)
		}
	}
}

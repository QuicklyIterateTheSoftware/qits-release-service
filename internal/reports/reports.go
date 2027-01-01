// Package reports is the collecting half of the build's `submit reports`
// step (qits-754 in qits-ci, `qits ci report submit` in the CLI): it finds
// the fold's reports in its worktree, reads each, and prints their summary
// to its log. It writes nothing.
//
// It runs as the build phase's last platform step, also after a failed
// build step: this service's binary (`qits-release-service
// collect-reports`) in a 0-MB step with no token. The service reads the
// summary from the step's log. The full report, every test with its output,
// goes to the service in one upload (qits-5225: full.go, upload.go), which
// the service takes for the step's nonce (receive.go).
//
// As in the CLI, a kind with no inputs is not reported, and a file that
// does not parse is skipped with a warning; a report never changes the
// build's verdict. The step fails only when it is used wrongly (exit 2) or
// cannot open the worktree (exit 1).
//
// The files are what the repository's code wrote, so what is read of them is
// bounded (qits-4252): per file, in total, and in how many files and
// coverage lines. A file past a limit is left out with a warning; it never
// fails the fold.
package reports

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// Command is the binary's command that runs the collection in a step.
const Command = "collect-reports"

// SummaryPrefix starts the log line that carries the summary as JSON; this
// service reads the last such line of the step's log.
const SummaryPrefix = "qits-release-reports: "

// The bounds of the collection, each well above what the platform's
// repositories write. Measured on 2026-12-22 over the newest reports of all
// 49 repositories: 187 report files (qits-platform-access-monorepo), 3924
// tests (qits-landing-app), 18 pacts, 3.4 MB of pacts (qits-landing-app).
// The largest report file is qits-landing-app's istanbul file, measured on
// 2026-12-25: 12.9 MB, with 44227 coverage lines of 867 source files, the
// most of any repository.
const (
	// maxFile is the largest report file read (64 MB).
	maxFile = 64 << 20
	// maxTotal is how much is read of all report files together (256 MB).
	maxTotal = 256 << 20
	// maxFiles is how many report files are read.
	maxFiles = 10_000
	// maxEntries is how many entries of the tree the walk looks at.
	maxEntries = 2_000_000
	// maxDepth is how deep the walk goes for target/*-reports.
	maxDepth = 8
	// maxNames is how many failing tests and uncovered operations are
	// named, and maxName how much of each name is kept.
	maxNames = 9
	maxName  = 1000
	// maxLines is how many coverage lines are kept, of at most maxSources
	// source files; maxStatements bounds the statements of one source file.
	maxLines      = 2_000_000
	maxSources    = 100_000
	maxStatements = 200_000
	// maxBlock is how many lines of one coverage block count, and maxVisits
	// how often all blocks together may name a line.
	maxBlock  = 100_000
	maxVisits = 50_000_000
	// maxTag is the largest XML tag read, with its attributes (4 MB).
	maxTag = 4 << 20
	// maxNesting is how deep an XML or JSON file may nest.
	maxNesting = 1000
	// maxWarned is how many warnings are shown; all are counted.
	maxWarned = 100
)

// Summary is what the collection found, kind by kind. A nil kind had no
// inputs and is not reported.
type Summary struct {
	TestResults          *Tests        `json:"testResults,omitempty"`
	Coverage             *Coverage     `json:"coverage,omitempty"`
	Contracts            *Contracts    `json:"contracts,omitempty"`
	GoldenMasterCoverage *Uncovered    `json:"goldenMasterCoverage,omitempty"`
	Sizes                *SizesSummary `json:"sizes,omitempty"`
	// Warnings counts the files skipped because they did not parse.
	Warnings int `json:"warnings"`
}

// Tests are the JUnit results: surefire, failsafe, vitest and gotestsum.
type Tests struct {
	Files   int `json:"files"`
	Tests   int `json:"tests"`
	Failed  int `json:"failed"`
	Skipped int `json:"skipped"`
	// FailedTests names the first failing tests.
	FailedTests []string `json:"failedTests,omitempty"`
	// Passed names every test that passed. It is printed on lines of its
	// own (PassedPrefix), not in the summary.
	Passed []string `json:"-"`
}

// Coverage is line coverage over every profile read.
type Coverage struct {
	Lines   int `json:"lines"`
	Covered int `json:"covered"`
	// Unmeasured are inputs found and not measured: JaCoCo's exec file
	// needs the class files.
	Unmeasured []string `json:"unmeasured,omitempty"`
}

// Contracts are the committed pacts, the provider's verification reports
// and its golden masters.
type Contracts struct {
	Pacts         int  `json:"pacts"`
	Verifications int  `json:"verifications"`
	GoldenMasters bool `json:"goldenMasters"`
}

// Uncovered are the operations the golden-master coverage check found with
// no golden master.
type Uncovered struct {
	Operations int      `json:"operations"`
	First      []string `json:"first,omitempty"`
}

// Lines are the summary as a person reads it, one line per kind, as the
// CLI prints them.
func (s Summary) Lines() []string {
	var out []string
	if t := s.TestResults; t != nil {
		out = append(out, fmt.Sprintf("test-results: collected (%d tests, %d failed, %d skipped)", t.Tests, t.Failed, t.Skipped))
	} else {
		out = append(out, "test-results: not reported (no inputs)")
	}
	switch c := s.Coverage; {
	case c == nil:
		out = append(out, "coverage: not reported (no inputs)")
	case c.Lines > 0:
		out = append(out, fmt.Sprintf("coverage: collected (%d lines, %.1f%% covered)", c.Lines, float64(c.Covered)*100/float64(c.Lines)))
	default:
		out = append(out, "coverage: not measured ("+strings.Join(c.Unmeasured, ", ")+" needs the class files; qits-release does not read it yet)")
	}
	if c := s.Contracts; c != nil {
		gm := ""
		if c.GoldenMasters {
			gm = ", golden masters"
		}
		out = append(out, fmt.Sprintf("contracts: collected (%d pacts, %d verification reports%s)", c.Pacts, c.Verifications, gm))
	} else {
		out = append(out, "contracts: not reported (no inputs, or no test results in this step)")
	}
	if u := s.GoldenMasterCoverage; u != nil {
		out = append(out, fmt.Sprintf("golden-master-coverage: collected (%d uncovered operations)", u.Operations))
	} else {
		out = append(out, "golden-master-coverage: not reported (no coverage check in this step)")
	}
	if sz := s.Sizes; sz != nil {
		if sz.CompressedBytes != nil {
			out = append(out, fmt.Sprintf("build-sizes: collected (%s, %d entries, %d B raw, %d B compressed)", sz.Producer, sz.Entries, sz.RawBytes, *sz.CompressedBytes))
		} else {
			out = append(out, fmt.Sprintf("build-sizes: collected (%s, %d entries, %d B raw)", sz.Producer, sz.Entries, sz.RawBytes))
		}
	} else {
		out = append(out, "build-sizes: not reported (no inputs)")
	}
	out = append(out, "stale-outputs: not reported (no stale outputs)",
		"entity-changes: not reported (needs the baseline's tree; not compared yet)",
		"screenshots: not reported (needs the baseline's tree; not compared yet)")
	if s.Warnings > 0 {
		out = append(out, fmt.Sprintf("warnings: %d file(s) skipped", s.Warnings))
	}
	return out
}

// Text is the summary on one line, for a step's detail.
func (s Summary) Text() string {
	var kept []string
	for _, l := range s.Lines() {
		if !strings.Contains(l, "not reported") {
			kept = append(kept, l)
		}
	}
	if len(kept) == 0 {
		return "no reports"
	}
	return strings.Join(kept, "; ")
}

// Parse reads the summary from a step's log: its last SummaryPrefix line,
// strictly. ok is false when the log holds none, or one of another shape.
func Parse(log string) (Summary, bool) {
	lines := strings.Split(log, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		raw, found := strings.CutPrefix(strings.TrimSpace(lines[i]), SummaryPrefix)
		if !found {
			continue
		}
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.DisallowUnknownFields()
		var s Summary
		if dec.Decode(&s) != nil || dec.More() {
			return Summary{}, false
		}
		return s, true
	}
	return Summary{}, false
}

var shaRule = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Main collects the reports of the worktree QITS_WORKTREE names, at
// QITS_CI_SHA, and prints their summary. It answers 0 once it is printed, 1
// when the worktree cannot be read, 2 when the environment is wrong.
func Main(getenv func(string) string, stdout, stderr io.Writer) int {
	if !shaRule.MatchString(getenv("QITS_CI_SHA")) {
		fmt.Fprintln(stderr, "qits-release: QITS_CI_SHA is not a commit id")
		return 2
	}
	root, code := tool.Worktree(getenv, stderr)
	if code != 0 {
		return code
	}
	defer root.Close()
	var full *Full
	if getenv(EnvUpload) != "" {
		full = &Full{Worktree: getenv("QITS_WORKTREE")}
	}
	warned := 0
	s := collect(tool.FS(root), full, func(w string) {
		switch warned++; {
		case warned <= maxWarned:
			fmt.Fprintln(stderr, "qits-release: warning: "+w)
		case warned == maxWarned+1:
			fmt.Fprintln(stderr, "qits-release: warning: further warnings are counted, not shown")
		}
	})
	// Before the first line with the nonce: until then no reader of the log
	// has it.
	sent := submit(getenv, full, s)
	b, _ := json.Marshal(s)
	for _, l := range s.Lines() {
		fmt.Fprintln(stdout, l)
	}
	if s.TestResults != nil {
		for _, l := range PassedLines(s.TestResults.Passed) {
			fmt.Fprintln(stdout, tool.Bound(getenv)+l)
		}
	}
	fmt.Fprintln(stdout, tool.Bound(getenv)+UploadPrefix+sent)
	fmt.Fprintln(stdout, tool.Bound(getenv)+SummaryPrefix+string(b))
	return 0
}

// Collect reads every report of the tree fsys holds; warn is told each
// file skipped.
func Collect(fsys fs.FS, warn func(string)) Summary { return collect(fsys, nil, warn) }

// collect is Collect, and fills full when it is not nil.
func collect(fsys fs.FS, full *Full, warn func(string)) Summary {
	var s Summary
	skip := func(p string, err error) {
		s.Warnings++
		warn(p + " is skipped: " + err.Error())
	}
	files, cut := find(fsys)
	if cut != "" {
		s.Warnings++
		warn(cut)
	}
	src := &source{fsys: fsys, left: maxTotal}
	tests := Tests{}
	take := func(got Tests) {
		tests.Files++
		tests.Tests += got.Tests
		tests.Failed += got.Failed
		tests.Skipped += got.Skipped
		tests.Passed = append(tests.Passed, got.Passed[:min(len(got.Passed), maxPassed-len(tests.Passed))]...)
		for _, n := range got.FailedTests {
			if len(tests.FailedTests) < maxNames {
				tests.FailedTests = append(tests.FailedTests, n)
			}
		}
	}
	// fromEvents takes the tests of an event file alone, if it has any.
	fromEvents := func(p string) bool {
		got, err := alone(src, p, full)
		if err != nil {
			skip(p, err)
		} else if got.Tests > 0 {
			take(got)
		}
		return got.Tests > 0
	}
	var joins []joined
	for _, p := range files.junit {
		events := strings.TrimSuffix(p, ".xml") + ".json"
		at := slices.Index(files.goEvents, events)
		if at >= 0 {
			files.goEvents = slices.Delete(files.goEvents, at, at+1)
			// The JUnit file of an earlier attempt: the last one was stopped.
			if newer(fsys, events, p) {
				if fromEvents(events) {
					continue
				}
				at = -1
			}
		}
		from := full.tests()
		got, err := readJUnit(src, p, full)
		if err != nil {
			skip(p, err)
			if at >= 0 {
				fromEvents(events)
			}
			continue
		}
		take(got)
		if at >= 0 && full != nil {
			joins = append(joins, joined{events, from, full.tests()})
		}
	}
	for _, p := range files.goEvents {
		fromEvents(p)
	}
	if tests.Files > 0 {
		s.TestResults = &tests
	}
	lines := &lineSet{}
	measured := false
	for _, p := range files.goCover {
		if err := readGoCover(src, p, lines); err != nil {
			skip(p, err)
			continue
		}
		measured = true
	}
	for _, p := range files.istanbul {
		if err := readIstanbul(src, p, lines); err != nil {
			skip(p, err)
			continue
		}
		measured = true
	}
	if measured || len(files.jacoco) > 0 {
		c := &Coverage{Unmeasured: files.jacoco}
		for _, of := range lines.files {
			for _, hit := range of {
				c.Lines++
				if hit {
					c.Covered++
				}
			}
		}
		s.Coverage = c
		if full != nil {
			full.coverage(lines, files.jacoco, modules(fsys, files.goMod))
		}
	}
	if s.TestResults != nil {
		c := Contracts{GoldenMasters: files.goldenMasters}
		for _, p := range files.pacts {
			var names pact
			if err := readJSON(src, p, &names); err != nil {
				skip(p, err)
				continue
			}
			if full != nil {
				full.pact(p, names)
			}
			c.Pacts++
		}
		for _, p := range files.verifications {
			var names verification
			if err := readJSON(src, p, &names); err != nil {
				skip(p, err)
				continue
			}
			if full != nil {
				full.verification(p, names)
			}
			c.Verifications++
		}
		if c.Pacts > 0 || c.Verifications > 0 || c.GoldenMasters {
			s.Contracts = &c
		}
	}
	if files.uncovered != "" {
		u, err := readUncovered(src, files.uncovered, func(w string) { s.Warnings++; warn(w) })
		if err != nil {
			skip(files.uncovered, err)
		} else {
			s.GoldenMasterCoverage = &u
		}
	}
	worktree := ""
	if full != nil {
		worktree = full.Worktree
	}
	for i, sp := range sizeParsers {
		if i >= len(files.sizeFiles) || len(files.sizeFiles[i]) == 0 {
			continue
		}
		if sz := sp.Parse(src, worktree, files.sizeFiles[i], skip); sz != nil {
			s.Sizes = sizesSummary(sz)
			if full != nil {
				full.sizes(sz)
			}
			break
		}
	}
	// Last, so that no other report is past the total for their size.
	for _, j := range joins {
		if err := full.join(src, j); err != nil {
			skip(j.events, err)
		}
	}
	return s
}

// inputs are the report files of a tree, by kind, in path order.
type inputs struct {
	junit, goCover, istanbul, jacoco, pacts, verifications []string
	uncovered                                              string
	goldenMasters                                          bool
	// goMod are the go.mod files, which are no reports: they say where a Go
	// profile's packages are.
	goMod []string
	// goEvents are the events of go test, beside gotestsum's JUnit files.
	goEvents []string
	// sizeFiles holds matched inputs per registered SizeParser.
	sizeFiles [][]string
}

var (
	junitRule    = regexp.MustCompile(`(^|/)target/(surefire|failsafe)-reports/TEST-[^/]+\.xml$|^\.qits-reports/(vitest|go)-[^/]+\.xml$`)
	goEventsRule = regexp.MustCompile(`^\.qits-reports/go-[^/]+\.json$`)
	goCoverRule  = regexp.MustCompile(`^\.qits-reports/go-cover(-[^/]+)?\.out$`)
	istanbulRule = regexp.MustCompile(`^(\.qits-reports/)?coverage/(.+/)?coverage-final\.json$`)
	pactRule     = regexp.MustCompile(`^pacts/[^/]+\.json$`)
	verifyRule   = regexp.MustCompile(`^\.qits-reports/pact-verification/[^/]+\.json$`)
)

// find walks the tree for report files. It does not enter node_modules or
// .git, follows no link, and goes at most maxDepth directories deep. It
// stops at maxEntries entries or maxFiles report files; cut then says so.
func find(fsys fs.FS) (in inputs, cut string) {
	entries, files := 0, 0
	_ = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entries++; entries > maxEntries {
			cut = fmt.Sprintf("the worktree holds more than %d entries; the reports past them are not read", maxEntries)
			return fs.SkipAll
		}
		if d.IsDir() {
			if p != "." && (d.Name() == "node_modules" || d.Name() == ".git" || strings.Count(p, "/") >= maxDepth) {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if d.Name() == "go.mod" && len(in.goMod) < maxModules {
			in.goMod = append(in.goMod, p)
			return nil
		}
		files++
		switch {
		case junitRule.MatchString(p):
			in.junit = append(in.junit, p)
		case goEventsRule.MatchString(p):
			in.goEvents = append(in.goEvents, p)
		case goCoverRule.MatchString(p):
			in.goCover = append(in.goCover, p)
		case istanbulRule.MatchString(p):
			in.istanbul = append(in.istanbul, p)
		case p == ".qits-reports/jacoco.exec":
			in.jacoco = append(in.jacoco, p)
		case pactRule.MatchString(p):
			in.pacts = append(in.pacts, p)
		case verifyRule.MatchString(p):
			in.verifications = append(in.verifications, p)
		case p == "golden-masters/index.json":
			in.goldenMasters = true
		case p == ".qits-reports/uncovered-operations.tsv":
			in.uncovered = p
		default:
			matched := false
			for i, sp := range sizeParsers {
				if sp.Match(p) {
					if in.sizeFiles == nil {
						in.sizeFiles = make([][]string, len(sizeParsers))
					}
					in.sizeFiles[i] = append(in.sizeFiles[i], p)
					matched = true
					break
				}
			}
			if !matched {
				files--
			}
		}
		if files >= maxFiles {
			cut = fmt.Sprintf("the worktree holds %d report files or more; those after %s are not read", maxFiles, p)
			return fs.SkipAll
		}
		return nil
	})
	return in, cut
}

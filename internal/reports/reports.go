// Package reports is the collecting half of the build's `submit reports`
// step (qits-754 in qits-ci, `qits ci report submit` in the CLI): it finds
// the fold's reports in its worktree, reads each, and writes their summary
// into the volume's state/ directory and to its log.
//
// It runs as the build phase's last platform step, also after a failed
// build step: this service's binary (`qits-release-service
// collect-reports`) in a 0-MB step with no token. The sending half is not
// here: this service reads the summary from the step's log and hands it to
// a checkout.Reports, which in the shadow run sends nothing.
//
// As in the CLI, a kind with no inputs is not reported, and a file that
// does not parse is skipped with a warning; a report never changes the
// build's verdict. The step fails only when it is used wrongly (exit 2) or
// cannot write the summary (exit 1).
package reports

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// Command is the binary's command that runs the collection in a step.
const Command = "collect-reports"

// SummaryPrefix starts the log line that carries the summary as JSON; this
// service reads the last such line of the step's log.
const SummaryPrefix = "qits-release-reports: "

// The bounds of the collection.
const (
	// maxFile is the largest report file read (64 MB).
	maxFile = 64 << 20
	// maxDepth is how deep the walk goes for target/*-reports.
	maxDepth = 8
	// maxNames is how many failing tests and uncovered operations are named.
	maxNames = 9
)

// Summary is what the collection found, kind by kind. A nil kind had no
// inputs and is not reported.
type Summary struct {
	TestResults          *Tests     `json:"testResults,omitempty"`
	Coverage             *Coverage  `json:"coverage,omitempty"`
	Contracts            *Contracts `json:"contracts,omitempty"`
	GoldenMasterCoverage *Uncovered `json:"goldenMasterCoverage,omitempty"`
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

var (
	volumeRule = regexp.MustCompile(`^(.+)/(fold|src/[^/]+|auto/[^/]+)$`)
	shaRule    = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// Main collects the reports of the worktree QITS_WORKTREE names, at
// QITS_CI_SHA, writes the summary to <volume>/state/reports/<sha>.json and
// prints it. It answers 0 once the summary is written, 1 when it cannot
// be, 2 when the environment is wrong.
func Main(getenv func(string) string, stdout, stderr io.Writer) int {
	sha := getenv("QITS_CI_SHA")
	if !shaRule.MatchString(sha) {
		fmt.Fprintln(stderr, "qits-release: QITS_CI_SHA is not a commit id")
		return 2
	}
	root, code := tool.Worktree(getenv, stderr)
	if code != 0 {
		return code
	}
	defer root.Close()
	s := Collect(root.FS(), func(w string) { fmt.Fprintln(stderr, "qits-release: warning: "+w) })
	b, _ := json.Marshal(s)
	volume := volumeRule.FindStringSubmatch(getenv("QITS_WORKTREE"))[1]
	if err := write(filepath.Join(volume, "state"), sha, b); err != nil {
		fmt.Fprintln(stderr, "qits-release: the report summary cannot be written to the volume's state:", err)
		return 1
	}
	for _, l := range s.Lines() {
		fmt.Fprintln(stdout, l)
	}
	fmt.Fprintln(stdout, tool.Bound(getenv)+SummaryPrefix+string(b))
	return 0
}

// write puts the summary at state/reports/<sha>.json, inside state as an
// os.Root: a link planted there leads nowhere outside it.
func write(state, sha string, b []byte) error {
	st, err := os.Lstat(state)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return errors.New(state + " is not a directory")
	}
	root, err := os.OpenRoot(state)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.MkdirAll("reports", 0o755); err != nil {
		return err
	}
	tmp := "reports/." + sha + ".json.part"
	if err := root.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return root.Rename(tmp, "reports/"+sha+".json")
}

// Collect reads every report of the tree fsys holds; warn is told each
// file skipped.
func Collect(fsys fs.FS, warn func(string)) Summary {
	var s Summary
	skip := func(p string, err error) {
		s.Warnings++
		warn(p + " is skipped: " + err.Error())
	}
	files := find(fsys)
	tests := Tests{}
	for _, p := range files.junit {
		got, err := readJUnit(fsys, p)
		if err != nil {
			skip(p, err)
			continue
		}
		tests.Files++
		tests.Tests += got.Tests
		tests.Failed += got.Failed
		tests.Skipped += got.Skipped
		for _, n := range got.FailedTests {
			if len(tests.FailedTests) < maxNames {
				tests.FailedTests = append(tests.FailedTests, n)
			}
		}
	}
	if tests.Files > 0 {
		s.TestResults = &tests
	}
	lines := lineSet{}
	measured := false
	for _, p := range files.goCover {
		if err := readGoCover(fsys, p, lines); err != nil {
			skip(p, err)
			continue
		}
		measured = true
	}
	for _, p := range files.istanbul {
		if err := readIstanbul(fsys, p, lines); err != nil {
			skip(p, err)
			continue
		}
		measured = true
	}
	if measured || len(files.jacoco) > 0 {
		c := &Coverage{Unmeasured: files.jacoco}
		for _, hit := range lines {
			c.Lines++
			if hit {
				c.Covered++
			}
		}
		s.Coverage = c
	}
	if s.TestResults != nil {
		c := Contracts{GoldenMasters: files.goldenMasters}
		for _, p := range files.pacts {
			if err := readJSON(fsys, p); err != nil {
				skip(p, err)
				continue
			}
			c.Pacts++
		}
		for _, p := range files.verifications {
			if err := readJSON(fsys, p); err != nil {
				skip(p, err)
				continue
			}
			c.Verifications++
		}
		if c.Pacts > 0 || c.Verifications > 0 || c.GoldenMasters {
			s.Contracts = &c
		}
	}
	if files.uncovered != "" {
		u, err := readUncovered(fsys, files.uncovered, func(w string) { s.Warnings++; warn(w) })
		if err != nil {
			skip(files.uncovered, err)
		} else {
			s.GoldenMasterCoverage = &u
		}
	}
	return s
}

// inputs are the report files of a tree, by kind, in path order.
type inputs struct {
	junit, goCover, istanbul, jacoco, pacts, verifications []string
	uncovered                                              string
	goldenMasters                                          bool
}

var (
	junitRule    = regexp.MustCompile(`(^|/)target/(surefire|failsafe)-reports/TEST-[^/]+\.xml$|^\.qits-reports/(vitest|go)-[^/]+\.xml$`)
	goCoverRule  = regexp.MustCompile(`^\.qits-reports/go-cover(-[^/]+)?\.out$`)
	istanbulRule = regexp.MustCompile(`^(\.qits-reports/)?coverage/(.+/)?coverage-final\.json$`)
	pactRule     = regexp.MustCompile(`^pacts/[^/]+\.json$`)
	verifyRule   = regexp.MustCompile(`^\.qits-reports/pact-verification/[^/]+\.json$`)
)

// find walks the tree for report files. It does not enter node_modules or
// .git, follows no link, and goes at most maxDepth directories deep.
func find(fsys fs.FS) inputs {
	var in inputs
	_ = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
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
		switch {
		case junitRule.MatchString(p):
			in.junit = append(in.junit, p)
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
		}
		return nil
	})
	return in
}

// read reads one report file, at most maxFile bytes.
func read(fsys fs.FS, p string) ([]byte, error) {
	f, err := fsys.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err == nil && len(b) > maxFile {
		err = fmt.Errorf("it is larger than %d MB", maxFile>>20)
	}
	return b, err
}

func readJSON(fsys fs.FS, p string) error {
	b, err := read(fsys, p)
	if err != nil {
		return err
	}
	if !json.Valid(b) {
		return errors.New("it is not JSON")
	}
	return nil
}

// lineSet is every line a profile names, file:line, and whether one hit it.
type lineSet map[string]bool

func (l lineSet) add(file string, from, to int, hit bool) {
	for n := from; n <= to && n-from < 100000; n++ {
		k := fmt.Sprintf("%s:%d", file, n)
		l[k] = l[k] || hit
	}
}

package reports

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// The full report (qits-5225): what the summary only counts, test by test
// and file by file. The step uploads it (upload.go), and the service reads
// it (receive.go). Both keep to the limits below.
const (
	// MaxReport bounds the uploaded JSON, compressed and not (16 MiB). A
	// generated report of 7000 tests, about as many as qits-landing-app has,
	// with 1.5 KB of output each is 11 MB (TestAReportOfALargeRepository).
	MaxReport = 16 << 20
	// fitReport is what the step fits the JSON into: a body gzip cannot
	// shrink grows a little.
	fitReport = MaxReport - 64<<10
	// maxOther bounds the coverage, and each other part beside the tests.
	// qits-landing-app's coverage names 867 files.
	maxOther = 2 << 20
	// MaxTests is how many tests a report holds, seven times qits-landing-app's.
	MaxTests = 50_000
	// maxOutput is what is kept of one test's output, maxText of its
	// message and of its stack trace.
	maxOutput = 64 << 10
	maxText   = 16 << 10
	// maxDuration bounds a test's duration, in milliseconds: a week.
	maxDuration = 7 * 24 * 3600 * 1000
	// maxModules is how many go.mod files are read, of maxModule bytes together.
	maxModules = 1000
	maxModule  = 16 << 20
)

// cutLine stands where n bytes were left out of a text, as in a kept step
// log.
func cutLine(n int) string { return fmt.Sprintf("… [qits-release: %d bytes cut here] …", n) }

// markRoom is more than a cutLine and its line ends take.
const markRoom = 80

// capped keeps a text's beginning and its end, max bytes together, and holds
// little more than that.
type capped struct {
	max        int
	head, tail []byte
	n          int
}

func (c *capped) reset() { c.head, c.tail, c.n = c.head[:0], c.tail[:0], 0 }

func (c *capped) write(b []byte) {
	c.n += len(b)
	fits := min(len(b), c.max-len(c.head))
	c.head, b = append(c.head, b[:fits]...), b[fits:]
	if over := len(b) - c.max; over > 0 {
		b, c.tail = b[over:], c.tail[:0]
	}
	c.tail = append(c.tail, b...)
	if over := len(c.tail) - c.max; over > c.max {
		c.tail = append(c.tail[:0], c.tail[over:]...)
	}
}

// text is what was written, every bearer redacted, with a cutLine where its
// middle was. The words at the cut go too: half a bearer would not be
// recognised as one.
func (c *capped) text() string {
	if c.n <= c.max {
		return tool.Redact(strings.ToValidUTF8(string(c.head), "�"))
	}
	half := (c.max - markRoom) / 2
	end := c.tail
	if len(end) < half {
		end = append(slices.Clone(c.head[len(c.head)-half+len(end):]), end...)
	}
	head := strings.TrimRightFunc(strings.ToValidUTF8(string(c.head[:half]), ""), tool.InBearer)
	tail := strings.TrimLeftFunc(strings.ToValidUTF8(string(end[len(end)-half:]), ""), tool.InBearer)
	return tool.Redact(head) + "\n" + cutLine(c.n-len(head)-len(tail)) + "\n" + tool.Redact(tail)
}

// cut is s as capped keeps it. A text cut before stays as it is.
func cut(s string, max int) string {
	c := capped{max: max}
	c.write([]byte(s))
	return c.text()
}

// label is a name a report gives.
func label(s string) string { return clip(s) }

// Full collects a full report within MaxReport. A nil one collects nothing.
type Full struct {
	// Worktree is the directory the coverage files may name the source
	// files by.
	Worktree string

	report apigen.StepReport
	// size is what the tests take as JSON.
	size int
	// loose are the texts that can still go, by the order in which they go:
	// the output of passed tests, of the others, stack traces, messages.
	loose [4][]int
	// many says there were more than MaxTests.
	many bool
}

// tests is how many tests f holds.
func (f *Full) tests() int {
	if f == nil {
		return 0
	}
	return len(f.report.Tests)
}

// add takes a test, and lets go of texts once the tests are too large.
func (f *Full) add(t apigen.StepReportTest) {
	if f.many = f.many || len(f.report.Tests) == MaxTests; f.many {
		return
	}
	at := len(f.report.Tests)
	f.report.Tests = append(f.report.Tests, t)
	f.size += sizeOf(t)
	f.loosen(at)
	f.fit(fitReport)
}

// loosen lists the texts of the test at that can go.
func (f *Full) loosen(at int) {
	t := f.report.Tests[at]
	kinds := map[int]string{1: t.Output, 2: t.Stack, 3: t.Message}
	if t.Status == apigen.StepReportTestStatusPassed {
		kinds = map[int]string{0: t.Output}
	}
	for kind, text := range kinds {
		if len(text) > markRoom {
			f.loose[kind] = append(f.loose[kind], at)
		}
	}
}

// back drops every test from the nth on: their file did not parse.
func (f *Full) back(n int) {
	for _, t := range f.report.Tests[n:] {
		f.size -= sizeOf(t)
	}
	f.report.Tests = f.report.Tests[:n]
	for kind := range f.loose {
		f.loose[kind] = slices.DeleteFunc(f.loose[kind], func(i int) bool { return i >= n })
	}
}

// fit lets go of texts, the newest first, until the tests take at most
// limit, and says whether they do. The tests themselves stay.
func (f *Full) fit(limit int) bool {
	for kind := range f.loose {
		for f.size > limit && len(f.loose[kind]) > 0 {
			last := len(f.loose[kind]) - 1
			t := &f.report.Tests[f.loose[kind][last]]
			f.loose[kind] = f.loose[kind][:last]
			f.size -= sizeOf(*t)
			text := []*string{&t.Output, &t.Output, &t.Stack, &t.Message}[kind]
			*text = cutLine(len(*text))
			f.size += sizeOf(*t)
		}
	}
	return f.size <= limit
}

// sizeOf is what v takes in the uploaded JSON.
func sizeOf(v any) int {
	var n counter
	_ = encoder(&n).Encode(v)
	return int(n)
}

type counter int

func (c *counter) Write(p []byte) (int, error) { *c += counter(len(p)); return len(p), nil }

// milliseconds reads a JUnit time, in seconds. Surefire writes 1,234.5.
func milliseconds(time string) int64 {
	s, err := strconv.ParseFloat(strings.ReplaceAll(strings.TrimSpace(time), ",", ""), 64)
	if err != nil || !(s > 0) {
		return 0
	}
	return int64(math.Round(min(s*1000, maxDuration)))
}

// coverage takes the lines the profiles name.
func (f *Full) coverage(lines *lineSet, unmeasured []string, moduleOf func(string) string) {
	c := &apigen.StepReportCoverage{Unmeasured: append([]string{}, unmeasured...), Files: []apigen.StepReportCoveredFile{}}
	for name, of := range lines.files {
		file := apigen.StepReportCoveredFile{Path: label(f.path(name, moduleOf)), Lines: int64(len(of)), Covered: 0, Uncovered: [][]int64{}}
		var open []int32
		for n, hit := range of {
			if hit {
				file.Covered++
			} else {
				open = append(open, n)
			}
		}
		slices.Sort(open)
		for i, n := range open {
			if i > 0 && open[i-1] == n-1 {
				file.Uncovered[len(file.Uncovered)-1][1]++
			} else {
				file.Uncovered = append(file.Uncovered, []int64{int64(n), int64(n)})
			}
		}
		c.Files = append(c.Files, file)
	}
	slices.SortFunc(c.Files, func(a, b apigen.StepReportCoveredFile) int { return cmp.Compare(a.Path, b.Path) })
	f.report.Coverage = c
}

// path is a profile's source file as the repository has it, so a later
// reader can hold it to a diff: istanbul names it by its absolute path, a Go
// profile by its package. One of neither stays as it is.
func (f *Full) path(name string, moduleOf func(string) string) string {
	if rest, ok := strings.CutPrefix(name, f.Worktree+"/"); ok && f.Worktree != "" {
		return rest
	}
	return moduleOf(name)
}

// modules answers a Go package's file by the directory of its module.
func modules(fsys fs.FS, files []string) func(string) string {
	src := &source{fsys: fsys, left: maxModule}
	dirs := map[string]string{}
	for _, p := range files {
		if name := moduleName(src, p); name != "" {
			dirs[name] = path.Dir(p)
		}
	}
	return func(name string) string {
		for module := path.Dir(name); module != "." && module != "/"; module = path.Dir(module) {
			if dir, ok := dirs[module]; ok {
				return path.Join(dir, strings.TrimPrefix(name, module+"/"))
			}
		}
		return name
	}
}

// pact and verification are what is read of a pact file and of a
// provider's verification report.
type participant struct {
	Name string `json:"name"`
}

type pact struct{ Consumer, Provider participant }

type verification struct {
	Provider  participant
	Execution []struct{ Consumer participant }
}

func (f *Full) pact(file string, p pact) {
	c := f.contracts()
	c.Pacts = append(c.Pacts, apigen.StepReportPact{File: label(path.Base(file)), Consumer: label(p.Consumer.Name), Provider: label(p.Provider.Name)})
}

func (f *Full) verification(file string, v verification) {
	c := f.contracts()
	consumers := []string{}
	for _, e := range v.Execution {
		if n := label(e.Consumer.Name); !slices.Contains(consumers, n) && len(consumers) < maxModules {
			consumers = append(consumers, n)
		}
	}
	c.Verifications = append(c.Verifications, apigen.StepReportVerification{File: label(path.Base(file)), Provider: label(v.Provider.Name), Consumers: consumers})
}

func (f *Full) contracts() *apigen.StepReportContracts {
	if f.report.Contracts == nil {
		f.report.Contracts = &apigen.StepReportContracts{GoldenMasters: false, Pacts: []apigen.StepReportPact{}, Verifications: []apigen.StepReportVerification{}}
	}
	return f.report.Contracts
}

func (f *Full) sizes(s *apigen.StepReportSizes) {
	f.report.Sizes = s
}

// finish answers the report of the collection that found s, or why there is
// none.
func (f *Full) finish(s Summary) (apigen.StepReport, error) {
	r := &f.report
	r.Warnings = int64(s.Warnings)
	if s.Contracts != nil && s.Contracts.GoldenMasters {
		f.contracts().GoldenMasters = true
	}
	if u := s.GoldenMasterCoverage; u != nil {
		r.GoldenMasterCoverage = &apigen.StepReportUncovered{Operations: int64(u.Operations), First: []string{}}
		for _, name := range u.First {
			r.GoldenMasterCoverage.First = append(r.GoldenMasterCoverage.First, label(name))
		}
	}
	if f.many {
		return *r, fmt.Errorf("the build has more than %d tests", MaxTests)
	}
	tests := r.Tests
	r.Tests = []apigen.StepReportTest{}
	rest := sizeOf(*r)
	if rest > maxOther && r.Sizes != nil {
		// Shrink sizes to keep total non-test payload within maxOther.
		saved := r.Sizes
		r.Sizes = nil
		baseRest := sizeOf(*r)
		r.Sizes = saved
		if room := maxOther - baseRest - 1024; room > 0 {
			shrinkSizesToFit(r.Sizes, room)
			rest = sizeOf(*r)
		}
	}
	if rest > maxOther {
		return *r, fmt.Errorf("its coverage and contracts are larger than %d MiB", maxOther>>20)
	}
	r.Tests = append(r.Tests, tests...)
	if !f.fit(fitReport - rest) {
		return *r, fmt.Errorf("it is larger than %d MiB without any output", MaxReport>>20)
	}
	return *r, nil
}

// encoder writes the uploaded JSON to w.
func encoder(w interface{ Write([]byte) (int, error) }) *json.Encoder {
	e := json.NewEncoder(w)
	e.SetEscapeHTML(false)
	return e
}

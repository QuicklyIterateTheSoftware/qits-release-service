// Package failures reads what failed out of a failed step's log: the
// failing tests with their first error lines, and the compiler errors. A
// request's build gate and the failed step show these, not the log's last
// lines (qits-4026).
//
// It knows the test runners and compilers the platform's archetypes run:
//
//   - gotestsum (=== FAIL: <package> <test>) and go test (--- FAIL: <test>);
//   - go compiler and vet errors (<file>.go:<line>:<col>: ...) and go: errors;
//   - Maven surefire and failsafe (the [ERROR] Failures: and Errors: lists,
//     and <<< FAILURE! or <<< ERROR! blocks) and javac ([ERROR] <file>.java:[l,c]);
//   - vitest (FAIL <file> > <test>, and × in the tree), jest (● <test>) and
//     playwright (1) [project] › <file> › <test>);
//   - tsc (error TS<n>);
//   - node out of its own JavaScript heap (nodeheap.go);
//   - the checks go-service runs before its tests, sqlc and openapigen (checks.go).
//
// Which lines of a Go test are its failed assertion only go test itself knows:
// goerrors.go reads what it marked (qits-5594).
//
// A log in which none of them matches has no failures: the caller keeps the
// log's last lines.
package failures

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/enum"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// Bounds: a summary is read on a request's page, not scrolled.
const (
	// MaxFailures is the most failures a summary keeps; Summary.More counts the rest.
	MaxFailures = 10
	// MaxLines is the most error lines a failure keeps.
	MaxLines = 3
	// MaxLineLength is the longest line kept, in runes; a longer one is cut with "…".
	MaxLineLength = 300
	// MaxOutput is the most bytes a failed test's output keeps; of a longer
	// one its first OutputHead bytes and its last MaxOutput-OutputHead.
	MaxOutput = 16 << 10
	// OutputHead is the part of MaxOutput kept from the output's start.
	OutputHead = 4 << 10
)

// Bounds on the work: the reader runs in the shared pass that ends a step,
// so a huge log must not stall it (as long log reads did, qits-3984). Each
// reader is linear in the lines it reads.
const (
	// MaxRead is the most of a log that is read: its first ReadHead bytes and
	// its last MaxRead-ReadHead bytes, where the runners print their summaries.
	MaxRead = 1 << 20
	// ReadHead is the part of MaxRead read from the log's start.
	ReadHead = 256 << 10
	// MaxSeen is the most distinct failures counted: past it the reading
	// stops, and Summary.More is a lower bound (Summary.Cut).
	MaxSeen = 10 * MaxFailures
	// MaxLookAhead is the most lines read below a heading for its error lines,
	// where nothing marks them. The test's output is read past it.
	MaxLookAhead = 50
)

// Failure is one failing test or one compiler error.
type Failure struct {
	Kind string `json:"kind"`
	// Name is the test (with its package or file where the runner prints
	// it), or the file and line of a compiler error.
	Name string `json:"name"`
	// Lines are its first error lines: an assertion, an exception, a
	// compiler message. Never null.
	Lines []string `json:"lines"`
	// Output is what the runner printed of a failed test, redacted, at most
	// MaxOutput bytes and the line that says what was cut; "" when it printed
	// none. It is not stored with the step, only for a flaky test's ticket.
	Output string `json:"-"`
}

// Summary is what failed in one log.
type Summary struct {
	Failures []Failure `json:"failures"`
	// More counts the failures past MaxFailures.
	More int `json:"more"`
	// Cut: the reading stopped at MaxSeen failures, so More is a lower bound.
	Cut bool `json:"cut,omitempty"`
	// NodeHeap: node ran out of its own JavaScript heap, and neither a test
	// nor the compiler failed: that is why the step failed (qits-5647).
	NodeHeap bool `json:"-"`
}

// Empty reports whether nothing in the log was recognised.
func (s Summary) Empty() bool { return len(s.Failures) == 0 }

// Text is the summary as a step's detail shows it: a heading, then one
// line per failure and its error lines indented below it. Beside failed
// tests an error keeps one line, as a detail has little room. width cuts
// each line (0: MaxLineLength).
func (s Summary) Text(width int) string {
	if s.Empty() {
		return ""
	}
	if width <= 0 {
		width = MaxLineLength
	}
	var b strings.Builder
	b.WriteString(heading(s))
	tests := slices.ContainsFunc(s.Failures, func(f Failure) bool { return f.Kind == apigen.ReleaseStepFailureDtoKindTest.String() })
	for _, f := range s.Failures {
		b.WriteString("\n- " + cut(f.Name, width))
		shown := f.Lines
		if tests && f.Kind == apigen.ReleaseStepFailureDtoKindError.String() && len(shown) > 1 {
			shown = shown[:1]
		}
		for _, l := range shown {
			b.WriteString("\n    " + cut(l, width))
		}
	}
	if s.More > 0 && s.Cut {
		b.WriteString("\n- and at least " + itoa(s.More) + " more")
	} else if s.More > 0 {
		b.WriteString("\n- and " + itoa(s.More) + " more")
	}
	return b.String()
}

// heading counts the failures by kind: "2 tests failed", "1 compiler error".
func heading(s Summary) string {
	count := map[string]int{}
	for _, f := range s.Failures {
		count[f.Kind]++
	}
	var parts []string
	if n := count[apigen.ReleaseStepFailureDtoKindTest.String()]; n > 0 {
		parts = append(parts, plural(n, "test failed", "tests failed"))
	}
	if n := count[apigen.ReleaseStepFailureDtoKindCompile.String()]; n > 0 {
		parts = append(parts, plural(n, "compiler error", "compiler errors"))
	}
	if n := count[apigen.ReleaseStepFailureDtoKindError.String()]; n > 0 {
		parts = append(parts, plural(n, "error", "errors"))
	}
	h := strings.Join(parts, ", ")
	if s.More > 0 {
		h += " (the first " + itoa(len(s.Failures)) + " shown)"
	}
	return h + ":"
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return itoa(n) + " " + many
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var d []byte
	for ; n > 0; n /= 10 {
		d = append([]byte{byte('0' + n%10)}, d...)
	}
	return string(d)
}

// stamp is docker's RFC 3339 timestamp before a line of a lease's log, or the
// time in brackets before a line of an image build's (qits-5234).
var stamp = regexp.MustCompile(`^(?:\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(?:Z|[+-]\d\d:\d\d)|\[\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ\]) `)

// ansi matches the colour and cursor escapes test runners print.
var ansi = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)

// Summarize reads the failures out of a step's log: at most MaxRead bytes
// of it (bounded).
func Summarize(log string) Summary { return SummarizeWith(log, nil) }

// SummarizeWith is Summarize with the failed assertions that go test marked,
// which the log no longer has (DropGoErrors).
func SummarizeWith(log string, marked GoErrors) Summary {
	log = bounded(log)
	lines := strings.Split(strings.ReplaceAll(ansi.ReplaceAllString(log, ""), "\r\n", "\n"), "\n")
	for i, l := range lines {
		lines[i] = shownLine(l)
	}
	var c collector
	// First, so that many failed tests do not push them out of the kept ones.
	broken := checks(lines, &c)
	// A few of a check that did not compile, for the same reason; the others
	// follow the failed tests.
	compilers(broken[:min(len(broken), MaxLines)], &c)
	// gotestsum's summary repeats what go test printed: one of the two.
	if !gotestsum(lines, marked, &c) {
		goTest(lines, &c)
	}
	for _, read := range []func([]string, *collector){maven, vitest, jest, playwright} {
		read(lines, &c)
	}
	// Compiler errors count only when no test failed: a test run that
	// failed does not compile what it did not reach, and a test log can
	// quote a file and line in an assertion. The errors of a check that did not
	// compile stand above the tests, so they are none of a test's.
	if !c.has(apigen.ReleaseStepFailureDtoKindTest.String()) {
		compilers(lines, &c)
		if l := nodeHeapLine(lines); l != "" {
			heap := !c.has(apigen.ReleaseStepFailureDtoKindCompile.String())
			c.add(apigen.ReleaseStepFailureDtoKindError.String(), "node", []string{l})
			s := c.summary()
			s.NodeHeap = heap
			return s
		}
	} else {
		compilers(broken, &c)
	}
	return c.summary()
}

// shownLine is what a line without escapes shows, without its time.
func shownLine(l string) string {
	l = strings.TrimSuffix(l, "\r")
	// A carriage return redraws the line: what is left after the last one shows.
	if j := strings.LastIndexByte(l, '\r'); j >= 0 {
		l = l[j+1:]
	}
	// A lease's own log and an image build's lead each line with its time.
	return stamp.ReplaceAllString(l, "")
}

// bounded is the part of log that is read: all of it up to MaxRead bytes,
// else its first ReadHead bytes and its last bytes, each cut at a line end,
// and inside a longer line where no bearer is cut in two.
func bounded(log string) string {
	if len(log) <= MaxRead {
		return log
	}
	head := log[:ReadHead]
	if i := strings.LastIndexByte(head, '\n'); i >= 0 {
		head = head[:i]
	} else {
		head = strings.TrimRightFunc(head, tool.InBearer)
	}
	tail := log[len(log)-(MaxRead-ReadHead):]
	if i := strings.IndexByte(tail, '\n'); i >= 0 {
		tail = tail[i+1:]
	} else {
		tail = strings.TrimLeftFunc(tail, tool.InBearer)
	}
	return head + "\n" + tail
}

// collector keeps the failures in the order they were found, one per name:
// at most MaxFailures of them, and counts the rest up to MaxSeen.
type collector struct {
	failures []Failure
	byName   map[string]int
	// seen counts the distinct failures found, kept or not.
	seen int
	// tests: a failing test was found, kept or not.
	tests bool
}

// full reports that MaxSeen failures were found: the readers stop.
func (c *collector) full() bool { return c.seen >= MaxSeen }

// add takes a failure. What is kept of it is redacted before it is cut, as half
// a bearer is not recognised as one (qits-5561).
func (c *collector) add(kind, name string, lines []string) {
	name = strings.TrimSpace(name)
	if name == "" || c.full() {
		return
	}
	if c.byName == nil {
		c.byName = map[string]int{}
	}
	kept := []string{}
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		kept = append(kept, l)
		if len(kept) == MaxLines {
			break
		}
	}
	if i, ok := c.byName[name]; ok {
		// A second report of the same failure (a runner's list after its
		// blocks): it replaces the lines only where it has more.
		if i >= 0 && len(kept) > len(c.failures[i].Lines) {
			c.failures[i].Lines = shorten(kept)
		}
		return
	}
	c.seen++
	c.tests = c.tests || kind == apigen.ReleaseStepFailureDtoKindTest.String()
	if len(c.failures) == MaxFailures {
		// Counted, not kept (-1).
		c.byName[name] = -1
		return
	}
	c.byName[name] = len(c.failures)
	c.failures = append(c.failures, Failure{Kind: kind, Name: cut(tool.RedactStart(name), MaxLineLength), Lines: shorten(kept)})
}

// wants says whether the failure name is kept and has no output yet.
func (c *collector) wants(name string) bool {
	i, ok := c.byName[strings.TrimSpace(name)]
	return ok && i >= 0 && c.failures[i].Output == ""
}

// output takes the lines the runner printed of the failed test name.
func (c *collector) output(name string, lines []string) {
	if c.wants(name) {
		c.failures[c.byName[strings.TrimSpace(name)]].Output = excerpt(lines)
	}
}

// excerpt is a test's output as it is kept: redacted before it is cut, as half
// a bearer is not recognised as one.
func excerpt(lines []string) string {
	blank := func(l string) bool { return strings.TrimSpace(l) == "" }
	for len(lines) > 0 && blank(lines[0]) {
		lines = lines[1:]
	}
	for len(lines) > 0 && blank(lines[len(lines)-1]) {
		lines = lines[:len(lines)-1]
	}
	s := tool.Redact(strings.Join(lines, "\n"))
	if len(s) <= MaxOutput {
		return s
	}
	return strings.ToValidUTF8(s[:OutputHead], "") + "\n… [qits-release: " + itoa(len(s)-MaxOutput) + " bytes cut here] …\n" +
		strings.ToValidUTF8(s[len(s)-(MaxOutput-OutputHead):], "")
}

// shorten redacts and cuts each of lines.
func shorten(lines []string) []string {
	for i, l := range lines {
		lines[i] = cut(tool.RedactStart(l), MaxLineLength)
	}
	return lines
}

func (c *collector) has(kind string) bool {
	if kind == apigen.ReleaseStepFailureDtoKindTest.String() && c.tests {
		return true
	}
	for _, f := range c.failures {
		if f.Kind == kind {
			return true
		}
	}
	return false
}

func (c *collector) summary() Summary {
	s := Summary{Failures: c.failures, More: c.seen - len(c.failures), Cut: c.full()}
	if s.Failures == nil {
		s.Failures = []Failure{}
	}
	return s
}

// cut shortens s to n runes, marking the cut with "…".
func cut(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

// --- go ---

var (
	// "=== FAIL: <package> <test> (0.06s)"; no test: the package failed.
	gotestsumFail = regexp.MustCompile(`^=== FAIL: (\S+) (\S*)\s*(?:\(([^)]*)\))?\s*$`)
	gotestsumHead = regexp.MustCompile(`^=== [A-Z]`)
	goTestTimeout = regexp.MustCompile(`^panic: test timed out after \S+`)
	goRunningTest = regexp.MustCompile(`^\s+(\S+)\s+\([^)]*\)\s*$`)
	goTestFail    = regexp.MustCompile(`^(\s*)--- FAIL: (\S+) \(\S+\)\s*$`)
	goTestOther   = regexp.MustCompile(`^\s*(?:--- (?:PASS|SKIP|FAIL)|=== (?:RUN|PAUSE|CONT|NAME))|^(?:PASS|FAIL|ok)(?:\s|$)`)
	// A test's own message: file_test.go:12: message.
	goTestMessage = regexp.MustCompile(`^\s*\S+\.go:\d+: `)
)

// goBlock is what a Go runner printed of one failed test; pkg is "" where the
// runner does not name it.
type goBlock struct {
	goTestID
	body     []string
	unknown  bool
	timedOut bool
	running  []string
}

// goTimeout records the actively running tests reported by a package's timeout
// panic, so collateral (unknown) blocks from parked tests in that package can
// be dropped.
type goTimeout struct {
	running map[string]bool
}

// timeoutRunning reports whether body contains a Go test timeout panic and,
// when present, the test names listed under its "running tests:" section.
func timeoutRunning(body []string) (running []string, timedOut bool) {
	i := slices.IndexFunc(body, goTestTimeout.MatchString)
	if i < 0 {
		return nil, false
	}
	if i+1 < len(body) && strings.TrimSpace(body[i+1]) == "running tests:" {
		for _, l := range body[i+2:] {
			m := goRunningTest.FindStringSubmatch(l)
			if m == nil {
				break
			}
			running = append(running, m[1])
		}
	}
	return running, true
}

func trimBlankLines(lines []string) []string {
	blank := func(l string) bool { return strings.TrimSpace(l) == "" }
	for len(lines) > 0 && blank(lines[0]) {
		lines = lines[1:]
	}
	for len(lines) > 0 && blank(lines[len(lines)-1]) {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func combineOutput(extra, body []string) []string {
	extra = trimBlankLines(extra)
	if len(extra) == 0 {
		return body
	}
	out := make([]string, 0, len(extra)+1+len(body))
	out = append(out, extra...)
	out = append(out, "")
	out = append(out, body...)
	return out
}

// gotestsum reads gotestsum's "=== Failed" section: one block per failing
// test, the test's output below it. A test whose subtest failed is left
// out: the subtest is what failed. A package that did not build is left to
// the compiler errors. When a package times out, collateral (unknown) blocks
// from parked tests in that package are dropped and the timeout is attributed
// to the leaf tests in "running tests:" (or to the package/block itself when
// none are listed). It reports whether the log has the section.
func gotestsum(lines []string, marked GoErrors, c *collector) bool {
	var markedNames map[string]bool
	if len(marked) > 0 {
		markedNames = make(map[string]bool, len(marked))
		for id := range marked {
			markedNames[id.name] = true
		}
	}
	var blocks []goBlock
	timedOut := map[string]*goTimeout{}
	regular, unknowns := 0, 0
	found := false
	for i := 0; i < len(lines) && regular < 2*MaxSeen; i++ {
		if !strings.HasPrefix(lines[i], "=== FAIL: ") {
			continue
		}
		m := gotestsumFail.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		found = true
		b := goBlock{
			goTestID: goTestID{pkg: m[1], name: m[2]},
			unknown:  m[3] == "unknown",
		}
		first := i + 1
		for i+1 < len(lines) && !gotestsumHead.MatchString(lines[i+1]) && lines[i+1] != "DONE" && !strings.HasPrefix(lines[i+1], "DONE ") {
			i++
		}
		b.body = lines[first : i+1]
		b.running, b.timedOut = timeoutRunning(b.body)
		if b.timedOut {
			t := timedOut[b.pkg]
			if t == nil {
				t = &goTimeout{running: map[string]bool{}}
				timedOut[b.pkg] = t
			}
			for _, r := range b.running {
				t.running[r] = true
			}
			regular++
			blocks = append(blocks, b)
			continue
		}
		if b.unknown && b.name != "" {
			hasPanic := slices.ContainsFunc(b.body, goPanic.MatchString)
			if t := timedOut[b.pkg]; t != nil {
				if !t.running[b.name] && !hasPanic && !markedNames[b.name] {
					continue
				}
				regular++
				blocks = append(blocks, b)
				continue
			}
			if hasPanic {
				regular++
				blocks = append(blocks, b)
			} else if unknowns < 2*MaxSeen {
				unknowns++
				blocks = append(blocks, b)
			}
			continue
		}
		regular++
		blocks = append(blocks, b)
	}
	errors := marked.of(blocks)

	kept := make([]goBlock, 0, len(blocks))
	runningBody := map[goTestID][]string{}
	// The tests with a failing subtest, by package and name.
	parents := map[string]bool{}
	for _, b := range blocks {
		if b.timedOut {
			kept = append(kept, b)
			for _, r := range b.running {
				markParents(parents, b.pkg+" ", r)
			}
			if len(b.running) == 0 && b.name != "" {
				markParents(parents, b.pkg+" ", b.name)
			}
			continue
		}
		if b.unknown && b.name != "" {
			if t := timedOut[b.pkg]; t != nil {
				if t.running[b.name] {
					if len(trimBlankLines(runningBody[b.goTestID])) == 0 {
						runningBody[b.goTestID] = b.body
					}
					continue
				}
				if !slices.ContainsFunc(b.body, goPanic.MatchString) && len(errors[b.goTestID]) == 0 {
					continue
				}
			}
		}
		kept = append(kept, b)
		if b.name != "" {
			markParents(parents, b.pkg+" ", b.name)
		}
	}

	for _, b := range kept {
		if b.timedOut && len(b.running) > 0 {
			panicLines := fromPanic(b.body)
			for _, r := range b.running {
				if parents[b.pkg+" "+r] {
					continue
				}
				full := b.pkg + " " + r
				dump := b.body
				if b.name != "" && r != b.name && !strings.HasPrefix(r, b.name+"/") {
					dump = panicLines
				}
				c.add(apigen.ReleaseStepFailureDtoKindTest.String(), full, panicLines)
				c.output(full, combineOutput(runningBody[goTestID{pkg: b.pkg, name: r}], dump))
			}
			continue
		}
		if b.name == "" {
			// The package failed outside a test: it did not build (the
			// compiler errors say why), or its TestMain or init failed.
			if !strings.Contains(strings.Join(b.body, "\n"), "[build failed]") {
				c.add(apigen.ReleaseStepFailureDtoKindTest.String(), b.pkg, fromPanic(b.body))
				c.output(b.pkg, b.body)
			}
			continue
		}
		if !parents[b.pkg+" "+b.name] {
			var own []string
			if b.timedOut {
				own = fromPanic(b.body)
			} else {
				own = errors[b.goTestID]
				if len(own) == 0 {
					own = goMessages(b.body)
				}
			}
			c.add(apigen.ReleaseStepFailureDtoKindTest.String(), b.pkg+" "+b.name, own)
			c.output(b.pkg+" "+b.name, b.body)
		}
	}
	return found
}

// goTest reads plain go test output: --- FAIL: blocks, nested by indent.
func goTest(lines []string, c *collector) {
	var blocks []goBlock
	parents := map[string]bool{}
	for i := 0; i < len(lines) && len(blocks) < 2*MaxSeen; i++ {
		m := goTestFail.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		b := goBlock{goTestID: goTestID{name: m[2]}}
		first := i + 1
		for i+1 < len(lines) && !goTestOther.MatchString(lines[i+1]) {
			i++
		}
		b.body = lines[first : i+1]
		blocks = append(blocks, b)
		markParents(parents, "", b.name)
	}
	for _, b := range blocks {
		if !parents[b.name] {
			c.add(apigen.ReleaseStepFailureDtoKindTest.String(), b.name, goMessages(b.body))
			c.output(b.name, b.body)
		}
	}
}

// markParents marks every test above name (a/b/c: a and a/b) as a parent,
// keyed by prefix and name.
func markParents(parents map[string]bool, prefix, name string) {
	for i := strings.LastIndexByte(name, '/'); i > 0; i = strings.LastIndexByte(name[:i], '/') {
		key := prefix + name[:i]
		if parents[key] {
			return
		}
		parents[key] = true
	}
}

// fromPanic is body from its first panic on, all of it without one.
func fromPanic(body []string) []string {
	return body[max(slices.IndexFunc(body, goPanic.MatchString), 0):]
}

// goMessages are the error lines of a go test that marked none: from its panic
// on, else its message lines (file_test.go:12: ...), which may be log lines,
// else its first lines.
func goMessages(body []string) []string {
	if slices.ContainsFunc(body, goPanic.MatchString) {
		return fromPanic(body)
	}
	body = body[:min(len(body), MaxLookAhead)]
	var msgs []string
	for _, l := range body {
		if goTestMessage.MatchString(l) {
			msgs = append(msgs, l)
		}
	}
	if len(msgs) > 0 {
		return msgs
	}
	return body
}

var (
	goCompile = regexp.MustCompile(`^(?:vet: )?(\S+\.go:\d+(?::\d+)?): (.+)$`)
	goTool    = regexp.MustCompile(`^go: (.+)$`)
	// go: lines that report progress, not an error.
	goToolNote = regexp.MustCompile(`^go: (?:downloading|finding|extracting|added|upgraded|removed|found|creating|to add|warning:)`)
	// tsc: file.ts(12,5): error TS2322: ... or file.ts:12:5 - error TS2322: ...
	tscError = regexp.MustCompile(`^\s*(\S+\.(?:ts|tsx|mts|cts|js|vue))(?:\((\d+,\d+)\)|:(\d+:\d+))\s*[:-]\s*error (TS\d+): (.+)$`)
	// javac through Maven: [ERROR] /path/File.java:[12,5] message, and
	// below it [ERROR]   symbol: ... and [ERROR]   location: ...
	javacError  = regexp.MustCompile(`^\[ERROR\] (?:\S*/)?([^/\s]+\.java):\[(\d+),(\d+)\] (.+)$`)
	javacDetail = regexp.MustCompile(`^\[ERROR\]\s+((?:symbol|location|required|found|reason):.*)$`)
	// Angular's build (esbuild): "✘ [ERROR] TS2322: message [plugin angular-compiler]",
	// the file below it: "    src/app/a.ts:2:8:".
	esbuildError = regexp.MustCompile(`^✘ \[ERROR\] (.+?)(?: \[plugin [^\]]+\])?\s*$`)
	esbuildFile  = regexp.MustCompile(`^\s+(\S+:\d+:\d+):\s*$`)
)

// compilers reads compiler and vet errors and go's own errors.
func compilers(lines []string, c *collector) {
	for i, l := range lines {
		if c.full() {
			return
		}
		switch {
		case tscError.MatchString(l):
			m := tscError.FindStringSubmatch(l)
			c.add(apigen.ReleaseStepFailureDtoKindCompile.String(), m[1]+":"+strings.Replace(m[2], ",", ":", 1)+m[3], []string{m[4] + ": " + m[5]})
		case esbuildError.MatchString(l) && endedByNodeHeap(lines[i+1:]):
			// The compiler died, it found nothing: nodeHeapLine says why.
		case esbuildError.MatchString(l):
			m := esbuildError.FindStringSubmatch(l)
			name := "build"
			for j := i + 1; j < len(lines) && j <= i+3; j++ {
				if f := esbuildFile.FindStringSubmatch(lines[j]); f != nil {
					name = f[1]
					break
				}
			}
			c.add(apigen.ReleaseStepFailureDtoKindCompile.String(), name, []string{m[1]})
		case javacError.MatchString(l):
			m := javacError.FindStringSubmatch(l)
			msg := []string{m[4]}
			for j := i + 1; j < len(lines) && j <= i+MaxLookAhead && javacDetail.MatchString(lines[j]); j++ {
				msg = append(msg, javacDetail.FindStringSubmatch(lines[j])[1])
			}
			c.add(apigen.ReleaseStepFailureDtoKindCompile.String(), m[1]+":"+m[2]+":"+m[3], msg)
		case goCompile.MatchString(l) && !strings.HasPrefix(l, " ") && !strings.HasPrefix(l, "\t"):
			m := goCompile.FindStringSubmatch(l)
			c.add(apigen.ReleaseStepFailureDtoKindCompile.String(), m[1], []string{m[2]})
		case goTool.MatchString(l) && !goToolNote.MatchString(l):
			c.add(apigen.ReleaseStepFailureDtoKindError.String(), "go", []string{goTool.FindStringSubmatch(l)[1]})
		}
	}
}

// --- Maven ---

var (
	// The list surefire prints at the end: [ERROR] Failures: then
	// [ERROR]   Class.method:127 message
	mavenListHead = regexp.MustCompile(`^\[ERROR\] (Failures|Errors):\s*$`)
	mavenListItem = regexp.MustCompile(`^\[ERROR\]   (\S+?)(?::(\d+))?(?: (.*))?$`)
	// A test's block: [ERROR] pkg.Class.method -- Time elapsed: 0.005 s <<< FAILURE!
	// (or the older [ERROR] method(pkg.Class)  Time elapsed: ...).
	mavenBlock    = regexp.MustCompile(`^\[ERROR\] (\S+?)(?:\(([\w.$]+)\))?\s+(?:--\s+)?Time elapsed: .*<<< (?:FAILURE|ERROR)!\s*$`)
	mavenClass    = regexp.MustCompile(`^\[ERROR\] Tests run: .*<<< (?:FAILURE|ERROR)!\s*(?:-- in|-\s+in) (\S+)\s*$`)
	mavenTagged   = regexp.MustCompile(`^\[(?:INFO|WARNING|ERROR|DEBUG)\]`)
	mavenStack    = regexp.MustCompile(`^\s+at |^\s*\.\.\. \d+ more`)
	mavenListNote = regexp.MustCompile(`^\[ERROR\]   (?:Run \d+:|\s)`)
)

// maven reads surefire and failsafe: the list at the end when there is one
// (it has the line and the message), the blocks for their exception lines,
// and a class with no failing method of its own (its set-up failed).
func maven(lines []string, c *collector) {
	listed := map[string]bool{}
	for i := 0; i < len(lines) && !c.full(); i++ {
		if !mavenListHead.MatchString(lines[i]) {
			continue
		}
		for i+1 < len(lines) && strings.HasPrefix(lines[i+1], "[ERROR]   ") {
			i++
			if mavenListNote.MatchString(lines[i]) {
				continue
			}
			m := mavenListItem.FindStringSubmatch(lines[i])
			if m == nil {
				continue
			}
			name := m[1]
			var msg []string
			if strings.TrimSpace(m[3]) != "" {
				msg = append(msg, strings.TrimSpace(m[3]))
			}
			// The message may go on below, untagged.
			for i+1 < len(lines) && !mavenTagged.MatchString(lines[i+1]) && strings.TrimSpace(lines[i+1]) != "" {
				i++
				if len(msg) < MaxLines {
					msg = append(msg, lines[i])
				}
			}
			if m[2] != "" && len(msg) > 0 {
				msg[0] = "line " + m[2] + ": " + msg[0]
			} else if m[2] != "" {
				msg = []string{"line " + m[2]}
			}
			listed[name] = true
			c.add(apigen.ReleaseStepFailureDtoKindTest.String(), name, msg)
		}
	}
	failedClasses := map[string]bool{}
	for i := 0; i < len(lines) && !c.full(); i++ {
		if m := mavenClass.FindStringSubmatch(lines[i]); m != nil {
			failedClasses[m[1]] = true
			continue
		}
		m := mavenBlock.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		name := shortTest(m[1], m[2])
		var body []string
		first := i + 1
		for i+1 < len(lines) && !mavenTagged.MatchString(lines[i+1]) {
			i++
			if len(body) == MaxLines || strings.TrimSpace(lines[i]) == "" || mavenStack.MatchString(lines[i]) {
				continue
			}
			body = append(body, lines[i])
		}
		c.add(apigen.ReleaseStepFailureDtoKindTest.String(), name, body)
		c.output(name, lines[first:i+1])
		delete(failedClasses, classOf(m[1], m[2]))
	}
	// The classes the list names a test of: Class of Class.method.
	listedClasses := map[string]bool{}
	for name := range listed {
		listedClasses[name] = true
		if i := strings.IndexByte(name, '.'); i > 0 {
			listedClasses[name[:i]] = true
		}
	}
	for class := range failedClasses {
		simple := class[strings.LastIndexByte(class, '.')+1:]
		if !listedClasses[simple] && !c.hasPrefix(simple+".") {
			c.add(apigen.ReleaseStepFailureDtoKindTest.String(), simple, []string{"the class failed before its tests ran"})
		}
	}
}

// shortTest is Class.method from the block's pkg.Class.method, or from the
// older method(pkg.Class).
func shortTest(first, class string) string {
	if class != "" {
		return class[strings.LastIndexByte(class, '.')+1:] + "." + first
	}
	parts := strings.Split(first, ".")
	if len(parts) >= 2 {
		return parts[len(parts)-2] + "." + parts[len(parts)-1]
	}
	return first
}

func classOf(first, class string) string {
	if class != "" {
		return class
	}
	if i := strings.LastIndexByte(first, '.'); i > 0 {
		return first[:i]
	}
	return first
}

func (c *collector) hasPrefix(prefix string) bool {
	for _, f := range c.failures {
		if strings.HasPrefix(f.Name, prefix) {
			return true
		}
	}
	return false
}

// --- vitest, jest, playwright ---

var (
	// vitest: " FAIL   project  src/a.spec.ts > Suite > test" (project optional).
	vitestFail = regexp.MustCompile(`^\s*FAIL\s+(.+?)\s*$`)
	// vitest's tree: "    × test name 3719ms" (or ✗ / ✕).
	vitestCross = regexp.MustCompile(`^\s*[×✗✕] (.+?)(?: \d+(?:\.\d+)?m?s)?\s*$`)
	// An error line: AssertionError: ..., Error: ..., TypeError: ...
	jsError = regexp.MustCompile(`^\s*(?:[A-Z]\w*)?(?:Error|Exception)(?: \[\w+\])?: `)
	// Frames and the vitest separators.
	jsNoise = regexp.MustCompile(`^\s*(?:❯|at |⎯|─|\d*\|)|^\s*$`)
	// jest: "  ● Suite › test"
	jestHead = regexp.MustCompile(`^\s*● (.+?)\s*$`)
	// playwright: "  1) [chromium] › a.spec.ts:12:5 › suite › test ─────"
	gap            = regexp.MustCompile(`\s{2,}`)
	jsFile         = regexp.MustCompile(`\.(?:[cm]?[jt]sx?|vue)$`)
	playwrightHead = regexp.MustCompile(`^\s*\d+\) (?:\[[^\]]+\] › )?(.+?)\s*─*\s*$`)
	// What follows the last failed test of a run: vitest's separator or
	// totals, jest's next file or totals, playwright's totals.
	vitestEnd     = regexp.MustCompile(`^\s*⎯⎯⎯|^\s+Test Files  `)
	jestEnd       = regexp.MustCompile(`^(?:PASS |Test Suites: |Summary of all failing tests)`)
	playwrightEnd = regexp.MustCompile(`^  \d+ (?:failed|interrupted|flaky|skipped|did not run|passed)\b`)
)

func vitestHeading(l string) bool {
	m := vitestFail.FindStringSubmatch(l)
	return m != nil && vitestName(m[1]) != ""
}

func jestHeading(l string) bool { return jestHead.MatchString(l) }

func playwrightHeading(l string) bool {
	m := playwrightHead.FindStringSubmatch(l)
	return m != nil && strings.Contains(m[1], " › ")
}

// jsOutput gives the failed test name the lines below its heading, up to the
// next heading or the runner's end.
func (c *collector) jsOutput(name string, rest []string, ends func(string) bool) {
	if !c.wants(name) {
		return
	}
	// vitest prints an error that several tests share once, below all their headings.
	for len(rest) > 0 && vitestHeading(rest[0]) {
		rest = rest[1:]
	}
	end := slices.IndexFunc(rest, ends)
	if end < 0 {
		end = len(rest)
	}
	c.output(name, rest[:end])
}

// vitest reads the FAIL blocks of vitest's failure section; when there are
// none (the run was cut off), the × lines of its tree.
func vitest(lines []string, c *collector) {
	found := false
	for i := 0; i < len(lines) && !c.full(); i++ {
		m := vitestFail.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		name := vitestName(m[1])
		if name == "" {
			continue
		}
		msg := jsErrorLines(lines[i+1:])
		if !strings.Contains(name, " > ") && len(msg) == 0 {
			// A file without an error of its own: jest's heading of the
			// file whose tests follow (● ...).
			continue
		}
		found = true
		c.add(apigen.ReleaseStepFailureDtoKindTest.String(), name, msg)
		c.jsOutput(name, lines[i+1:], func(l string) bool { return vitestHeading(l) || vitestEnd.MatchString(l) })
	}
	if found {
		return
	}
	for _, l := range lines {
		if c.full() {
			return
		}
		if m := vitestCross.FindStringSubmatch(l); m != nil {
			c.add(apigen.ReleaseStepFailureDtoKindTest.String(), m[1], nil)
		}
	}
}

// vitestName is the file and test of a FAIL line: the project label before
// the file is left out. A FAIL that names no file (go's FAIL <package>)
// is no vitest line.
func vitestName(s string) string {
	parts := gap.Split(strings.TrimSpace(s), -1)
	name := parts[len(parts)-1]
	file := name
	if i := strings.Index(name, " > "); i >= 0 {
		file = name[:i]
	}
	file = strings.TrimSpace(strings.SplitN(file, " [", 2)[0])
	if !jsFile.MatchString(file) {
		return ""
	}
	// A file that failed to load: "a.spec.ts [ a.spec.ts ]".
	if i := strings.Index(name, " [ "); i >= 0 && !strings.Contains(name, " > ") {
		name = name[:i]
	}
	return name
}

// jsErrorLines are the error lines that follow a failing test's heading,
// up to the next heading and at most MaxLookAhead lines below it: the first
// Error line and what follows it, frames and separators left out.
func jsErrorLines(rest []string) []string {
	if len(rest) > MaxLookAhead {
		rest = rest[:MaxLookAhead]
	}
	var out []string
	started := false
	for _, l := range rest {
		if vitestHeading(l) || jestHeading(l) {
			break
		}
		if !started {
			if jsError.MatchString(l) {
				started = true
			} else {
				continue
			}
		}
		if jsNoise.MatchString(l) {
			if len(out) > 0 && strings.TrimSpace(l) == "" {
				break
			}
			continue
		}
		out = append(out, l)
		if len(out) == MaxLines {
			break
		}
	}
	return out
}

// jest reads jest's "● Suite › test" blocks.
func jest(lines []string, c *collector) {
	for i := 0; i < len(lines) && !c.full(); i++ {
		m := jestHead.FindStringSubmatch(lines[i])
		if m == nil || strings.HasPrefix(m[1], "Console") {
			continue
		}
		var body []string
		for j := i + 1; j < len(lines) && j <= i+MaxLookAhead && !jestHead.MatchString(lines[j]); j++ {
			l := strings.TrimSpace(lines[j])
			if l == "" || jsNoise.MatchString(lines[j]) || strings.HasPrefix(l, ">") {
				continue
			}
			body = append(body, l)
			if len(body) == MaxLines {
				break
			}
		}
		c.add(apigen.ReleaseStepFailureDtoKindTest.String(), m[1], body)
		c.jsOutput(m[1], lines[i+1:], func(l string) bool { return jestHeading(l) || vitestHeading(l) || jestEnd.MatchString(l) })
	}
}

// playwright reads playwright's numbered failures.
func playwright(lines []string, c *collector) {
	for i := 0; i < len(lines) && !c.full(); i++ {
		if !playwrightHeading(lines[i]) {
			continue
		}
		name := playwrightHead.FindStringSubmatch(lines[i])[1]
		c.add(apigen.ReleaseStepFailureDtoKindTest.String(), name, jsErrorLines(lines[i+1:]))
		c.jsOutput(name, lines[i+1:], func(l string) bool { return playwrightHeading(l) || playwrightEnd.MatchString(l) })
	}
}

// Read is a stored summary (Summary as JSON); a missing or unreadable one
// is empty.
func Read(raw []byte) Summary {
	var s Summary
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &s)
	}
	if s.Failures == nil {
		s.Failures = []Failure{}
	}
	for i := range s.Failures {
		if s.Failures[i].Lines == nil {
			s.Failures[i].Lines = []string{}
		}
	}
	return s
}

// Of is what failed in a step run, for its views: the stored summary's
// failures when the run failed, else none.
func Of(failed bool, raw []byte) []apigen.ReleaseStepFailureDto {
	out := []apigen.ReleaseStepFailureDto{}
	if !failed {
		return out
	}
	for _, f := range Read(raw).Failures {
		out = append(out, apigen.ReleaseStepFailureDto{Kind: enum.Of(apigen.ParseReleaseStepFailureDtoKind, f.Kind), Name: f.Name, Lines: f.Lines})
	}
	return out
}

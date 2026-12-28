package failures

import (
	"regexp"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
)

// The checks go-service's build and test runs before the tests (qits-5543). A
// red one does not end the step, so the passed tests stand below its message.
// What says that one was red is certain: the sentence the script itself prints
// for sqlc, and go run's exit status for openapigen, which prints reports in a
// green check too. TestARedCheckIsReadFromTheScriptsOwnLog of
// internal/archetypes holds the script to these lines.
var (
	// testsBegin is the script's line before the tests of the first module. A
	// line below it may be a test's that quotes the script.
	testsBegin  = "go vet and go test in "
	sqlcBegin   = "sqlc diff and sqlc vet for "
	sqlcStale   = regexp.MustCompile(`^sqlc: (the code generated from (\S+) is stale\b.*)$`)
	sqlcRefused = regexp.MustCompile(`^sqlc: sqlc vet refused (\S+)$`)
	sqlcMissing = regexp.MustCompile(`^sqlc: (this repository has sqlc configs and this step has no sqlc\b.*)$`)
	// openapigenMissing: go.mod does not give the tool.
	openapigenMissing = regexp.MustCompile(`^openapigen: (docs/openapi\.yml needs the openapigen of .*)$`)
	// goPanic is how a Go program that crashed begins to say so, its stacks below.
	goPanic     = regexp.MustCompile(`^(?:panic|fatal error): `)
	goRunFailed = regexp.MustCompile(`^(?:exit status \d+|signal: .+)$`)
	// openapigenReport is the end of a report that refuses nothing; the reasons
	// of a red check stand below the last one.
	openapigenReport = regexp.MustCompile(`^openapigen: (?:technical ids in answers|texts that become an enum): \d`)
)

// checks reads the red checks before the tests. A log without the line that
// begins the tests has none: nothing says whose its lines are.
//
// broken are the compiler errors of a check that did not compile: go run then
// prints them and no exit status.
func checks(lines []string, c *collector) (broken []string) {
	end := 0
	for end < len(lines) && !strings.HasPrefix(lines[end], testsBegin) {
		end++
	}
	if end == len(lines) {
		return nil
	}
	add := func(name string, lines ...string) {
		c.add(apigen.ReleaseStepFailureDtoKindError.String(), name, lines)
	}
	// out is what the current check printed so far.
	var out []string
	for _, l := range lines[:end] {
		l = strings.TrimRight(l, " \t")
		if m := sqlcStale.FindStringSubmatch(l); m != nil {
			add("sqlc diff ("+m[2]+")", append([]string{m[1]}, staleFiles(out)...)...)
		} else if m := sqlcRefused.FindStringSubmatch(l); m != nil {
			add("sqlc vet ("+m[1]+")", lastOf(out)...)
		} else if m := sqlcMissing.FindStringSubmatch(l); m != nil {
			add("sqlc", m[1])
		} else if m := openapigenMissing.FindStringSubmatch(l); m != nil {
			add("openapigen check", append([]string{m[1]}, lastOf(out)...)...)
		} else if goRunFailed.MatchString(l) {
			if why, ok := openapigenWhy(out, l); ok {
				add("openapigen check", why...)
			}
		} else if !strings.HasPrefix(l, sqlcBegin) && !strings.HasPrefix(l, "deployed pacts: ") {
			// sqlc's "# package" heads its errors, and go's notes are progress.
			if l != "" && !strings.HasPrefix(l, "# package") && !goToolNote.MatchString(l) {
				out = append(out, l)
			}
			continue
		}
		out = nil
	}
	for _, l := range out {
		if goCompile.MatchString(l) {
			broken = append(broken, l)
		}
	}
	return broken
}

// openapigenWhy are the reasons in the output of an openapigen that ended with
// status; ok is false when it is another tool's output. A panic is openapigen's:
// nothing else before the tests ends with go run's exit status.
func openapigenWhy(out []string, status string) (why []string, ok bool) {
	for _, l := range out {
		switch {
		case openapigenReport.MatchString(l):
			ok, why = true, nil
		case goPanic.MatchString(l):
			ok = true
			why = append(why, l)
		case strings.HasPrefix(l, "openapigen: "):
			ok = true
			why = append(why, strings.TrimPrefix(l, "openapigen: "))
		default:
			why = append(why, l)
		}
	}
	if len(why) == 0 || strings.HasPrefix(status, "signal: ") {
		why = append(why, status)
	}
	return lastOf(why), ok
}

// lastOf are out's last lines, as a tool prints its reasons last: at most
// MaxLines, the last of them then saying how many stand above. A panic
// is the reason itself, and only its stacks stand below it.
func lastOf(out []string) []string {
	if i := slices.IndexFunc(out, goPanic.MatchString); i >= 0 && i < len(out)-1 {
		return []string{out[i], "(" + itoa(len(out)-1-i) + " more lines below this one in the log)"}
	}
	if len(out) <= MaxLines {
		return out
	}
	n := len(out) - (MaxLines - 1)
	return append(append([]string{}, out[n:]...), "("+itoa(n)+" more lines above these in the log)")
}

// staleFiles are the files sqlc diff would change, as many as there is room for
// below the check's sentence, the last of them then saying how many more there
// are. When it printed no diff, it failed, and its last lines say why.
func staleFiles(out []string) []string {
	var files []string
	for _, l := range out {
		if f, ok := strings.CutPrefix(l, "+++ b/"); ok {
			files = append(files, f)
		}
	}
	if most := MaxLines - 1; len(files) > most {
		files[most-1] += " and " + itoa(len(files)-most) + " more"
		files = files[:most]
	}
	if len(files) > 0 {
		return files
	}
	return lastOf(out)
}

var (
	// passedTest is a line about passed or no tests: gotestsum's and vitest's
	// (✓, ∅), go test's own, and its coverage, jest's file, Maven's class (its
	// start and its count) and Playwright's test.
	passedTest = regexp.MustCompile(`^\s*(?:[✓∅]\s+\S|--- PASS: |ok\s+\d+\s.* › )|^(?:=== (?:RUN|PAUSE|CONT|NAME)\s|PASS$|ok\s+\S+\s+(?:\(cached\)|[\d.]+s)|\?\s+\S+\s+\[no test files\]|coverage: [\d.]+% of statements|PASS\s+\S+\.[cm]?[jt]sx?(?:\s|$)|\[INFO\] Running \S+$|\[(?:INFO|WARNING)\] Tests run: \d+, Failures: 0, Errors: 0,)`)
	// viteBuilt is what vite's build marks with ✓ too.
	viteBuilt = regexp.MustCompile(`^\s*✓\s+(?:built in|\d+ modules? transformed)`)
)

// WithoutPassed is log (at most MaxRead bytes of it, as Summarize reads it)
// without the lines of passed tests, and how many those were.
func WithoutPassed(log string) (rest string, dropped int) {
	var kept []string
	for _, l := range strings.Split(bounded(log), "\n") {
		if shown := shownLine(ansi.ReplaceAllString(l, "")); passedTest.MatchString(shown) && !viteBuilt.MatchString(shown) {
			dropped++
			continue
		}
		kept = append(kept, l)
	}
	return strings.Join(kept, "\n"), dropped
}

// Package testcount counts the tests a step ran from its log, while it runs
// (feature qits-5228): vitest's line per finished file, and the lines the Go
// archetypes' script count-go-tests.sh prints from go test's events. A test
// counts when it ended, a skipped one and a Go subtest too, as the step's
// stored report counts it (internal/reports).
//
// The log is whatever the repository's code printed, so a count is information
// and never a verdict: every number and name kept of it is bounded.
package testcount

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// Prefix starts the lines of count-go-tests.sh. They are for this service
// alone: what is stored of a log leaves them out (Drop).
const Prefix = "qits-release-tests: "

// The bounds of a count.
const (
	// MaxNames is how many failed tests are named, maxName how much of a name
	// is kept, in bytes.
	MaxNames = 20
	maxName  = 300
	// maxNumber is the highest count.
	maxNumber = 10_000_000
	// MaxLine is the longest line read, in bytes.
	MaxLine = 4 << 10
)

// numbers are the tests that ended, and of them those that failed and those
// that were skipped.
type numbers struct{ run, failed, skipped int }

func (n numbers) plus(m numbers) numbers {
	return numbers{min(n.run+m.run, maxNumber), min(n.failed+m.failed, maxNumber), min(n.skipped+m.skipped, maxNumber)}
}

// Tally is the count of a log read so far. It is a value: a copy counts on by
// itself.
type Tally struct {
	// past are vitest's files and the Go modules before module, whose lines
	// each say its count so far.
	past, now numbers
	module    string
	// file is the vitest file whose failed tests the next lines name.
	file  string
	names [MaxNames]string
	named int
}

var (
	colour = regexp.MustCompile("\x1b\\[[0-9;]*m")
	// vitestFile is vitest's line for a finished file, of its default reporter:
	// " ❯ |unit| src/x.spec.ts (80 tests | 2 failed | 1 skipped) 312ms".
	vitestFile = regexp.MustCompile(`^ ([✓√❯×↓]) +(\S.*) \(([0-9]{1,9}) tests?((?: \| [0-9]{1,9} (?:failed|skipped|todo))*)\)(?: |$)`)
	vitestPart = regexp.MustCompile(`([0-9]+) (failed|skipped|todo)`)
	// vitestFailed is a failed test below its file's line.
	vitestFailed = regexp.MustCompile(`^ {3,}× (\S.*?)(?: +[0-9]+ms)?$`)
	goNumbers    = regexp.MustCompile(`^([A-Za-z0-9._-]{1,200}) ([0-9]{1,9}) run, ([0-9]{1,9}) failed, ([0-9]{1,9}) skipped$`)
	goFailed     = regexp.MustCompile(`^[A-Za-z0-9._-]{1,200} failed (\S+) (\S.*)$`)
)

// Read counts the lines of text.
func (t *Tally) Read(text string) {
	for line := range strings.Lines(text) {
		if len(line) <= MaxLine {
			t.line(strings.TrimRight(line, "\r\n"))
		}
	}
}

// Of is the count of a whole log.
func Of(log string) Tally {
	var t Tally
	t.Read(log)
	return t
}

// Failed is how many of the tests counted so far failed.
func (t Tally) Failed() int { return t.past.plus(t.now).failed }

func (t *Tally) line(l string) {
	if own, ok := strings.CutPrefix(l, Prefix); ok {
		t.goLine(own)
		return
	}
	l = colour.ReplaceAllString(l, "")
	if !strings.HasPrefix(l, " ") {
		t.file = ""
		return
	}
	if m := vitestFile.FindStringSubmatch(l); m != nil {
		got := numbers{run: number(m[3])}
		for _, p := range vitestPart.FindAllStringSubmatch(m[4], -1) {
			if p[2] == "failed" {
				got.failed += number(p[1])
			} else {
				got.skipped += number(p[1])
			}
		}
		words := strings.Fields(m[2])
		t.file = ""
		switch {
		case got.failed > 0:
			t.file = words[len(words)-1]
		case got.run == 0 && (m[1] == "❯" || m[1] == "×"):
			// It did not load: the report has a failed test of its name.
			got.run, got.failed = 1, 1
			t.name(words[len(words)-1])
		}
		t.past = t.past.plus(got)
		return
	}
	if t.file == "" {
		return
	}
	if m := vitestFailed.FindStringSubmatch(l); m != nil {
		t.name(t.file + " > " + m[1])
	}
}

func (t *Tally) goLine(l string) {
	if m := goNumbers.FindStringSubmatch(l); m != nil {
		if m[1] != t.module {
			t.past, t.module = t.past.plus(t.now), m[1]
		}
		t.now = numbers{number(m[2]), number(m[3]), number(m[4])}
	} else if m := goFailed.FindStringSubmatch(l); m != nil {
		// The name is as the event has it: a JSON string's inside.
		name := m[2]
		if json.Unmarshal([]byte(`"`+name+`"`), &name) != nil {
			name = m[2]
		}
		// The script cuts a long name. Its length does not tell: a bearer
		// before the cut may be redacted by now, which made it shorter.
		t.name(m[1] + " " + tool.RedactCut(name))
	}
}

func (t *Tally) name(n string) {
	if t.named == MaxNames {
		return
	}
	n = tool.RedactStart(n)
	if len(n) > maxName {
		n = strings.ToValidUTF8(n[:maxName], "") + "…"
	}
	t.names[t.named] = strings.Clone(n)
	t.named++
}

func number(s string) int {
	n, _ := strconv.Atoi(s)
	return min(n, maxNumber)
}

// Drop is log without the lines of count-go-tests.sh.
func Drop(log string) string {
	if !strings.Contains(log, Prefix) {
		return log
	}
	var b strings.Builder
	for line := range strings.Lines(log) {
		if !strings.HasPrefix(line, Prefix) {
			b.WriteString(line)
		}
	}
	return b.String()
}

// Count is a step's count as its row stores it (release_step_run.tests).
type Count struct {
	// Attempt is the attempt it is of.
	Attempt     int32    `json:"attempt"`
	Run         int64    `json:"run"`
	Failed      int64    `json:"failed"`
	Skipped     int64    `json:"skipped"`
	Expected    *int64   `json:"expected"`
	FailedTests []string `json:"failedTests"`
}

// Count is t as attempt's count, each name through clean. ok is false when no
// test was counted.
func (t Tally) Count(attempt int32, expected *int64, clean func(string) string) (c Count, ok bool) {
	n := t.past.plus(t.now)
	c = Count{Attempt: attempt, Run: int64(n.run), Failed: int64(n.failed), Skipped: int64(n.skipped), Expected: expected, FailedTests: []string{}}
	for _, name := range t.names[:t.named] {
		c.FailedTests = append(c.FailedTests, clean(name))
	}
	return c, n.run > 0
}

// Stored is the count of attempt that a step's row stores; nil when it has
// none of it.
func Stored(row []byte, attempt int32) *Count {
	var c Count
	if len(row) == 0 || json.Unmarshal(row, &c) != nil || c.Attempt != attempt {
		return nil
	}
	return &c
}

// View is Stored as the API answers it.
func View(row []byte, attempt int32) *apigen.ReleaseStepTestsDto {
	c := Stored(row, attempt)
	if c == nil {
		return nil
	}
	return &apigen.ReleaseStepTestsDto{Run: c.Run, Failed: c.Failed, Skipped: c.Skipped, Expected: c.Expected, FailedTests: append([]string{}, c.FailedTests...)}
}

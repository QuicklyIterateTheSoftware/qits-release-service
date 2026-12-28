package checkout

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/failures"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// qrels-rr-446, step 513181: the detail named passed tests, not the red check.
func TestAFailureNamesTheRedCheckNotThePassedTests(t *testing.T) {
	raw, err := os.ReadFile("../failures/testdata/go-check.log")
	if err != nil {
		t.Fatal(err)
	}
	log := string(raw)
	note, sum := failureNote(log, nil)
	if want := "; 1 error:\n- openapigen check\n    internal/checkout/usageview.go:17 makes apigen.ReleaseRequestUsageDto without Totals, which docs/openapi.yml requires; name each, a zero value too"; note != want || sum == nil {
		t.Fatalf("%q, want %q", note, want)
	}
	token := "qits_" + "tok_secret123"
	note, sum = failureNote(strings.Replace(log, "without Totals", "without Authorization: Bearer "+token, 1), nil)
	if strings.Contains(note, token) || strings.Contains(sum.Failures[0].Lines[0], token) || !strings.Contains(note, "<redacted>") {
		t.Fatalf("%q", note)
	}

	// A check nobody knows: the last lines that are no passed tests, the very
	// last of them within what a detail keeps.
	note, sum = failureNote(strings.Replace(log, "exit status 1\n", strings.Repeat("a long line of another tool, which goes on and on and on\n", 30)+"newcheck: refused\n", 1), nil)
	d := clip("it exited with 1" + note)
	if sum != nil || strings.Contains(d, "✓") || strings.Contains(d, "∅") || strings.HasSuffix(d, "…") ||
		!strings.HasPrefix(d, "it exited with 1; its log names no failed test or check; its last lines, without those of passed tests:\na long line") ||
		!strings.HasSuffix(d, "\nnewcheck: refused\ngo vet and go test in .\n\nDONE 5730 tests in 542.526s\nqits-release: memory peak 2024 MB") {
		t.Fatalf("%q", d)
	}

	if note, _ := failureNote("✓  a (1s)\n✓  b (1s)\n", nil); note != "; its log names no failed test or check, only passed tests" {
		t.Fatalf("%q", note)
	}
	if note, _ := failureNote("one\ntwo\n", nil); note != "; its log ends:\none\ntwo" {
		t.Fatalf("%q", note)
	}
}

// madeUpJWT has the shape of a JWT; cut before its second dot it is not
// recognised as one.
var madeUpJWT = "eyJ" + strings.Repeat("aB3", 12) + "." + strings.Repeat("Pay1", 60) + "." + strings.Repeat("Sg", 20)

func noToken(t *testing.T, where, text string) {
	t.Helper()
	if text == "" || strings.Contains(text, "eyJ") || strings.Contains(text, "aB3") || strings.Contains(text, "Pay1") || strings.Contains(text, "SgSg") {
		t.Errorf("%s: %d bytes, ending %q", where, len(text), text[max(len(text)-400, 0):])
	}
}

// What is redacted after a cut keeps the part of a token the cut left
// (qits-5561).
func TestATokenAtACutIsRedactedWhole(t *testing.T) {
	pad := strings.Repeat("x ", 100)
	const tests = "go vet and go test in .\n"
	for name, log := range map[string]string{
		"a test's line":  "=== FAIL: p TestA (0.00s)\n    a_test.go:1: " + pad + madeUpJWT + "\n",
		"a test's name":  "=== FAIL: p TestA/" + strings.Repeat("x/", 100) + madeUpJWT + " (0.00s)\n    a_test.go:1: a\n",
		"a check's line": "openapigen: " + pad + madeUpJWT + "\nexit status 1\n" + tests,
	} {
		note, sum := failureNote(log, nil)
		if sum == nil {
			t.Fatalf("%s: nothing found", name)
		}
		noToken(t, name+", the detail", clip("it exited with 1"+note))
		stored := strings.Join(append([]string{sum.Failures[0].Name}, sum.Failures[0].Lines...), "\n")
		noToken(t, name+", stored", stored)
		if !strings.Contains(stored, "<redacted>") {
			t.Errorf("%s: %q", name, stored)
		}
	}

	// One very long line, the cut inside its token.
	after := func(limit int) string { return madeUpJWT + strings.Repeat(" z", (limit-100)/2) }
	noToken(t, "rawTail", redact(rawTail(strings.Repeat("y ", maxLogTail)+after(maxLogTail), maxLogTail)))
	rest, _ := failures.WithoutPassed(strings.Repeat("w ", failures.MaxRead) + after(failures.MaxRead-failures.ReadHead))
	noToken(t, "WithoutPassed, the tail", redact(rest))
	rest, _ = failures.WithoutPassed(strings.Repeat("w", failures.ReadHead-101) + " " + madeUpJWT + strings.Repeat(" z", failures.MaxRead))
	noToken(t, "WithoutPassed, the head", redact(rest))
	var k logKeeper
	k.write(strings.Repeat("w ", (failedLogTail-100)/2) + madeUpJWT)
	k.write(" end\n")
	noToken(t, "logKeeper", k.text())
	if !strings.HasSuffix(k.text(), "\n<redacted> end\n") {
		t.Errorf("logKeeper lost the end of the line: %q", k.text()[len(k.text())-50:])
	}
	// A line with no place to cut is still kept in pieces.
	k = logKeeper{}
	k.write(strings.Repeat("w", 3*failedLogTail) + " end")
	if got := k.text(); len(k.partial) > failedLogTail || !strings.HasSuffix(got, " end") {
		t.Errorf("%d bytes held", len(k.partial))
	}
}

// seekLog is a System with one log, paged by byte offset.
type seekLog struct {
	system.System
	log string
	// opaque: its cursors are no byte offsets. failAt, when set, is the offset
	// from which on no page can be read.
	opaque bool
	failAt int
}

func (s seekLog) Seekable(string) bool { return !s.opaque }

func (s seekLog) LogPage(_ context.Context, _, after string) (system.LogPage, error) {
	from, _ := strconv.Atoi(after)
	if s.failAt > 0 && from >= s.failAt {
		return system.LogPage{}, errors.New("the runner is away")
	}
	rest := s.log[min(from, len(s.log)):]
	if len(rest) <= logPageBytes {
		return system.LogPage{Text: rest}, nil
	}
	return system.LogPage{Text: rest[:logPageBytes], Truncated: true, Next: strconv.Itoa(from + logPageBytes)}, nil
}

// The end of a long log is read by seeking to it. Where the first page there has
// no line end, the second one starts inside the line too, and perhaps inside a
// token (qits-5561).
func TestATokenAtAPageOfALogsEndIsRedactedWhole(t *testing.T) {
	// A token over every page's end, wherever the seek begins.
	unit := madeUpJWT + " "
	sys := seekLog{log: "start\n" + strings.Repeat(unit, 12<<20/len(unit)) + "end"}
	got, err := (&Service{System: sys}).readLog(context.Background(), "a")
	if err != nil || !got.Cut || !strings.HasSuffix(got.Whole, " end") {
		t.Fatalf("%v, cut %v", err, got.Cut)
	}
	noToken(t, "a step's tail", got.Tail)
	noToken(t, "a failed step's log", got.Kept)
	noToken(t, "a step's whole log", got.Whole)
	image, err := readImageLog(context.Background(), sys, "a")
	if err != nil {
		t.Fatal(err)
	}
	noToken(t, "an image build's log", image)
	last, err := lastLogLines(context.Background(), sys, "a", 10)
	if err != nil {
		t.Fatal(err)
	}
	noToken(t, "an image build's last lines", last)
}

// A read that ends early, inside a token, stores no part of it (qits-5561).
func TestATokenWhereAReadStoppedIsRedactedWhole(t *testing.T) {
	const line = "an ordinary line\n"
	// The token starts 150 bytes before the end of the last page read.
	log := func(pages int) string {
		n := pages*logPageBytes - 150
		fill := strings.Repeat(line, n/len(line))
		return strings.Repeat("w", n-len(fill)-1) + "\n" + fill + madeUpJWT + "\n" + strings.Repeat(line, logPageBytes)
	}
	for name, sys := range map[string]seekLog{
		"a later page fails":         {log: log(2), failAt: 2 * logPageBytes},
		"too many pages, no offsets": {log: log(maxLogPages), opaque: true},
	} {
		got, err := (&Service{System: sys}).readLog(context.Background(), "a")
		if (err != nil) != (sys.failAt > 0) {
			t.Fatalf("%s: %v", name, err)
		}
		image, err := readImageLog(context.Background(), sys, "a")
		if (err != nil) != (sys.failAt > 0) {
			t.Fatalf("%s: %v", name, err)
		}
		note, _ := failureNote(got.Whole, nil)
		for where, text := range map[string]string{"the tail": got.Tail, "a failed step's log": got.Kept, "a step's whole log": got.Whole, "an image build's log": image, "the detail": note} {
			noToken(t, name+", "+where, text)
			if !strings.Contains(text, line+"<redacted>") {
				t.Errorf("%s, %s: it ends %q", name, where, text[max(len(text)-200, 0):])
			}
		}
	}
}

package checkout

import (
	"os"
	"strings"
	"testing"
)

// qrels-rr-446, step 513181: the detail named passed tests, not the red check.
func TestAFailureNamesTheRedCheckNotThePassedTests(t *testing.T) {
	raw, err := os.ReadFile("../failures/testdata/go-check.log")
	if err != nil {
		t.Fatal(err)
	}
	log := string(raw)
	note, sum := failureNote(log)
	if want := "; 1 error:\n- openapigen check\n    internal/checkout/usageview.go:17 makes apigen.ReleaseRequestUsageDto without Totals, which docs/openapi.yml requires; name each, a zero value too"; note != want || sum == nil {
		t.Fatalf("%q, want %q", note, want)
	}
	token := "qits_" + "tok_secret123"
	note, sum = failureNote(strings.Replace(log, "without Totals", "without Authorization: Bearer "+token, 1))
	if strings.Contains(note, token) || strings.Contains(sum.Failures[0].Lines[0], token) || !strings.Contains(note, "<redacted>") {
		t.Fatalf("%q", note)
	}

	// A check nobody knows: the last lines that are no passed tests, the very
	// last of them within what a detail keeps.
	note, sum = failureNote(strings.Replace(log, "exit status 1\n", strings.Repeat("a long line of another tool, which goes on and on and on\n", 30)+"newcheck: refused\n", 1))
	d := clip("it exited with 1" + note)
	if sum != nil || strings.Contains(d, "✓") || strings.Contains(d, "∅") || strings.HasSuffix(d, "…") ||
		!strings.HasPrefix(d, "it exited with 1; its log names no failed test or check; its last lines, without those of passed tests:\na long line") ||
		!strings.HasSuffix(d, "\nnewcheck: refused\ngo vet and go test in .\n\nDONE 5730 tests in 542.526s\nqits-release: memory peak 2024 MB") {
		t.Fatalf("%q", d)
	}

	if note, _ := failureNote("✓  a (1s)\n✓  b (1s)\n"); note != "; its log names no failed test or check, only passed tests" {
		t.Fatalf("%q", note)
	}
	if note, _ := failureNote("one\ntwo\n"); note != "; its log ends:\none\ntwo" {
		t.Fatalf("%q", note)
	}
}

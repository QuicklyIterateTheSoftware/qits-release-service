package reports

import (
	"strings"
	"testing"
)

// A bearer in a long name is redacted before the name is cut (qits-5561).
func TestATokenInALongNameIsRedacted(t *testing.T) {
	jwt := "eyJ" + strings.Repeat("aB3", 12) + "." + strings.Repeat("Pay1", 60) + "." + strings.Repeat("Sg", 20)
	name := strings.Repeat("x ", maxName/2-50) + jwt + strings.Repeat(" y", maxName)
	var tests Tests
	tests.count(name, true, false)
	tests.count(name, false, false)
	for _, got := range []string{tests.FailedTests[0], tests.Passed[0], label(name)} {
		if strings.Contains(got, "eyJ") || !strings.Contains(got, "<redacted> y") || !strings.HasSuffix(got, "…") || len(got) > maxName+len("…") {
			t.Fatalf("%q", got)
		}
	}
}

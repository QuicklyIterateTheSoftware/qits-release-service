package checkout

import (
	"fmt"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// mavenLog is a failed Maven build: info lines, then the surefire summary
// and [ERROR] lines, then warn lines after them, warn lines of warnSize
// bytes each.
func mavenLog(info, warn, warnSize int) (log string, errs []string) {
	var b strings.Builder
	for i := range info {
		fmt.Fprintf(&b, "[INFO] Running eu.wohlben.qits.ContractTest%05d %s\n", i, strings.Repeat("i", 60))
	}
	errs = []string{
		"[ERROR] Tests run: 412, Failures: 2, Errors: 0, Skipped: 3",
		"[ERROR] Failures: ",
		"[ERROR]   GoldenRecordingsTest.replays:88 expected:<200> but was:<500>",
		"Tests run: 412, Failures: 2, Errors: 0, Skipped: 3",
		"[INFO] BUILD FAILURE",
		"[ERROR] Failed to execute goal org.apache.maven.plugins:maven-surefire-plugin:3.2.5:test (default-test)",
	}
	for _, l := range errs {
		b.WriteString(l + "\n")
	}
	for i := range warn {
		line := fmt.Sprintf("WARN  [au.com.dius.pact] verification %05d passed with a warning ", i)
		b.WriteString(line + strings.Repeat("w", max(warnSize-len(line)-1, 0)) + "\n")
	}
	return b.String(), errs
}

func keep(log string, page int) string {
	var k logKeeper
	for len(log) > page {
		k.write(log[:page])
		log = log[page:]
	}
	k.write(log)
	return k.text()
}

// A failed Maven build whose error lines and surefire summary sit above a
// thousand trailing warn lines keeps them, and says it was cut
// (qits-3944).
func TestAFailedLogKeepsItsErrorsAboveAWarnTail(t *testing.T) {
	// Small enough to keep whole: nothing is cut, nothing says so.
	log, errs := mavenLog(500, 1000, 120)
	if got := keep(log, 4096); got != log || logCut(got) {
		t.Fatalf("a log under the bound is kept whole: %d of %d bytes", len(got), len(log))
	}
	// Past the bound: 8000 info lines above, a thousand 600-byte warn
	// lines below, more than the tail holds.
	log, errs = mavenLog(8000, 1000, 600)
	got := keep(log, 1<<20)
	if !logCut(got) {
		t.Fatal("a cut log does not say it was cut")
	}
	for _, l := range errs {
		if !strings.Contains(got, "\n"+l+"\n") {
			t.Fatalf("lost %q", l)
		}
	}
	if !strings.HasPrefix(got, "[INFO] Running eu.wohlben.qits.ContractTest00000 ") {
		t.Fatalf("the head is lost: %q", got[:100])
	}
	if !strings.HasSuffix(got, "verification 00999 passed with a warning "+strings.Repeat("w", 600-len("WARN  [au.com.dius.pact] verification 00999 passed with a warning ")-1)+"\n") {
		t.Fatalf("the tail is lost: %q", got[len(got)-100:])
	}
	if len(got) > maxFailedLog+failedLogMarks+4096 {
		t.Fatalf("%d bytes kept", len(got))
	}
	// The cut lines are counted where they were left out: info lines
	// between head and errors, warn lines between errors and tail.
	cuts := cutMark.FindAllString(got, -1)
	if len(cuts) != 2 || !strings.Contains(cuts[0], "lines cut here") {
		t.Fatalf("%q", cuts)
	}
	kept := strings.Count(got, "\n") - len(cuts)
	var n int
	for _, c := range cuts {
		var m int
		fmt.Sscanf(strings.TrimPrefix(c, "… [qits-release: "), "%d", &m)
		n += m
	}
	if want := strings.Count(log, "\n"); kept+n != want {
		t.Fatalf("%d kept + %d cut != %d lines", kept, n, want)
	}
	// The page size of the read changes nothing.
	if again := keep(log, 1000); again != got {
		t.Fatal("the kept log depends on the page size")
	}
}

// A log read only in part says the rest is unread; bearers are redacted.
func TestAFailedLogSaysWhatWasNotRead(t *testing.T) {
	var k logKeeper
	k.write("go test ./...\n--- FAIL: TestX (0.00s)\nqits_tok_secret\nFAIL\tqits/x\t0.1s")
	k.unread = true
	got := k.text()
	if !logCut(got) || strings.Contains(got, "qits_tok_secret") || !strings.Contains(got, "FAIL\tqits/x\t0.1s\n") ||
		!strings.Contains(got, "--- FAIL: TestX") {
		t.Fatalf("%q", got)
	}
	// Output that merely mentions the words is no cut line.
	if logCut("echo '… [qits-release: 3 lines cut here] …'\n") {
		t.Fatal("a quoted cut line reads as a cut")
	}
}

// A worktree is called by an automation's label, else by its name
// (qits-4009).
func TestAWorktreesLabel(t *testing.T) {
	for _, c := range []struct{ kind, name, want string }{
		{apigen.ReleaseWorktreeKindAutomation.String(), "cli-tapes", "CLI tapes"},
		{apigen.ReleaseWorktreeKindAutomation.String(), "no-such-kind", "no-such-kind"},
		{apigen.ReleaseWorktreeKindFold.String(), "rel/ci-rr-1/fold", "rel/ci-rr-1/fold"},
		{apigen.ReleaseWorktreeKindRelease.String(), "2026.1216.1", "2026.1216.1"},
	} {
		if got := worktreeLabel(store.ReleaseWorktree{Kind: c.kind, Name: c.name}); got != c.want {
			t.Errorf("%s %s: %q", c.kind, c.name, got)
		}
	}
}

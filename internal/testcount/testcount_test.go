package testcount

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/tool"
)

func same(s string) string { return s }

func TestVitestIsCountedByFile(t *testing.T) {
	log := strings.Join([]string{
		"> x@1 test",
		" ✓ |unit| src/a.spec.ts (80 tests) 312ms",
		"\x1b[32m ✓\x1b[39m  app (chromium)  src/[slug]/b.spec.ts \x1b[2m(\x1b[22m1 test\x1b[2m)\x1b[22m 12\x1b[2mms\x1b[22m",
		" ❯  app  src/c.spec.ts (7 tests | 2 failed | 1 skipped | 1 todo) 208ms",
		"   ❯ Page (7)",
		"     × fills the form (9 tests) 38ms",
		"     ✓ offers all (3 tests) 37ms",
		"     × says no",
		"",
		"     × is no test's line",
		" ↓ src/d.spec.ts (4 tests | 4 skipped)",
		" ❯ src/broken.spec.ts (0 test)",
		" Test Files  2 failed | 3 passed (5)",
		"      Tests  2 failed | 90 passed (92)",
		" ✓ says (5 tests) and more",
	}, "\r\n")
	want := Count{Attempt: 2, Run: 98, Failed: 3, Skipped: 6, FailedTests: []string{
		"src/c.spec.ts > fills the form (9 tests)", "src/c.spec.ts > says no", "src/broken.spec.ts"}}
	got, ok := Of(log).Count(2, nil, same)
	if !ok || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("counted %+v, want %+v", got, want)
	}
	if _, ok := Of("nothing\n").Count(1, nil, same); ok {
		t.Error("a log without a test has a count")
	}
}

func TestGoModulesAddUp(t *testing.T) {
	log := Prefix + "root 3 run, 0 failed, 0 skipped\n✓  a (1s)\n" + Prefix + "root failed x/a TestA/\\u003cb\\u003e \\\"c\\\"\n" +
		Prefix + "root 9 run, 1 failed, 2 skipped\n" + Prefix + "tool-x 4 run, 0 failed, 1 skipped\n" +
		"  " + Prefix + "root 99 run, 0 failed, 0 skipped\n" + Prefix + "root what\n" + " ✓ web/a.spec.ts (2 tests) 1ms\n"
	got, _ := Of(log).Count(1, nil, same)
	if got.Run != 15 || got.Failed != 1 || got.Skipped != 3 || !slices.Equal(got.FailedTests, []string{`x/a TestA/<b> "c"`}) {
		t.Errorf("counted %+v", got)
	}
	if want := "✓  a (1s)\n  " + Prefix + "root 99 run, 0 failed, 0 skipped\n ✓ web/a.spec.ts (2 tests) 1ms\n"; Drop(log) != want {
		t.Errorf("kept\n%s\nwant\n%s", Drop(log), want)
	}
}

// A repository prints what it likes: numbers and names are bounded.
func TestACountIsBounded(t *testing.T) {
	var b strings.Builder
	for range 50 {
		b.WriteString(" ❯ " + strings.Repeat("y", 500) + " (999999999 tests | 999999999 failed)\n   × " + strings.Repeat("é", 400) + "\n")
	}
	b.WriteString(" ✓ src/a.spec.ts (9999999999999999999999 tests) 1ms\n ✓ " + strings.Repeat("z", 1<<20) + " (1 test) 1ms\n")
	b.WriteString(Prefix + "root 999999999 run, 999999999 failed, 999999999 skipped\n" + Prefix + "root failed a b\xff\\u12\n")
	c, _ := Of(b.String()).Count(1, nil, same)
	if c.Run != maxNumber || c.Failed != maxNumber || c.Skipped != maxNumber || len(c.FailedTests) != MaxNames {
		t.Errorf("counted %d, %d, %d and %d names", c.Run, c.Failed, c.Skipped, len(c.FailedTests))
	}
	for _, n := range c.FailedTests {
		if len(n) > maxName+len("…") {
			t.Errorf("a name of %d bytes", len(n))
		}
	}
	if View([]byte(`{"attempt":1,"run":3}`), 2) != nil || View([]byte("no"), 1) != nil || View(nil, 1) != nil {
		t.Error("another attempt's count is shown")
	}
	if v := View([]byte(`{"attempt":1,"run":3}`), 1); v == nil || v.Run != 3 || v.FailedTests == nil {
		t.Errorf("shown %+v", v)
	}
}

// A bearer in a long name is redacted before the name is cut (qits-5561).
func TestATokenInALongNameIsRedacted(t *testing.T) {
	jwt := "eyJ" + strings.Repeat("aB3", 12) + "." + strings.Repeat("Pay1", 60) + "." + strings.Repeat("Sg", 20)
	c, _ := Of(" ❯ a.spec.ts (2 tests | 1 failed) 1ms\n   × "+strings.Repeat("x ", 100)+jwt+strings.Repeat(" y", 100)+"\n").Count(1, nil, same)
	if len(c.FailedTests) != 1 || strings.Contains(c.FailedTests[0], "eyJ") || !strings.Contains(c.FailedTests[0], "<redacted> y") {
		t.Fatalf("%q", c.FailedTests)
	}
}

// count-go-tests.sh cuts a name at 300 characters, in the step's container and
// before anything redacts it (qits-5561).
func TestATokenInANameTheScriptCutIsRedacted(t *testing.T) {
	jwt := "eyJ" + strings.Repeat("aB3", 12) + "." + strings.Repeat("Pay1", 60) + "." + strings.Repeat("Sg", 20)
	of := func(name string) string {
		t.Helper()
		c, _ := Of(tool.Redact(Prefix+"root failed p "+name[:min(300, len(name))]+"\n")).Count(1, nil, same)
		if len(c.FailedTests) != 1 {
			t.Fatalf("%q", c.FailedTests)
		}
		return c.FailedTests[0]
	}
	for name, want := range map[string]string{
		"TestA/" + strings.Repeat("x/", 60) + jwt: "p TestA/" + strings.Repeat("x/", 60) + "<redacted>",
		// The first one is whole and redacted in the log already.
		"TestA/eyJhead.payload.sig/" + jwt: "p TestA/<redacted>/<redacted>",
		// No token: a name that fills maxName with its package stays whole, and
		// one that fills the script's 300 loses no more than maxName leaves out.
		"TestKeyJson/" + strings.Repeat("y", 286): "p TestKeyJson/" + strings.Repeat("y", 286),
		"TestKeyJson/" + strings.Repeat("y", 288): "p TestKeyJson/" + strings.Repeat("y", 286) + "…",
	} {
		if got := of(name); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

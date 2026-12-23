package origins

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// env is a getenv over a map.
func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

// The command checks the worktree QITS_WORKTREE names and answers 0, 1 or
// 2; a link out of the worktree is not followed out of it.
func TestMainChecksTheWorktree(t *testing.T) {
	volume := t.TempDir()
	fold := filepath.Join(volume, "fold")
	outside := filepath.Join(volume, "outside")
	for _, d := range []string{fold, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p, s string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(vars map[string]string) (int, string, string) {
		var out, errs bytes.Buffer
		code := Main(env(vars), &out, &errs)
		return code, out.String(), errs.String()
	}
	good := map[string]string{"QITS_WORKTREE": fold, "QITS_DOMAIN": "example.org"}

	write(filepath.Join(fold, "package-lock.json"), npmClean)
	if code, out, _ := run(good); code != 0 || !strings.Contains(out, "1 lockfile(s) read") {
		t.Fatalf("a clean worktree: %d %q", code, out)
	}
	write(filepath.Join(fold, "package-lock.json"), npmBad)
	if code, _, errs := run(good); code != 1 || !strings.Contains(errs, "registry.npmjs.org") {
		t.Fatalf("a foreign origin: %d %q", code, errs)
	}
	// The step's module prefix names the sources' registry (qits-4826).
	write(filepath.Join(fold, "package-lock.json"), strings.ReplaceAll(npmClean, "registry.qits.example.org", "registry.qits.sources.example"))
	if code, _, errs := run(good); code != 1 || !strings.Contains(errs, "registry.qits.sources.example") {
		t.Fatalf("the sources' registry, untold: %d %q", code, errs)
	}
	told := map[string]string{"QITS_WORKTREE": fold, "QITS_DOMAIN": "example.org", "QITS_GO_MODULE_PREFIX": "qits.sources.example"}
	if code, _, errs := run(told); code != 0 {
		t.Fatalf("the sources' registry, told: %d %q", code, errs)
	}
	// A link to a lockfile outside the worktree is refused, not read.
	write(filepath.Join(fold, "package-lock.json"), npmClean)
	write(filepath.Join(outside, "package-lock.json"), npmBad)
	if err := os.Symlink(outside, filepath.Join(fold, "web")); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := run(good); code != 1 || !strings.Contains(errs, "web: a link that cannot be followed") {
		t.Fatalf("a link out of the worktree: %d %q", code, errs)
	}
	for name, vars := range map[string]map[string]string{
		"no worktree":    {"QITS_DOMAIN": "example.org"},
		"not a worktree": {"QITS_WORKTREE": volume + "/other", "QITS_DOMAIN": "example.org"},
		"not clean":      {"QITS_WORKTREE": volume + "/x/../fold", "QITS_DOMAIN": "example.org"},
	} {
		if code, _, errs := run(vars); code != 2 || !strings.Contains(errs, "not a worktree") {
			t.Fatalf("%s: %d %q", name, code, errs)
		}
	}
	if code, _, errs := run(map[string]string{"QITS_WORKTREE": volume + "/src/gone-1a2b", "QITS_DOMAIN": "example.org"}); code != 1 ||
		!strings.Contains(errs, "cannot be opened") {
		t.Fatalf("a missing worktree: %d %q", code, errs)
	}
	if code, _, errs := run(map[string]string{"QITS_WORKTREE": fold}); code != 1 || !strings.Contains(errs, "no QITS_DOMAIN") {
		t.Fatalf("no domain: %d %q", code, errs)
	}
}

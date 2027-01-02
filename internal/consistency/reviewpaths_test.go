package consistency

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReleaseRequestsRefusal(t *testing.T) {
	cases := []struct {
		name        string
		raw         string
		wantChecked bool
		wantSub     string
	}{
		{"empty file", "", false, ""},
		{"manual-review only", "manual-review: true\n", false, ""},
		{"review-paths null", "review-paths: null\n", false, ""},
		{"review-paths empty list", "review-paths: []\n", false, ""},
		{"valid review-paths", "review-paths:\n  - internal/policy/\n  - cmd/secrets.go\n", true, ""},
		{"malformed yaml", "manual-review: [\n", false, "does not parse"},
		{"non-mapping yaml", "- internal/policy/\n", false, "does not parse"},
		{"wrong type string", "review-paths: internal/policy/\n", false, "list of strings"},
		{"non-string item", "review-paths:\n  - 42\n", false, "must be a string"},
		{"glob wildcard", "review-paths:\n  - internal/policy/*\n", false, "not supported"},
		{"leading slash", "review-paths:\n  - /internal/policy/\n", false, "repo-relative"},
		{"dotdot segment", "review-paths:\n  - internal/../policy/\n", false, "`.` or `..`"},
		{"backslash", "review-paths:\n  - internal\\policy\n", false, "backslash"},
		{"whitespace", "review-paths:\n  - \" internal/policy/\"\n", false, "whitespace"},
		{"double slash", "review-paths:\n  - internal//policy/\n", false, "empty path segments"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			checked, refusal := ReleaseRequestsRefusal([]byte(c.raw))
			if checked != c.wantChecked {
				t.Fatalf("checked=%v, want %v (refusal=%q)", checked, c.wantChecked, refusal)
			}
			if c.wantSub == "" {
				if refusal != "" {
					t.Fatalf("unexpected refusal: %q", refusal)
				}
				return
			}
			if !strings.Contains(refusal, ReleaseRequestsPath) || !strings.Contains(refusal, c.wantSub) {
				t.Fatalf("refusal=%q, want path %q and substring %q", refusal, ReleaseRequestsPath, c.wantSub)
			}
		})
	}
}

func TestMainReleaseRequestsValidation(t *testing.T) {
	volume := t.TempDir()
	fold := filepath.Join(volume, "fold")
	write := func(rel string, b []byte) {
		t.Helper()
		p := filepath.Join(fold, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	vars := map[string]string{"QITS_WORKTREE": fold, "QITS_CI_REPO_NAME": repo}
	run := func() (int, string, string) {
		var out, errs bytes.Buffer
		code := Main(func(k string) string { return vars[k] }, &out, &errs)
		return code, out.String(), errs.String()
	}

	write(ReleasePath, release("qits/foo", ""))

	// Absent .config/qits/release-requests.yml: skips cleanly with no output change.
	if code, out, errs := run(); code != 0 || strings.Contains(out, "review-paths") || errs != "" {
		t.Fatalf("absent: code=%d out=%q errs=%q", code, out, errs)
	}

	// Present without review-paths: passes cleanly without logging review-paths.
	write(ReleaseRequestsPath, []byte("manual-review: true\n"))
	if code, out, errs := run(); code != 0 || strings.Contains(out, "review-paths") || errs != "" {
		t.Fatalf("manual-review only: code=%d out=%q errs=%q", code, out, errs)
	}

	// Valid review-paths: passes and logs confirmation line.
	write(ReleaseRequestsPath, []byte("review-paths:\n  - internal/policy/\n  - internal/secrets.go\n"))
	if code, out, errs := run(); code != 0 || !strings.Contains(out, "qits-release: release-requests.yml review-paths is valid\n") || errs != "" {
		t.Fatalf("valid review-paths: code=%d out=%q errs=%q", code, out, errs)
	}

	// Malformed YAML: refused naming .config/qits/release-requests.yml.
	write(ReleaseRequestsPath, []byte("review-paths: [\n"))
	if code, _, errs := run(); code != 1 || !strings.Contains(errs, "this fold is refused:") ||
		!strings.Contains(errs, ReleaseRequestsPath) || !strings.Contains(errs, "does not parse") {
		t.Fatalf("malformed yaml: code=%d errs=%q", code, errs)
	}

	// Invalid entry (glob wildcard): refused naming .config/qits/release-requests.yml and specific error.
	write(ReleaseRequestsPath, []byte("review-paths:\n  - internal/policy/*\n"))
	if code, _, errs := run(); code != 1 || !strings.Contains(errs, "this fold is refused:") ||
		!strings.Contains(errs, ReleaseRequestsPath) || !strings.Contains(errs, "not supported") {
		t.Fatalf("glob wildcard: code=%d errs=%q", code, errs)
	}

	// Wrong type: refused.
	write(ReleaseRequestsPath, []byte("review-paths: internal/policy/\n"))
	if code, _, errs := run(); code != 1 || !strings.Contains(errs, ReleaseRequestsPath) || !strings.Contains(errs, "list of strings") {
		t.Fatalf("wrong type: code=%d errs=%q", code, errs)
	}

	// Symlink escaping worktree: refused as unreadable.
	outside := filepath.Join(volume, "outside.yml")
	if err := os.WriteFile(outside, []byte("review-paths:\n  - internal/policy/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(fold, ReleaseRequestsPath)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(fold, ReleaseRequestsPath)); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := run(); code != 1 || !strings.Contains(errs, "cannot read the fold") {
		t.Fatalf("symlink escape: code=%d errs=%q", code, errs)
	}
}

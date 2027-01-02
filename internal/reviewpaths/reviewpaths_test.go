package reviewpaths

import (
	"slices"
	"strings"
	"testing"
)

func TestParseAbsentAndEmpty(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"empty file", ""},
		{"comments only", "# release-requests settings\n"},
		{"null document", "null\n"},
		{"tilde document", "~\n"},
		{"empty mapping", "{}\n"},
		{"absent review-paths", "manual-review: true\nfeature_freeze: 2\n"},
		{"null review-paths", "review-paths: null\n"},
		{"empty value review-paths", "review-paths:\n"},
		{"empty list review-paths", "review-paths: []\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := Parse([]byte(c.raw))
			if res.ParseErr != nil || res.ReviewPathsErr != nil {
				t.Fatalf("unexpected error: parse=%v reviewPaths=%v", res.ParseErr, res.ReviewPathsErr)
			}
			if len(res.ReviewPaths) != 0 {
				t.Fatalf("got %v, want empty", res.ReviewPaths)
			}
		})
	}
	if res := Parse([]byte("manual-review: true\n")); !res.ManualReview {
		t.Fatal("expected ManualReview=true")
	}
	if res := Parse([]byte("manual-review: false\n")); res.ManualReview {
		t.Fatal("expected ManualReview=false")
	}
}

func TestParseValidAndDeduplicatesPreservingOrder(t *testing.T) {
	raw := `
manual-review: false
review-paths:
  - internal/policy/
  - internal/policy/secrets.go
  - internal/policy/
  - .config/qits/release-requests.yml
  - cmd/server
  - internal/policy/secrets.go
`
	res := Parse([]byte(raw))
	if res.ParseErr != nil || res.ReviewPathsErr != nil {
		t.Fatalf("unexpected error: parse=%v reviewPaths=%v", res.ParseErr, res.ReviewPathsErr)
	}
	want := []string{
		"internal/policy/",
		"internal/policy/secrets.go",
		".config/qits/release-requests.yml",
		"cmd/server",
	}
	if !slices.Equal(res.ReviewPaths, want) {
		t.Fatalf("got %q, want %q", res.ReviewPaths, want)
	}
}

func TestParseMalformedYAML(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"unclosed flow sequence", "manual-review: [\n"},
		{"top-level sequence", "- internal/policy/\n"},
		{"top-level string", "internal/policy/\n"},
		{"top-level number", "42\n"},
		{"top-level bool", "true\n"},
		{"bad indentation", "review-paths:\n  - a\n - b\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := Parse([]byte(c.raw))
			if res.ParseErr == nil {
				t.Fatalf("expected ParseErr for %q, got %+v", c.raw, res)
			}
		})
	}
}

func TestParseInvalidTypes(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		wantSub string
	}{
		{"scalar string", "review-paths: internal/policy/\n", "list of strings"},
		{"mapping", "review-paths:\n  a: b\n", "list of strings"},
		{"bool", "review-paths: true\n", "list of strings"},
		{"number", "review-paths: 123\n", "list of strings"},
		{"non-string null element", "review-paths:\n  - null\n", "must be a string"},
		{"non-string bool element", "review-paths:\n  - true\n", "must be a string"},
		{"non-string int element", "review-paths:\n  - 42\n", "must be a string"},
		{"non-string float element", "review-paths:\n  - 3.14\n", "must be a string"},
		{"non-string map element", "review-paths:\n  - path: internal/policy/\n", "must be a string"},
		{"non-string list element", "review-paths:\n  - [internal/policy/]\n", "must be a string"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := Parse([]byte(c.raw))
			if res.ParseErr != nil {
				t.Fatalf("unexpected ParseErr: %v", res.ParseErr)
			}
			if res.ReviewPathsErr == nil || !strings.Contains(res.ReviewPathsErr.Error(), c.wantSub) {
				t.Fatalf("got ReviewPathsErr=%v, want substring %q", res.ReviewPathsErr, c.wantSub)
			}
		})
	}
}

func TestParseInvalidEntries(t *testing.T) {
	cases := []struct {
		name    string
		entry   string
		wantSub string
	}{
		{"empty string", `""`, "empty"},
		{"spaces only", `"   "`, "whitespace"},
		{"leading space", `" internal/policy/"`, "whitespace"},
		{"trailing space", `"internal/policy/ "`, "whitespace"},
		{"leading tab", `"\tinternal/policy/"`, "control"},
		{"embedded NUL", `"internal/policy\x00/a.go"`, "control"},
		{"embedded CR", `"internal/policy\r/a.go"`, "control"},
		{"embedded LF", `"internal/policy\n/a.go"`, "control"},
		{"backslash", `"internal\\policy\\acl.go"`, "backslash"},
		{"root slash", `"/"`, "repo-relative"},
		{"leading slash", `"/internal/policy/"`, "repo-relative"},
		{"double slash middle", `"internal//policy"`, "empty path segments"},
		{"double slash trailing", `"internal/policy//"`, "empty path segments"},
		{"dot", `"."`, "`.` or `..`"},
		{"dot slash", `"./"`, "`.` or `..`"},
		{"leading dot slash", `"./internal/policy"`, "`.` or `..`"},
		{"middle dot segment", `"internal/./policy"`, "`.` or `..`"},
		{"trailing dot segment", `"internal/."`, "`.` or `..`"},
		{"dotdot", `".."`, "`.` or `..`"},
		{"leading dotdot", `"../policy"`, "`.` or `..`"},
		{"middle dotdot", `"internal/../policy"`, "`.` or `..`"},
		{"trailing dotdot", `"internal/.."`, "`.` or `..`"},
		{"glob star", `"internal/policy/*"`, "not supported"},
		{"glob doublestar", `"internal/**/*.go"`, "not supported"},
		{"glob question", `"internal/policy/?.go"`, "not supported"},
		{"glob open bracket", `"internal/policy/[a-z].go"`, "not supported"},
		{"glob close bracket", `"internal/policy/a].go"`, "not supported"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			raw := "review-paths:\n  - " + c.entry + "\n"
			res := Parse([]byte(raw))
			if res.ParseErr != nil {
				t.Fatalf("unexpected ParseErr for %s: %v", raw, res.ParseErr)
			}
			if res.ReviewPathsErr == nil || !strings.Contains(res.ReviewPathsErr.Error(), c.wantSub) {
				t.Fatalf("entry %s: got err=%v, want substring %q", c.entry, res.ReviewPathsErr, c.wantSub)
			}
		})
	}
}

func TestEffectivePaths(t *testing.T) {
	if got := EffectivePaths(nil); got != nil {
		t.Fatalf("nil: got %v, want nil", got)
	}
	if got := EffectivePaths([]string{}); got != nil {
		t.Fatalf("empty: got %v, want nil", got)
	}
	got := EffectivePaths([]string{"internal/policy/"})
	want := []string{"internal/policy/", FilePath}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	// Already includes FilePath: do not duplicate.
	got2 := EffectivePaths([]string{FilePath, "internal/policy/"})
	want2 := []string{FilePath, "internal/policy/"}
	if !slices.Equal(got2, want2) {
		t.Fatalf("got %q, want %q", got2, want2)
	}
}

func TestMatchBoundarySemantics(t *testing.T) {
	cases := []struct {
		entry string
		path  string
		want  bool
	}{
		// Directory prefix (trailing /): matches children only.
		{"internal/policy/", "internal/policy/acl.go", true},
		{"internal/policy/", "internal/policy/sub/x.go", true},
		{"internal/policy/", "internal/policy", false},
		{"internal/policy/", "internal/policy.go", false},
		{"internal/policy/", "internal/policy2/acl.go", false},
		{"internal/policy/", "other/internal/policy/acl.go", false},

		// Exact file or directory boundary (no trailing /).
		{"internal/policy", "internal/policy", true},
		{"internal/policy", "internal/policy/acl.go", true},
		{"internal/policy", "internal/policy/sub/x.go", true},
		{"internal/policy", "internal/policy.go", false},
		{"internal/policy", "internal/policy2/acl.go", false},

		// Exact file entry.
		{"internal/policy/secrets.go", "internal/policy/secrets.go", true},
		{"internal/policy/secrets.go", "internal/policy/secrets.go.bak", false},
		{"internal/policy/secrets.go", "internal/policy/other.go", false},

		// Implicitly protected settings file.
		{FilePath, FilePath, true},
		{FilePath, ".config/qits/release.yml", false},
		{FilePath, ".config/qits/release-requests.yml.bak", false},
	}
	for _, c := range cases {
		if got := Match(c.entry, c.path); got != c.want {
			t.Errorf("Match(%q, %q) = %v, want %v", c.entry, c.path, got, c.want)
		}
	}

	entries := []string{"internal/policy/", "cmd/secret.go"}
	if !Matches(entries, "internal/policy/a.go") || !Matches(entries, "cmd/secret.go") {
		t.Fatal("Matches missed matching path")
	}
	if Matches(entries, "internal/policy2/a.go") || Matches(entries, "cmd/secret.go.txt") {
		t.Fatal("Matches matched non-matching path")
	}
}

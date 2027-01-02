package requests

import (
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/reviewpaths"
)

// A change under .config/qits/ is the same item only when its path, modes and
// blobs are, before and after; what the rest of the fold changes and the order
// of the list do not matter (qits-5125).
func TestConfigItems(t *testing.T) {
	change := func(path, kind, from, to string) githost.FileChange {
		f := githost.FileChange{Path: path, ChangeType: kind}
		if from != "" {
			f.OldSha, f.OldMode = &from, ptr("100644")
		}
		if to != "" {
			f.NewSha, f.NewMode = &to, ptr("100644")
		}
		return f
	}
	of := func(files ...githost.FileChange) []string { return configItems(githost.Changes{Files: files}) }
	a, b := configDir+"a.yml", configDir+"b.yml"
	base := of(change(a, "MODIFIED", "1", "2"), change(b, "DELETED", "3", ""))
	if len(base) != 2 || !strings.HasPrefix(base[0], a+" ") || len(base[0]) != len(a)+65 {
		t.Fatalf("%q", base)
	}
	if got := of(change("x", "ADDED", "", "9"), change(b, "DELETED", "3", ""), change(a, "MODIFIED", "1", "2")); !slices.Equal(got, []string{base[1], base[0]}) {
		t.Fatal("a file elsewhere or the order made it another change")
	}
	if got := of(change("x", "ADDED", "", "9")); got == nil || len(got) != 0 {
		t.Fatalf("no change there reads %q", got)
	}
	executable := change(a, "MODIFIED", "1", "2")
	executable.NewMode = ptr("100755")
	movedOut := change("docs/a.yml", "RENAMED", "1", "1")
	movedOut.OldPath = &a
	for name, got := range map[string][]string{
		"another result": of(change(a, "MODIFIED", "1", "4")),
		"another base":   of(change(a, "MODIFIED", "0", "2")),
		"another mode":   of(executable),
		"a move out":     of(movedOut),
	} {
		if len(got) != 1 || got[0] == base[0] {
			t.Errorf("%s reads %q", name, got)
		}
	}
	// What cannot be compared has no known items.
	for name, c := range map[string]githost.Changes{
		"cut off":       {Truncated: true, Files: []githost.FileChange{change(a, "MODIFIED", "1", "2")}},
		"no new blob":   {Files: []githost.FileChange{change(a, "MODIFIED", "1", "")}},
		"no old blob":   {Files: []githost.FileChange{change(a, "MODIFIED", "", "2")}},
		"no added blob": {Files: []githost.FileChange{change(a, "ADDED", "", "")}},
	} {
		if got := configItems(c); got != nil {
			t.Errorf("%s has the items %q", name, got)
		}
	}
}

// changeItems hashes every matching FileChange (including renames, deletes, and
// mode changes) and returns nil when truncated or missing a required blob SHA.
func TestChangeItems(t *testing.T) {
	change := func(path, kind, from, to string) githost.FileChange {
		f := githost.FileChange{Path: path, ChangeType: kind}
		if from != "" {
			f.OldSha, f.OldMode = &from, ptr("100644")
		}
		if to != "" {
			f.NewSha, f.NewMode = &to, ptr("100644")
		}
		return f
	}
	entries := reviewpaths.EffectivePaths([]string{"internal/policy/", "cmd/secrets.go"})
	match := func(f githost.FileChange) bool {
		return reviewpaths.Matches(entries, f.Path) || f.OldPath != nil && reviewpaths.Matches(entries, *f.OldPath)
	}
	of := func(files ...githost.FileChange) []string {
		return changeItems(githost.Changes{Files: files}, match)
	}

	acl := "internal/policy/acl.go"
	sec := "cmd/secrets.go"
	base := of(
		change(acl, "MODIFIED", "111", "222"),
		change(sec, "ADDED", "", "333"),
		change("internal/policy2/ignored.go", "ADDED", "", "444"),
	)
	if len(base) != 2 || !strings.HasPrefix(base[0], acl+" ") || !strings.HasPrefix(base[1], sec+" ") {
		t.Fatalf("unexpected items: %q", base)
	}
	// Unrelated files and order do not change hashes.
	if got := of(change("README.md", "MODIFIED", "a", "b"), change(sec, "ADDED", "", "333"), change(acl, "MODIFIED", "111", "222")); !slices.Equal(got, []string{base[1], base[0]}) {
		t.Fatalf("unrelated file changed items: got %q", got)
	}
	// No matching files -> empty non-nil slice.
	if got := of(change("internal/policy2/x.go", "ADDED", "", "999")); got == nil || len(got) != 0 {
		t.Fatalf("no matching files read %#v", got)
	}
	// Rename out of protected path matches via OldPath; mode/blob/delete changes produce different hashes.
	renameOut := change("docs/acl.go", "RENAMED", "111", "111")
	renameOut.OldPath = &acl
	renameIn := change(acl, "RENAMED", "111", "111")
	renameIn.OldPath = ptr("docs/acl.go")
	modeChanged := change(acl, "MODIFIED", "111", "222")
	modeChanged.NewMode = ptr("100755")
	deleted := change(acl, "DELETED", "111", "")
	for name, got := range map[string][]string{
		"rename out":   of(renameOut),
		"rename in":    of(renameIn),
		"mode changed": of(modeChanged),
		"deleted":      of(deleted),
		"blob changed": of(change(acl, "MODIFIED", "111", "999")),
	} {
		if len(got) != 1 || got[0] == base[0] {
			t.Errorf("%s: got %q", name, got)
		}
	}
	// Missing blob SHA or truncation returns nil.
	for name, c := range map[string]githost.Changes{
		"truncated":      {Truncated: true, Files: []githost.FileChange{change(acl, "MODIFIED", "111", "222")}},
		"missing oldSha": {Files: []githost.FileChange{change(acl, "MODIFIED", "", "222")}},
		"missing newSha": {Files: []githost.FileChange{change(acl, "MODIFIED", "111", "")}},
		"missing delSha": {Files: []githost.FileChange{change(acl, "DELETED", "", "")}},
		"missing addSha": {Files: []githost.FileChange{change(acl, "ADDED", "", "")}},
	} {
		if got := changeItems(c, match); got != nil {
			t.Errorf("%s: got %q, want nil", name, got)
		}
	}
	// Non-matching file with missing SHA does not poison matching items.
	if got := of(change("README.md", "MODIFIED", "", ""), change(acl, "MODIFIED", "111", "222")); !slices.Equal(got, []string{base[0]}) {
		t.Fatalf("unmatched missing SHA poisoned items: %q", got)
	}
}

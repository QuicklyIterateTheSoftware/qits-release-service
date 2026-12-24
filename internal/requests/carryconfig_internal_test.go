package requests

import (
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/githost"
)

// Two folds' changes under .config/qits/ are the same only when every path,
// mode and blob is, before and after; what the rest of the fold changes and
// the order of the list do not matter (qits-5125).
func TestConfigContent(t *testing.T) {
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
	of := func(files ...githost.FileChange) string {
		return text(configContent(githost.Changes{Files: files}))
	}
	a, b := configDir+"a.yml", configDir+"b.yml"
	base := of(change(a, "MODIFIED", "1", "2"), change(b, "DELETED", "3", ""))
	if len(base) != 64 {
		t.Fatalf("%q", base)
	}
	if got := of(change("x", "ADDED", "", "9"), change(b, "DELETED", "3", ""), change(a, "MODIFIED", "1", "2")); got != base {
		t.Fatal("a file elsewhere or the order made it another change")
	}
	executable := change(a, "MODIFIED", "1", "2")
	executable.NewMode = ptr("100755")
	movedOut := change("docs/a.yml", "RENAMED", "1", "1")
	movedOut.OldPath = &a
	for name, got := range map[string]string{
		"another result":   of(change(a, "MODIFIED", "1", "4"), change(b, "DELETED", "3", "")),
		"another base":     of(change(a, "MODIFIED", "0", "2"), change(b, "DELETED", "3", "")),
		"one change fewer": of(change(a, "MODIFIED", "1", "2")),
		"another mode":     of(executable, change(b, "DELETED", "3", "")),
		"a move out":       of(movedOut),
	} {
		if got == base || got == "" {
			t.Errorf("%s reads %q", name, got)
		}
	}
	// What cannot be compared has no content.
	for name, c := range map[string]githost.Changes{
		"cut off":       {Truncated: true, Files: []githost.FileChange{change(a, "MODIFIED", "1", "2")}},
		"no new blob":   {Files: []githost.FileChange{change(a, "MODIFIED", "1", "")}},
		"no old blob":   {Files: []githost.FileChange{change(a, "MODIFIED", "", "2")}},
		"no added blob": {Files: []githost.FileChange{change(a, "ADDED", "", "")}},
	} {
		if got := configContent(c); got != nil {
			t.Errorf("%s has the content %s", name, *got)
		}
	}
}

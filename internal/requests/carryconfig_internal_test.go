package requests

import (
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/githost"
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

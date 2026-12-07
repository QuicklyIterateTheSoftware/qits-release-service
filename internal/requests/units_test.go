package requests

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// A conflict sentence names the first conflicting source and at most five
// paths; an answer with no paths still says what happened.
func TestConflictSentence(t *testing.T) {
	if got := conflictSentence([]byte(`not json`)); got != "The sources do not fold: the githost answered a merge conflict." {
		t.Fatal(got)
	}
	raw := `{"conflicts": [`
	for i := range 7 {
		if i > 0 {
			raw += ","
		}
		raw += `{"path": "f` + string(rune('0'+i)) + `", "head": "refs/heads/ticket/x-1"}`
	}
	raw += `]}`
	want := "The sources do not fold: ticket/x-1 conflicts with the sources before it in f0, f1, f2, f3, f4, …."
	if got := conflictSentence([]byte(raw)); got != want {
		t.Fatalf("%q", got)
	}
}

// A long githost error is cut to 1000 bytes and marked so.
func TestClip(t *testing.T) {
	if got := clip("short"); got != "short" {
		t.Fatal(got)
	}
	if got := clip(strings.Repeat("x", 1001)); len(got) != 1000+len("…") || !strings.HasSuffix(got, "…") {
		t.Fatalf("%d", len(got))
	}
}

// A request's priority is its most urgent source's; with none known it is
// MEDIUM.
func TestPriorityOfSources(t *testing.T) {
	src := func(p ...string) []store.ReleaseRequestSource {
		var out []store.ReleaseRequestSource
		for _, x := range p {
			out = append(out, store.ReleaseRequestSource{Priority: x})
		}
		return out
	}
	cases := []struct {
		sources []store.ReleaseRequestSource
		want    string
	}{
		{nil, "MEDIUM"},
		{src("URGENT"), "MEDIUM"},
		{src("LOWEST", "URGENT"), "LOWEST"},
		{src("LOW", "BLOCKING", "HIGH"), "BLOCKING"},
	}
	for _, c := range cases {
		if got := priorityOfSources(c.sources); got != c.want {
			t.Errorf("%v: %s", c.sources, got)
		}
	}
}

// Each source gets the commit the githost folded for it: a skipped source
// none, a lone effective source the fold's own sha, and parents that do
// not match the sources name nothing.
func TestHeadsOf(t *testing.T) {
	branches := []string{"main", "ticket/x-1"}
	shaOf := func(h []head) string {
		var out []string
		for _, x := range h {
			s := ""
			if x.SHA != nil {
				s = *x.SHA
			}
			out = append(out, x.Branch+"="+s)
		}
		return strings.Join(out, ",")
	}
	cases := []struct {
		res  githost.MergeResult
		want string
	}{
		{githost.MergeResult{SHA: "f", Parents: []string{"m", "t"}}, "main=m,ticket/x-1=t"},
		{githost.MergeResult{SHA: "f", Skipped: []string{"refs/heads/main"}}, "main=,ticket/x-1=f"},
		{githost.MergeResult{SHA: "f", Parents: []string{"m", "t", "u"}}, "main=,ticket/x-1="},
		{githost.MergeResult{}, "main=,ticket/x-1="},
	}
	for _, c := range cases {
		if got := shaOf(headsOf(branches, c.res)); got != c.want {
			t.Errorf("%+v: %s", c.res, got)
		}
	}
}

// Only a branch that names a work item counts toward the freeze, and never
// main or an automation's branch.
func TestCounts(t *testing.T) {
	for branch, want := range map[string]bool{
		"ticket/qits-1": true, "qits-1-fix": true, "main": false,
		"maintenance/qits-1": false, "docs": false, "feature/v2-3x": false,
	} {
		if got := counts(branch, "main"); got != want {
			t.Errorf("%s: %v", branch, got)
		}
	}
}

// A threshold is an integer from 0 to 20; anything else is an error, and
// a document without the key is no threshold.
func TestParseFreeze(t *testing.T) {
	key := func(doc map[string]any) any { return doc["feature_freeze"] }
	cases := []struct {
		doc  string
		n    int
		ok   bool
		fail bool
	}{
		{"feature_freeze: 0\n", 0, true, false},
		{"feature_freeze: 20\n", 20, true, false},
		{"other: 1\n", 0, false, false},
		{"", 0, false, false},
		{"feature_freeze: -1\n", 0, false, true},
		{"feature_freeze: 21\n", 0, false, true},
		{"feature_freeze: three\n", 0, false, true},
		{"feature_freeze: [1\n", 0, false, true},
	}
	for _, c := range cases {
		n, ok, err := parseFreeze(c.doc, key)
		if n != c.n || ok != c.ok || (err != nil) != c.fail {
			t.Errorf("%q: %d %v %v", c.doc, n, ok, err)
		}
	}
}

// A blank branch is covered by no git_refs.
func TestABlankBranchIsNotCovered(t *testing.T) {
	c := Caller{Roles: []string{roleAgent}, Project: "p1", GitRefs: []string{"refs/heads/*"}}
	if c.coversBranch("  ") {
		t.Fatal("a blank branch is covered")
	}
	if err := c.admit(ruleOpen, "p1", " "); err == nil || err.Error() == "" {
		t.Fatalf("a refusal says why: %v", err)
	}
}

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
		if got := shaOf(headsOf(branches, []string{"refs/heads/main", "refs/heads/ticket/x-1"}, c.res)); got != c.want {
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

// manual-deploy is absent, null or false (off), or a non-empty single-line
// string of at most 120 runes (on); broken YAML or any other value is an error.
func TestParseManualDeploy(t *testing.T) {
	cases := []struct {
		doc    string
		reason string
		on     bool
		fail   bool
	}{
		{"", "", false, false},
		{"# comment\n", "", false, false},
		{"manual-review: true\n", "", false, false},
		{"manual-deploy:\n", "", false, false},
		{"manual-deploy: null\n", "", false, false},
		{"manual-deploy: false\n", "", false, false},
		{"manual-deploy: \"  stops deployer  \"\n", "stops deployer", true, false},
		{"manual-deploy: \"" + strings.Repeat("ä", 120) + "\"\n", strings.Repeat("ä", 120), true, false},
		{"manual-deploy: true\n", "", false, true},
		{"manual-deploy: \"\"\n", "", false, true},
		{"manual-deploy: \"   \"\n", "", false, true},
		{"manual-deploy: \"a\\nb\"\n", "", false, true},
		{"manual-deploy: \"a\\rb\"\n", "", false, true},
		{"manual-deploy: \"" + strings.Repeat("a", 121) + "\"\n", "", false, true},
		{"manual-deploy: \"" + strings.Repeat("ä", 121) + "\"\n", "", false, true},
		{"manual-deploy: 123\n", "", false, true},
		{"manual-deploy: [a]\n", "", false, true},
		{"manual-deploy: {a: b}\n", "", false, true},
		{"manual-deploy: [\n", "", false, true},
		{"- a\n- b\n", "", false, true},
	}
	for _, c := range cases {
		reason, on, err := parseManualDeploy(c.doc)
		if reason != c.reason || on != c.on || (err != nil) != c.fail {
			t.Errorf("%q: got (%q, %v, %v), want (%q, %v, fail=%v)", c.doc, reason, on, err, c.reason, c.on, c.fail)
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

// A pinned gap of the Java original, kept on purpose: approving lifts the
// approver's own decline only when the decline was recorded under the same
// name. ReleaseRequests.java:2993-2998 compares previous.actor with the
// actor's name and never with its aliases, so a person who declined as
// their subject and approves as their principal (or the other way round)
// does not lift their decline. Change this only together with the Java
// rule, or when the owner rules the gap closed.
func TestLiftsOwnDeclineComparesTheNameAloneAsJavaDoes(t *testing.T) {
	by := func(actor, decision string) decided {
		return decided{ReleaseApproval: store.ReleaseApproval{Actor: actor, Decision: decision}}
	}
	declined := []decided{by("alice", DecisionApproved), by("alice", DecisionDeclined)}
	a := approver{name: "alice", aliases: []string{"sub-1234"}}
	if !liftsOwnDecline(declined, a.name) {
		t.Fatal("the newest decision under the name is a decline, and approving lifts it")
	}
	if liftsOwnDecline(append(declined, by("alice", DecisionApproved)), a.name) {
		t.Fatal("an approval after the decline is the newest decision")
	}
	// The gap: the decline was recorded under an alias of the same approver.
	underAlias := []decided{by("sub-1234", DecisionDeclined)}
	if liftsOwnDecline(underAlias, a.name) {
		t.Fatal("the Java rule (ReleaseRequests.java:2993-2998) compares the name alone; an alias's decline is not lifted")
	}
	if liftsOwnDecline(nil, a.name) {
		t.Fatal("no decision lifts nothing")
	}
}

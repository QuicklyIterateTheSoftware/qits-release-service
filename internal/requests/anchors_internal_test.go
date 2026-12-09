package requests

import (
	"slices"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/events"
)

// remap follows an anchor through a file's hunks: lines before and after
// every hunk shift by the hunks before them, a hunk that touches the
// range makes it outdated and leaves it where it was.
func TestRemap(t *testing.T) {
	for _, c := range []struct {
		name         string
		start, end   int
		hunks        []hunk
		wantS, wantE int
		wantOutdated bool
	}{
		{"no hunk: a pure rename keeps the lines", 10, 12, nil, 10, 12, false},
		{"a hunk after the range moves nothing", 10, 12, []hunk{{20, 2, 20, 5}}, 10, 12, false},
		{"a hunk right after the range moves nothing", 10, 12, []hunk{{13, 1, 13, 3}}, 10, 12, false},
		{"lines added before shift down", 10, 12, []hunk{{3, 1, 3, 4}}, 13, 15, false},
		{"lines removed before shift up", 10, 12, []hunk{{3, 4, 3, 1}}, 7, 9, false},
		{"a hunk right before the range shifts", 10, 12, []hunk{{8, 2, 8, 3}}, 11, 13, false},
		{"an insertion before shifts", 10, 12, []hunk{{4, 0, 5, 2}}, 12, 14, false},
		{"an insertion right before the first line shifts", 10, 12, []hunk{{9, 0, 10, 1}}, 11, 13, false},
		{"an insertion after the last line moves nothing", 10, 12, []hunk{{12, 0, 13, 2}}, 10, 12, false},
		{"an insertion between the lines is an edit", 10, 12, []hunk{{10, 0, 11, 1}}, 10, 12, true},
		{"a pure deletion before shifts", 10, 12, []hunk{{2, 3, 1, 0}}, 7, 9, false},
		{"several hunks before add up", 10, 12, []hunk{{1, 1, 1, 3}, {5, 2, 7, 1}}, 11, 13, false},
		{"hunks before and after: only those before count", 10, 12, []hunk{{1, 0, 2, 2}, {30, 1, 32, 9}}, 12, 14, false},
		{"a hunk overlapping the first line", 10, 12, []hunk{{9, 2, 9, 2}}, 10, 12, true},
		{"a hunk overlapping the last line", 10, 12, []hunk{{12, 3, 12, 1}}, 10, 12, true},
		{"a hunk inside the range", 10, 20, []hunk{{14, 1, 14, 1}}, 10, 20, true},
		{"a hunk around the range", 10, 12, []hunk{{5, 20, 5, 2}}, 10, 12, true},
		{"one line, edited", 7, 7, []hunk{{7, 1, 7, 1}}, 7, 7, true},
		{"one line, a shift and then an edit", 7, 7, []hunk{{1, 0, 2, 1}, {7, 1, 8, 1}}, 7, 7, true},
		{"a deleted file's one hunk covers everything", 1, 3, []hunk{{1, 40, 0, 0}}, 1, 3, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, e, out := remap(c.start, c.end, c.hunks)
			if s != c.wantS || e != c.wantE || out != c.wantOutdated {
				t.Fatalf("remap(%d, %d) = %d, %d, %v; want %d, %d, %v", c.start, c.end, s, e, out, c.wantS, c.wantE, c.wantOutdated)
			}
		})
	}
}

// parseHunks reads every hunk header; a count left out is 1.
func TestParseHunks(t *testing.T) {
	diff := "diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -3,2 +3,4 @@ func f() {\n-a\n+b\n@@ -10 +12 @@\n-c\n+d\n@@ -20,0 +23,2 @@\n+e\n+f\n" +
		"not @@ -1 +1 @@ a header\n"
	got := parseHunks(diff)
	want := []hunk{{3, 2, 3, 4}, {10, 1, 12, 1}, {20, 0, 23, 2}}
	if !slices.Equal(got, want) {
		t.Fatalf("%+v", got)
	}
	if parseHunks("") != nil || parseHunks("Binary files differ") != nil {
		t.Fatal("hunks out of nothing")
	}
}

// touches: a hunk's new side writes one of the lines, or deletes inside
// the range.
func TestTouches(t *testing.T) {
	for _, c := range []struct {
		hunks []hunk
		want  bool
	}{
		{nil, false},
		{[]hunk{{1, 0, 1, 3}}, false}, // lines 1-3, before 5-8
		{[]hunk{{1, 0, 1, 5}}, true},  // 1-5 reaches 5
		{[]hunk{{1, 0, 8, 2}}, true},  // 8-9
		{[]hunk{{1, 0, 9, 2}}, false}, // 9-10, after
		{[]hunk{{6, 2, 6, 0}}, true},  // a deletion after line 6
		{[]hunk{{9, 2, 8, 0}}, false}, // a deletion after line 8, the last
		{[]hunk{{1, 2, 4, 0}}, false}, // a deletion before
	} {
		if got := touches(5, 8, c.hunks); got != c.want {
			t.Errorf("touches(5, 8, %+v) = %v", c.hunks, got)
		}
	}
}

// Who is told: each principal once with every rule that names it, the
// author never; a mention counts only when it names a principal literally.
func TestRecipientsOf(t *testing.T) {
	known := []string{"Alice", "tok-workspace-agent-7", "bob"}
	branches := []events.AnchorBranch{
		{Branch: "ticket/qits-1", AddedBy: "tok-workspace-agent-7", WorkQualifiedID: "qits-1"},
		{Branch: "ticket/qits-2", AddedBy: "alice", WorkQualifiedID: "qits-2"},
		{Branch: "fix", AddedBy: "tok-project-agent-3"},
	}
	got := recipientsOf("bob", "tok-workspace-agent-7", []string{"alice", "bob", "alice", "tok-workspace-agent-9"},
		[]string{"alice", "desk", "reviewer", "tok-workspace-agent-9", "bob"}, known, branches)
	// alice is a participant spelt in lower case; the mention matches the
	// known "Alice" without case and is merges into alice's entry.
	want := []events.Recipient{
		{Principal: "tok-workspace-agent-7", Rules: []string{RuleStarter, RuleAnchor}},
		{Principal: "alice", Rules: []string{RuleParticipant, RuleMention}},
		{Principal: "tok-workspace-agent-9", Rules: []string{RuleParticipant, RuleMention}},
		{Principal: "tok-project-agent-3", Rules: []string{RuleAnchor}},
	}
	if len(got) != len(want) {
		t.Fatalf("%+v", got)
	}
	for i := range want {
		if got[i].Principal != want[i].Principal || !slices.Equal(got[i].Rules, want[i].Rules) {
			t.Fatalf("%d: %+v, want %+v", i, got[i], want[i])
		}
	}
	// The starter writing alone tells nobody.
	if got := recipientsOf("s", "s", nil, nil, nil, nil); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}

// workOf reads the work item of ticket/ and epic/ branches only.
func TestWorkOf(t *testing.T) {
	for branch, want := range map[string]string{
		"ticket/qits-3639": "qits-3639", "epic/qits-12/part": "qits-12", "ticket/qits-ci-service-rr-12": "",
		"feature/qits-1": "", "ticket/": "", "main": "", "ticket/no-number": "",
		"ticket/qits-3639-verify": "qits-3639", "epic/qits-12-part/x": "qits-12", "ticket/qits-ci-service-rr-12-x": "",
	} {
		if got := workOf(branch); got != want {
			t.Errorf("workOf(%q) = %q, want %q", branch, got, want)
		}
	}
}

func TestExcerptAndLines(t *testing.T) {
	long := ""
	for range 300 {
		long += "ü"
	}
	if e := excerpt(long); len([]rune(e)) != 200 {
		t.Fatalf("%d", len([]rune(e)))
	}
	for content, n := range map[string]int{"": 0, "a": 1, "a\n": 1, "a\nb": 2, "a\nb\n": 2, "\n\n": 2} {
		if got := lineCount(content); got != n {
			t.Errorf("lineCount(%q) = %d", content, got)
		}
	}
}

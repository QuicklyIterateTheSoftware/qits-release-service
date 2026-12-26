package requests

import (
	"reflect"
	"testing"
)

// The added lines of a diff are counted by its hunks' headers: a line of a
// hunk that reads like a header is none, and the mark of a missing line end
// is no line.
func TestAddedLines(t *testing.T) {
	for name, c := range map[string]struct {
		diff string
		want [][]int64
	}{
		"nothing":                  {"", nil},
		"a rename without an edit": {"diff --git a/a b/b\nsimilarity index 100%\nrename from a\nrename to b\n", nil},
		"a new file":               {"--- /dev/null\n+++ b/a\n@@ -0,0 +1,3 @@\n+a\n+\n+c\n", [][]int64{{1, 3}}},
		"a deletion":               {"--- a/a\n+++ b/a\n@@ -3,2 +2,0 @@ f\n-a\n-b\n", nil},
		"two hunks and texts like headers": {"--- a/a\n+++ b/a\n@@ -2,4 +2,5 @@ f\n x\n--- a\n+++ b\n+@@ -1 +9 @@\n y\n z\n@@ -20 +21 @@\n-o\n\\ No newline at end of file\n+n\n\\ No newline at end of file\n",
			[][]int64{{3, 4}, {21, 21}}},
		"changes with a line between": {"@@ -1,3 +1,4 @@\n+a\n b\n-c\n+d\n e\n", [][]int64{{1, 1}, {3, 3}}},
	} {
		if got := addedLines(c.diff); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

func TestOverlap(t *testing.T) {
	got := overlap([][]int64{{1, 3}, {5}, {}, {5, 9}, {12, 12}, {20, 30}}, [][]int64{{2, 6}, {8, 8}, {13, 19}, {25, 40}})
	if want := [][]int64{{2, 3}, {5, 6}, {8, 8}, {25, 30}}; !reflect.DeepEqual(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
	if got := overlap(nil, nil); got == nil || len(got) != 0 {
		t.Errorf("%v", got)
	}
}

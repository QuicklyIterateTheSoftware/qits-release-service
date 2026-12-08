package requests

import (
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/release"
)

// Two plans edit the same files when their paths match one for one.
func TestSameEdits(t *testing.T) {
	a := release.Plan{Edits: []release.Edit{{Path: "pom.xml"}}}
	if !sameEdits(a, release.Plan{Edits: []release.Edit{{Path: "pom.xml", SHA256: "x"}}}) {
		t.Fatal("the same paths")
	}
	if sameEdits(a, release.Plan{}) || sameEdits(a, release.Plan{Edits: []release.Edit{{Path: "package.json"}}}) {
		t.Fatal("other paths")
	}
}

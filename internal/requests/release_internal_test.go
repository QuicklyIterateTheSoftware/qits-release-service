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
	// Generated docs/release-notes/<version>/* edits are ignored so version
	// restamps between PLANNED and CUTTING never fail sameEdits (qits-6230).
	withNotes := release.Plan{Edits: []release.Edit{
		{Path: "docs/release-notes/2027.102.120000/CHANGELOG.md"},
		{Path: "docs/release-notes/2027.102.120000/meta.json"},
		{Path: "pom.xml"},
	}}
	if !sameEdits(a, withNotes) || !sameEdits(withNotes, a) {
		t.Fatal("docs/release-notes/ edits should be ignored by sameEdits")
	}
}

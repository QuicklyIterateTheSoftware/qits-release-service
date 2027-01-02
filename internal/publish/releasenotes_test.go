package publish

import (
	"slices"
	"testing"
)

// Root Go modules exclude docs/release-notes/ so historical versioned release
// notes never affect if-changed hashes, bloat module zips, or exhaust
// MaxManifestJSON (qits-6230).
func TestGoModuleExcludesReleaseNotes(t *testing.T) {
	yml := []byte("artifacts:\n  - { type: go, name: qits-lib, path: ., publish: if-changed }\n")
	tree := []string{
		"go.mod",
		"lib.go",
		"docs/guide.md",
		"docs/release-notes/2027.101.100000/CHANGELOG.md",
		"docs/release-notes/2027.101.100000/meta.json",
		"docs/release-notes/2027.102.120000/CHANGELOG.md",
		"docs/release-notes/2027.102.120000/tests.json",
	}
	m, blocked, err := Declare(yml, tree, "2027.102.120000", "v0.20270102.120000", "qits.example.test")
	if err != nil || len(blocked) != 0 || len(m.Artifacts) != 1 {
		t.Fatalf("Declare: m=%+v blocked=%+v err=%v", m, blocked, err)
	}
	want := []string{"docs/guide.md", "go.mod", "lib.go"}
	if !slices.Equal(m.Artifacts[0].Files, want) {
		t.Fatalf("go module files = %v, want %v", m.Artifacts[0].Files, want)
	}
}

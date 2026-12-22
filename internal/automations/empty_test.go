package automations

import (
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/githost"
)

// PUBLISH ONLY IF CHANGED (qits-3995): a fold that adds nothing to main runs
// no derived kind. With no source kind owed they wait at once; the fold's
// request is withdrawn, never recorded at 6 GB.
func TestAnEmptyFoldRunsNoDerivedKind(t *testing.T) {
	w := newWorld(t)
	w.gh.heads["main"] = githost.Branch{SHA: sha1Fold}
	w.fold(sha1Fold, map[string]string{"pom.xml": pom, ".config/qits/release.yml": release, "tapes/prepare.sh": "",
		"go.mod": "", "docs/database/a.md": diagramMarker + " -->"})
	w.pass()
	for _, kind := range []string{"cli-tapes", "entity-diagram", "entity-exposure", "golden-recordings-maven"} {
		if a := w.row(sha1Fold, kind); a.State != Waiting || text(a.Detail) != EmptyFoldDetail {
			t.Fatalf("%s: %s %q", kind, a.State, text(a.Detail))
		}
	}
	if len(w.run.runs) != 0 {
		t.Fatalf("runs started on an empty fold: %v", w.run.runs)
	}
}

// A derived kind that waited for the source kinds stays waiting when they
// settle and the fold still adds nothing.
func TestAnEmptyFoldKeepsItsDerivedKindsWaiting(t *testing.T) {
	w := newWorld(t)
	w.gh.repos = []githost.Repository{{ID: "repo", Archetype: ptr("PROJECT")}}
	w.gh.heads["main"] = githost.Branch{SHA: sha2Fold}
	// The fold differs from main by nothing: the githost lists no change.
	w.fold(sha1Fold, map[string]string{".gitmodules": "", "package.json": browser, "src/testing/browser/renderer.txt": "x"})
	w.pass()
	got := w.states(sha1Fold)
	if got["estate-pins"] != Fresh || got["screenshot-baselines"] != Waiting {
		t.Fatalf("%v", got)
	}
	if d := text(w.row(sha1Fold, "screenshot-baselines").Detail); d != EmptyFoldDetail {
		t.Fatal(d)
	}
	if w.run.runs["screenshot-baselines"] != 0 {
		t.Fatalf("%v", w.run.runs)
	}
}

// A fold that changes something runs its derived kinds as before.
func TestAFoldWithChangesRunsItsDerivedKinds(t *testing.T) {
	w := newWorld(t)
	w.gh.heads["main"] = githost.Branch{SHA: sha2Fold}
	w.fold(sha1Fold, map[string]string{"pom.xml": pom, ".config/qits/release.yml": release}, "src/Main.java")
	if got := w.states(sha1Fold); got["golden-recordings-maven"] != Running {
		t.Fatalf("%v", got)
	}
}

// AddsNothing cannot tell without main; it says not empty, and runs as
// before.
func TestAddsNothingWithoutMain(t *testing.T) {
	w := newWorld(t)
	r, err := w.q.GetRequest(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	if empty, err := AddsNothing(ctx, w.q, w.gh, r, sha1Fold); err != nil || empty {
		t.Fatal(empty, err)
	}
	w.gh.heads["main"] = githost.Branch{SHA: sha1Fold}
	if empty, err := AddsNothing(ctx, w.q, w.gh, r, sha1Fold); err != nil || !empty {
		t.Fatal(empty, err)
	}
	w.gh.truncated = true
	w.gh.heads["main"] = githost.Branch{SHA: sha2Fold}
	if empty, err := AddsNothing(ctx, w.q, w.gh, r, sha1Fold); err != nil || empty {
		t.Fatal("a cut-off list hides changes", empty, err)
	}
}

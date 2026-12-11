package automations

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/githost"
)

func blob(t *testing.T, content string) string {
	t.Helper()
	id, err := blobID(strings.NewReader(content), int64(len(content)))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// checked runs the check of kind on a worktree of files against what the
// fold holds, and answers its exit code and output.
func checked(t *testing.T, kind string, fold, files map[string]string, setup func(wt string)) (int, string) {
	t.Helper()
	var all githost.Changes
	for p, c := range fold {
		all.Files = append(all.Files, githost.FileChange{Path: p, NewMode: ptr("100644"), NewSha: ptr(blob(t, c))})
	}
	all.Files = append(all.Files, githost.FileChange{Path: "components/x", NewMode: ptr("160000"), NewSha: ptr(strings.Repeat("a", 40))})
	k, _ := KindOf(kind)
	manifest, err := Manifest(k, all)
	if err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(t.TempDir(), "wt")
	for p, c := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(wt, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, p), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if setup != nil {
		setup(wt)
	}
	env := map[string]string{"QITS_WORKTREE": wt, EnvCheckKind: kind, EnvCheckManifest: manifest}
	var out bytes.Buffer
	code := CheckMain(func(k string) string { return env[k] }, &out, &out)
	return code, out.String()
}

// The check passes when the regenerated output is the fold's, and fails as
// stale, the paths named, when it changed, went or is new; files outside
// the kind's paths and build directories do not count.
func TestTheOutputCheck(t *testing.T) {
	fold := map[string]string{"docs/database/a.md": "a\n", "docs/database/b.md": "b\n", "src/x.go": "x\n"}
	same := map[string]string{"docs/database/a.md": "a\n", "docs/database/b.md": "b\n", "src/x.go": "changed by the build\n",
		"node_modules/docs/database/c.md": "c\n"}
	if code, out := checked(t, "entity-diagram", fold, same, nil); code != 0 || !strings.Contains(out, "is what the fold holds") {
		t.Fatalf("%d %s", code, out)
	}
	stale := map[string]string{"docs/database/a.md": "A\n", "docs/database/new.md": "n\n"}
	code, out := checked(t, "entity-diagram", fold, stale, nil)
	if code != 1 || !strings.Contains(out, "Entity diagram is stale") || !strings.Contains(out, "docs/database/a.md") ||
		!strings.Contains(out, "docs/database/b.md") || !strings.Contains(out, "docs/database/new.md") ||
		!strings.Contains(out, "regenerate --kind entity-diagram") {
		t.Fatalf("%d %s", code, out)
	}
	// A link where the fold holds a file is stale, named.
	code, out = checked(t, "entity-diagram", fold, map[string]string{"docs/database/b.md": "b\n"}, func(wt string) {
		_ = os.Symlink("/etc/passwd", filepath.Join(wt, "docs/database/a.md"))
	})
	if code != 1 || !strings.Contains(out, "docs/database/a.md a link") {
		t.Fatalf("%d %s", code, out)
	}
	// More than 20 stale paths: 20 named and the rest counted.
	many := map[string]string{}
	for i := range 25 {
		many["tapes/golden/"+string(rune('a'+i))+".txt"] = "x"
	}
	if code, out := checked(t, "cli-tapes", nil, many, nil); code != 1 || !strings.Contains(out, "and 5 more") {
		t.Fatalf("%d %s", code, out)
	}
}

// A bad environment is refused before anything is read.
func TestTheOutputCheckRefusesABadEnvironment(t *testing.T) {
	wt := t.TempDir()
	for _, env := range []map[string]string{
		{"QITS_WORKTREE": "relative", EnvCheckKind: "entity-diagram"},
		{"QITS_WORKTREE": wt, EnvCheckKind: "entity-exposure"},
		{"QITS_WORKTREE": wt, EnvCheckKind: "entity-diagram", EnvCheckManifest: "100644 " + strings.Repeat("a", 40) + " src/x.go"},
		{"QITS_WORKTREE": wt, EnvCheckKind: "entity-diagram", EnvCheckManifest: "100644 x docs/database/a.md"},
		{"QITS_WORKTREE": wt, EnvCheckKind: "entity-diagram", EnvCheckManifest: "100644 " + strings.Repeat("a", 40) + " docs/database/../x"},
	} {
		var out bytes.Buffer
		if code := CheckMain(func(k string) string { return env[k] }, &out, &out); code != 2 {
			t.Fatalf("%v: %d %s", env, code, out.String())
		}
	}
	var out bytes.Buffer
	env := map[string]string{"QITS_WORKTREE": filepath.Join(wt, "none"), EnvCheckKind: "entity-diagram"}
	if code := CheckMain(func(k string) string { return env[k] }, &out, &out); code != 1 {
		t.Fatalf("a missing worktree: %d %s", code, out.String())
	}
}

// The manifest refuses a partial listing and one too large to carry.
func TestTheManifestsLimits(t *testing.T) {
	k, _ := KindOf("screenshot-baselines")
	if _, err := Manifest(k, githost.Changes{Truncated: true}); err == nil {
		t.Fatal("a partial listing")
	}
	var all githost.Changes
	for i := range 2000 {
		all.Files = append(all.Files, githost.FileChange{Path: "src/__screenshots__/" + strings.Repeat("x", 40) + string(rune('a'+i%26)) + "/" + strings.Repeat("y", i%7) + ".png",
			NewMode: ptr("100644"), NewSha: ptr(strings.Repeat("b", 40))})
	}
	if _, err := Manifest(k, all); err == nil || !strings.Contains(err.Error(), "more screenshot-baselines output") {
		t.Fatal(err)
	}
	// .baselines/ blob-store references are skipped so repositories with thousands of .ref files
	// stay under the manifest limit (qits-3382).
	var withRefs githost.Changes
	for i := range 2000 {
		withRefs.Files = append(withRefs.Files, githost.FileChange{
			Path:    ".baselines/src/__screenshots__/" + strings.Repeat("x", 40) + string(rune('a'+i%26)) + "/" + strings.Repeat("y", i%7) + ".png.ref",
			NewMode: ptr("100644"), NewSha: ptr(strings.Repeat("b", 40)),
		})
	}
	withRefs.Files = append(withRefs.Files, githost.FileChange{
		Path: "src/testing/browser/renderer.txt", NewMode: ptr("100644"), NewSha: ptr(strings.Repeat("a", 40)),
	})
	got, err := Manifest(k, withRefs)
	if err != nil {
		t.Fatalf("Manifest with .baselines/ refs failed: %v", err)
	}
	if strings.Contains(got, ".baselines/") || !strings.Contains(got, "src/testing/browser/renderer.txt") {
		t.Fatalf("unexpected manifest: %q", got)
	}
}

// Planted attacks on the QA check: the worktree is the build's, so a
// directory linked out of it, a directory where the fold holds a file, a
// file where the fold holds a directory, and a nested repository hiding a
// new file are each stale, never "what the fold holds".
func TestTheOutputCheckAttacks(t *testing.T) {
	fold := map[string]string{"docs/database/a.md": "a\n", "docs/database/x/y.md": "y\n"}
	for name, c := range map[string]struct {
		files map[string]string
		setup func(wt string)
		want  string
	}{
		"a directory linked out of the worktree": {nil, func(wt string) {
			out := t.TempDir()
			os.MkdirAll(filepath.Join(out, "x"), 0o755)
			os.WriteFile(filepath.Join(out, "a.md"), []byte("a\n"), 0o644)
			os.WriteFile(filepath.Join(out, "x/y.md"), []byte("y\n"), 0o644)
			os.MkdirAll(filepath.Join(wt, "docs"), 0o755)
			_ = os.Symlink(out, filepath.Join(wt, "docs/database"))
		}, "docs/database/a.md"},
		"a directory where the fold holds a file": {map[string]string{"docs/database/x/y.md": "y\n", "docs/database/a.md/z.md": "a\n"}, nil,
			"docs/database/a.md"},
		"a file where the fold holds a directory": {map[string]string{"docs/database/a.md": "a\n", "docs/database/x": "y\n"}, nil,
			"docs/database/x"},
		"a nested repository hiding a new file": {map[string]string{"docs/database/a.md": "a\n", "docs/database/x/y.md": "y\n",
			"docs/database/x/new.md": "n\n", "docs/database/x/.git/HEAD": "ref: refs/heads/main\n"}, nil, "docs/database/x"},
		"a link where the fold holds a file": {map[string]string{"docs/database/x/y.md": "y\n"}, func(wt string) {
			_ = os.Symlink("a.md.real", filepath.Join(wt, "docs/database/a.md"))
			os.WriteFile(filepath.Join(wt, "docs/database/a.md.real"), []byte("a\n"), 0o644)
		}, "docs/database/a.md"},
	} {
		t.Run(name, func(t *testing.T) {
			if code, out := checked(t, "entity-diagram", fold, c.files, c.setup); code != 1 || !strings.Contains(out, c.want) {
				t.Fatalf("%d %s", code, out)
			}
		})
	}
}

// The check reads git's ignore rules from the fold's .gitignore files, once
// the worktree's copy is the fold's blob: one the build changed, removed
// or made a link is stale, never a way to hide a new output.
func TestTheOutputCheckReadsTheFoldsIgnoreRules(t *testing.T) {
	fold := map[string]string{"docs/database/a.md": "a\n", ".gitignore": "docs/database/gen/\n", "docs/.gitignore": "*.tmp\n"}
	files := map[string]string{"docs/database/a.md": "a\n", ".gitignore": "docs/database/gen/\n", "docs/.gitignore": "*.tmp\n",
		"docs/database/gen/x.md": "x", "docs/database/y.tmp": "y"}
	if code, out := checked(t, "entity-diagram", fold, files, nil); code != 0 {
		t.Fatalf("%d %s", code, out)
	}
	for name, setup := range map[string]func(wt string){
		"changed": func(wt string) { os.WriteFile(filepath.Join(wt, ".gitignore"), []byte("*\n"), 0o644) },
		"removed": func(wt string) { os.Remove(filepath.Join(wt, "docs/.gitignore")) },
		"a link": func(wt string) {
			os.Remove(filepath.Join(wt, ".gitignore"))
			_ = os.Symlink("docs/.gitignore", filepath.Join(wt, ".gitignore"))
		},
	} {
		if code, out := checked(t, "entity-diagram", fold, files, setup); code != 1 || !strings.Contains(out, "is not the fold's") {
			t.Fatalf("%s: %d %s", name, code, out)
		}
	}
	var out bytes.Buffer
	env := map[string]string{"QITS_WORKTREE": t.TempDir(), EnvCheckKind: "entity-diagram",
		EnvCheckManifest: "120000 " + strings.Repeat("a", 40) + " .gitignore"}
	if code := CheckMain(func(k string) string { return env[k] }, &out, &out); code != 2 {
		t.Fatalf("a .gitignore listed as a link: %d %s", code, out.String())
	}
}

func TestManifestFromTreeMatchesManifest(t *testing.T) {
	k, _ := KindOf("entity-diagram")
	files := map[string]string{
		"docs/database/projects.md": "erDiagram\n",
		"docs/database/epics.md":    "erDiagram\n  A ||--o{ B : x\n",
		".gitignore":                "target/\n",
		"src/Main.java":             "class Main {}\n",
	}
	var changes githost.Changes
	var paths []string
	for p, c := range files {
		paths = append(paths, p)
		changes.Files = append(changes.Files, githost.FileChange{Path: p, NewMode: ptr("100644"), NewSha: ptr(blob(t, c))})
	}
	want, err := Manifest(k, changes)
	if err != nil {
		t.Fatal(err)
	}
	readCount := 0
	got, err := ManifestFromTree(k, paths, func(p string) (string, error) {
		readCount++
		return files[p], nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("ManifestFromTree:\n%s\nwant:\n%s", got, want)
	}
	if readCount != 3 {
		t.Fatalf("read %d files, want 3 (only matching outputs and .gitignore)", readCount)
	}
}

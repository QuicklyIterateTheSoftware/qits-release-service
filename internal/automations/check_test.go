package automations

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sort"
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

// The tree fallback gives the manifest the untruncated listing would: a
// file the truncated listing holds keeps its entry unread, any other under
// the kind's paths or named .gitignore is read and hashed with its mode, an
// executable's, a link's and a binary file's included.
func TestManifestFromTreeMatchesManifest(t *testing.T) {
	k, _ := KindOf("entity-diagram")
	type file struct {
		mode    string
		content string
	}
	files := map[string]file{
		"docs/database/projects.md": {"100644", "erDiagram\n"},
		"docs/database/epics.md":    {"100644", "erDiagram\n  A ||--o{ B : x\n"},
		"docs/database/render.sh":   {"100755", "#!/bin/sh\n"},
		"docs/database/current.md":  {"120000", "projects.md"},
		"docs/database/diagram.png": {"100644", "\x89PNG\r\n\x1a\n\x00\x00\xff"},
		".gitignore":                {"100644", "target/\n"},
		"src/Main.java":             {"100644", "class Main {}\n"},
	}
	var full githost.Changes
	var paths []string
	for p, f := range files {
		paths = append(paths, p)
		full.Files = append(full.Files, githost.FileChange{Path: p, NewMode: ptr(f.mode), NewSha: ptr(blob(t, f.content))})
	}
	sort.Strings(paths)
	want, err := Manifest(k, full)
	if err != nil {
		t.Fatal(err)
	}
	// The listing cut after its first two files: .gitignore and one diagram.
	sort.Slice(full.Files, func(i, j int) bool { return full.Files[i].Path < full.Files[j].Path })
	listed := githost.Changes{Files: full.Files[:2], Truncated: true, Total: len(full.Files)}
	var read []string
	got, err := ManifestFromTree(k, listed, paths, func(p string) (TreeFile, error) {
		read = append(read, p)
		return TreeFile{Mode: files[p].mode, Content: []byte(files[p].content)}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("ManifestFromTree:\n%s\nwant:\n%s", got, want)
	}
	if strings.Join(read, " ") != "docs/database/diagram.png docs/database/epics.md docs/database/projects.md docs/database/render.sh" {
		t.Fatalf("read %v: only the kind's files and .gitignore files the listing does not hold", read)
	}
	// A mode the check cannot compare, and a read that fails, fail it.
	if _, err := ManifestFromTree(k, githost.Changes{}, paths, func(string) (TreeFile, error) {
		return TreeFile{Mode: "040000"}, nil
	}); err == nil || !strings.Contains(err.Error(), "mode") {
		t.Fatalf("a tree's mode: %v", err)
	}
	if _, err := ManifestFromTree(k, githost.Changes{}, paths, func(string) (TreeFile, error) {
		return TreeFile{}, errors.New("down")
	}); err == nil || !strings.Contains(err.Error(), "down") {
		t.Fatalf("a failed read: %v", err)
	}
}

// AddedMode reads the mode off a patch against the empty tree; a patch past
// the cap is a file's, and a patch naming none fails.
func TestAddedMode(t *testing.T) {
	for _, c := range []struct {
		diff githost.FileDiff
		want string
	}{
		{githost.FileDiff{Path: "a", Diff: "diff --git a/a b/a\nnew file mode 100755\nindex 0000000..e69de29\n"}, "100755"},
		{githost.FileDiff{Path: "l", Diff: "diff --git a/l b/l\nnew file mode 120000\nindex 0000000..1234567\n--- /dev/null\n+++ b/l\n@@ -0,0 +1 @@\n+t\n\\ No newline at end of file\n"}, "120000"},
		{githost.FileDiff{Path: "p.png", Diff: "diff --git a/p.png b/p.png\nnew file mode 100644\nindex 0000000..1234567\nBinary files /dev/null and b/p.png differ\n"}, "100644"},
		{githost.FileDiff{Path: "big", ChangeType: "ADDED", Truncated: true}, "100644"},
	} {
		if got, err := AddedMode(c.diff); err != nil || got != c.want {
			t.Errorf("%s: %q %v", c.diff.Path, got, err)
		}
	}
	if _, err := AddedMode(githost.FileDiff{Path: "x", Diff: "diff --git a/x b/x\nindex 1..2 100644\n"}); err == nil {
		t.Error("a patch with no new file mode")
	}
}

// qits-4053, the replay of qlana-rr-63: a fold that keeps its screenshot
// baselines in the blob store gitignores the rendered files, and the build
// renders them in an update run, which passes a screenshot that has no
// reference. The check holds every rendered file to its .baselines/ reference,
// as the automation's stage would: a new screenshot with no reference and a
// changed one are stale, named; references the build changed or pruned are
// not the fold's.
func TestTheScreenshotCheckHoldsRenderedBaselinesToTheirReferences(t *testing.T) {
	ref := func(content string) string {
		sum := sha256.Sum256([]byte(content))
		return formatBaselineRef(hex.EncodeToString(sum[:]), int64(len(content)))
	}
	const shot = "src/app/x/__screenshots__/x.spec.ts/list-light.png"
	const freeze = "src/testing/browser/freezes/src/app/x/list-light.html"
	fold := map[string]string{
		".gitignore":                       "/src/**/__screenshots__/\n/src/testing/browser/freezes/\n",
		".baselines/README.md":             "references\n",
		".baselines/" + shot + ".ref":      ref("PNG list"),
		".baselines/" + freeze + ".ref":    ref("<html>list</html>"),
		"src/testing/browser/renderer.txt": "chromium\n",
	}
	rendered := func(extra map[string]string) map[string]string {
		files := map[string]string{shot: "PNG list", freeze: "<html>list</html>"}
		for p, c := range fold {
			files[p] = c
		}
		for p, c := range extra {
			files[p] = c
		}
		return files
	}
	if code, out := checked(t, "screenshot-baselines", fold, rendered(nil), nil); code != 0 || !strings.Contains(out, "is what the fold holds") {
		t.Fatalf("every rendered file has its reference: %d %s", code, out)
	}
	const placement = "src/app/x/__screenshots__/x.spec.ts/placement-light.png"
	code, out := checked(t, "screenshot-baselines", fold, rendered(map[string]string{placement: "PNG placement", freeze: "<html>new</html>"}), nil)
	if code != 1 || !strings.Contains(out, "Screenshot baselines is stale") || !strings.Contains(out, placement) ||
		!strings.Contains(out, freeze) || strings.Contains(out, "list-light.png") {
		t.Fatalf("a screenshot with no reference and a changed freeze: %d %s", code, out)
	}
	for name, setup := range map[string]func(wt string){
		"a reference pruned": func(wt string) { os.Remove(filepath.Join(wt, ".baselines", shot+".ref")) },
		"a reference written": func(wt string) {
			os.WriteFile(filepath.Join(wt, ".baselines", placement+".ref"), []byte(ref("PNG placement")), 0o644)
			os.WriteFile(filepath.Join(wt, placement), []byte("PNG placement"), 0o644)
		},
		"a reference changed": func(wt string) {
			os.WriteFile(filepath.Join(wt, ".baselines", shot+".ref"), []byte(ref("PNG other")), 0o644)
			os.WriteFile(filepath.Join(wt, shot), []byte("PNG other"), 0o644)
		},
	} {
		if code, out := checked(t, "screenshot-baselines", fold, rendered(nil), setup); code != 1 || !strings.Contains(out, "is not the fold's") {
			t.Fatalf("%s: %d %s", name, code, out)
		}
	}
	// A rendered file left as a link is stale.
	code, out = checked(t, "screenshot-baselines", fold, rendered(nil), func(wt string) {
		os.Remove(filepath.Join(wt, shot))
		_ = os.Symlink("/etc/passwd", filepath.Join(wt, shot))
	})
	if code != 1 || !strings.Contains(out, shot) {
		t.Fatalf("a link: %d %s", code, out)
	}
	// A fold with no .baselines/ keeps its baselines in git: the gitignored
	// rendered files are not its outputs, as before.
	plain := map[string]string{".gitignore": fold[".gitignore"], "src/testing/browser/renderer.txt": "chromium\n"}
	if code, out := checked(t, "screenshot-baselines", plain, map[string]string{".gitignore": plain[".gitignore"],
		"src/testing/browser/renderer.txt": "chromium\n", placement: "PNG placement"}, nil); code != 0 {
		t.Fatalf("no .baselines/: %d %s", code, out)
	}
	// Only a kind that leaves its references out of the manifest takes a baselines line.
	var buf bytes.Buffer
	env := map[string]string{"QITS_WORKTREE": t.TempDir(), EnvCheckKind: "entity-diagram",
		EnvCheckManifest: "baselines sha256:" + strings.Repeat("a", 64)}
	if code := CheckMain(func(k string) string { return env[k] }, &buf, &buf); code != 2 {
		t.Fatalf("a baselines line for entity-diagram: %d %s", code, buf.String())
	}
}

// The tree fallback carries the same baselines digest as the full listing.
func TestManifestFromTreeCarriesTheBaselinesDigest(t *testing.T) {
	k, _ := KindOf("screenshot-baselines")
	files := map[string]string{
		".baselines/README.md":                         "r\n",
		".baselines/src/a/__screenshots__/s/x.png.ref": "sha256:" + strings.Repeat("1", 64) + " 3\n",
		".baselines/src/a/__screenshots__/s/y.png.ref": "sha256:" + strings.Repeat("2", 64) + " 4\n",
		"src/testing/browser/renderer.txt":             "chromium\n",
	}
	var full githost.Changes
	var paths []string
	for p, c := range files {
		paths = append(paths, p)
		full.Files = append(full.Files, githost.FileChange{Path: p, NewMode: ptr("100644"), NewSha: ptr(blob(t, c))})
	}
	sort.Strings(paths)
	want, err := Manifest(k, full)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(want, "baselines sha256:") || strings.Contains(want, ".baselines/") {
		t.Fatalf("the manifest: %q", want)
	}
	got, err := ManifestFromTree(k, githost.Changes{Truncated: true}, paths, func(p string) (TreeFile, error) {
		return TreeFile{Mode: "100644", Content: []byte(files[p])}, nil
	})
	if err != nil || got != want {
		t.Fatalf("ManifestFromTree:\n%s %v\nwant:\n%s", got, err, want)
	}
}

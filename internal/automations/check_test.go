package automations

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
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
	return checkedVia(t, viaVariable, kind, fold, files, setup)
}

// A carrier puts what the fold holds into the check step's environment.
type carrier func(env map[string]string, in CheckInput)

// viaVariable is how the service carries it since qits-5211.
func viaVariable(env map[string]string, in CheckInput) {
	viaOlderService(env, in)
	if in.Digests != "" {
		env[EnvCheckDigests] = in.Digests
	}
}

// viaOlderService is how qits-4158's service carried it: without the digests.
func viaOlderService(env map[string]string, in CheckInput) {
	env[EnvCheckManifest] = in.Manifest
	if in.References != "" {
		env[EnvCheckReferences] = in.References
	}
}

// viaLegacyLine is how qits-4053's service carried it: a references line in
// the manifest.
func viaLegacyLine(env map[string]string, in CheckInput) {
	manifest := in.Manifest
	if in.References != "" {
		if manifest != "" {
			manifest += "\n"
		}
		manifest += "references " + in.References
	}
	env[EnvCheckManifest] = manifest
}

// refOf is the reference of a baseline file of this content.
func refOf(content string) string {
	return formatBaselineRef(fmt.Sprintf("%x", sha256.Sum256([]byte(content))), int64(len(content)))
}

func checkedVia(t *testing.T, carry carrier, kind string, fold, files map[string]string, setup func(wt string)) (int, string) {
	t.Helper()
	var all githost.Changes
	for p, c := range fold {
		all.Files = append(all.Files, githost.FileChange{Path: p, NewMode: ptr("100644"), NewSha: ptr(blob(t, c))})
	}
	all.Files = append(all.Files, githost.FileChange{Path: "components/x", NewMode: ptr("160000"), NewSha: ptr(strings.Repeat("a", 40))})
	k, _ := KindOf(kind)
	in, err := Manifest(k, all)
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
	env := map[string]string{"QITS_WORKTREE": wt, EnvCheckKind: kind}
	carry(env, in)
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
	in, err := Manifest(k, withRefs)
	if err != nil {
		t.Fatalf("Manifest with .baselines/ refs failed: %v", err)
	}
	if strings.Contains(in.Manifest, ".baselines/") || !strings.Contains(in.Manifest, "src/testing/browser/renderer.txt") || in.References == "" || in.Digests == "" {
		t.Fatalf("unexpected input: %+v", in)
	}
	// The references set has its own cap, under the kernel's limit on one
	// environment string.
	var huge githost.Changes
	for i := range 6000 {
		huge.Files = append(huge.Files, githost.FileChange{
			Path:    fmt.Sprintf(".baselines/src/__screenshots__/%x.png.ref", sha1.Sum([]byte(strconv.Itoa(i)))),
			NewMode: ptr("100644"), NewSha: ptr(strings.Repeat("b", 40)),
		})
	}
	if _, err := Manifest(k, huge); err == nil || !strings.Contains(err.Error(), "more screenshot-baselines references") {
		t.Fatalf("a references set past its cap: %v", err)
	}
	// So have the digests: 5000 PNGs fit, and 9217 do not, though their paths do.
	pngs := func(n int) (all githost.Changes) {
		for i := range n {
			all.Files = append(all.Files, githost.FileChange{Path: fmt.Sprintf(".baselines/src/__screenshots__/%05d.png.ref", i),
				NewMode: ptr("100644"), NewSha: ptr(strings.Repeat("b", 40))})
		}
		return all
	}
	if in, err := Manifest(k, pngs(5000)); err != nil || len(in.Digests) != 53336 {
		t.Fatalf("5000 PNGs: %d bytes of digests, %v", len(in.Digests), err)
	}
	if _, err := Manifest(k, pngs(9216)); err != nil {
		t.Fatalf("9216 PNGs: %v", err)
	}
	if _, err := Manifest(k, pngs(9217)); err == nil || !strings.Contains(err.Error(), "more screenshot-baselines PNG digests") {
		t.Fatalf("digests past their cap: %v", err)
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
	if got != want || got.References != "" || got.Digests != "" {
		t.Fatalf("ManifestFromTree:\n%+v\nwant:\n%+v", got, want)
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

// qits-4053: a fold that keeps its screenshot baselines in the blob store
// gitignores the rendered files, and the build renders them in an update
// run, which passes a screenshot that has no reference. The check requires
// every rendered baseline file to have its .baselines/ reference in the
// fold. Of a frozen page it asks nothing more: the references here name other
// bytes than the freeze's and its manifest's.
func TestTheScreenshotCheckRequiresAReferenceForEveryRenderedBaseline(t *testing.T) {
	const shot = "src/app/x/__screenshots__/x.spec.ts/list-light.png"
	const freeze = "src/testing/browser/freezes/src/app/x/list-light.html"
	const manifest = "src/testing/browser/freezes/manifest.json"
	ref := "sha256:" + strings.Repeat("1", 64) + " 8\n"
	fold := map[string]string{
		".gitignore":                       "/node_modules/\n/vendor/\n/src/**/__screenshots__/\n/src/testing/browser/freezes/\n",
		".baselines/README.md":             "references\n",
		".baselines/" + shot + ".ref":      refOf("PNG list"),
		".baselines/" + freeze + ".ref":    ref,
		".baselines/" + manifest + ".ref":  ref,
		"src/testing/browser/renderer.txt": "chromium\n",
	}
	worktree := func(extra map[string]string) map[string]string {
		files := map[string]string{shot: "PNG list", freeze: "<html>list</html>", manifest: "{}"}
		for p, c := range fold {
			files[p] = c
		}
		for p, c := range extra {
			files[p] = c
		}
		return files
	}
	// The set read from QITS_CHECK_REFERENCES (qits-4158), and from the
	// legacy references line an older service writes, flags and passes the same.
	for name, carry := range map[string]carrier{"variable": viaVariable, "older service": viaOlderService, "legacy line": viaLegacyLine} {
		if code, out := checkedVia(t, carry, "screenshot-baselines", fold, worktree(nil), nil); code != 0 || !strings.Contains(out, "is what the fold holds") {
			t.Fatalf("%s: every rendered file has its reference: %d %s", name, code, out)
		}
		placement := map[string]string{"src/app/y/__screenshots__/y.spec.ts/placement-light.png": "PNG"}
		if code, out := checkedVia(t, carry, "screenshot-baselines", fold, worktree(placement), nil); code != 1 ||
			!strings.Contains(out, "rendered 1 baseline(s)") || !strings.Contains(out, ".baselines/src/app/y/__screenshots__/y.spec.ts/placement-light.png.ref") {
			t.Fatalf("%s: a rendered baseline with no reference: %d %s", name, code, out)
		}
	}
	// An opted fold with no reference at all still carries a set, the empty
	// one: every rendered baseline then lacks its reference.
	bare := map[string]string{".gitignore": fold[".gitignore"], ".baselines/README.md": "references\n", "src/testing/browser/renderer.txt": "chromium\n"}
	if code, out := checked(t, "screenshot-baselines", bare, worktree(nil), nil); code != 1 || !strings.Contains(out, "rendered 3 baseline(s)") {
		t.Fatalf("an empty references set: %d %s", code, out)
	}

	// qlana-rr-63: new placement screenshots and their freezes, no reference.
	newShots := map[string]string{}
	for _, name := range []string{"placement", "placement-running", "placement-waiting"} {
		for _, scheme := range []string{"light", "dark"} {
			newShots["src/app/y/__screenshots__/y.spec.ts/"+name+"-"+scheme+".png"] = "PNG"
			newShots["src/testing/browser/freezes/src/app/y/"+name+"-"+scheme+".html"] = "<html/>"
		}
	}
	code, out := checked(t, "screenshot-baselines", fold, worktree(newShots), nil)
	if code != 1 || !strings.Contains(out, "Screenshot baselines is stale") || !strings.Contains(out, "rendered 12 baseline(s)") ||
		!strings.Contains(out, ".baselines/src/app/y/__screenshots__/y.spec.ts/placement-running-dark.png.ref") ||
		!strings.Contains(out, ".baselines/src/testing/browser/freezes/src/app/y/placement-light.html.ref") ||
		strings.Contains(out, "list-light") || !strings.Contains(out, "regenerate --kind screenshot-baselines") {
		t.Fatalf("screenshots with no reference: %d %s", code, out)
	}
	// More than 20 missing: 20 named and the rest counted.
	many := map[string]string{}
	for i := range 23 {
		many[fmt.Sprintf("src/app/z/__screenshots__/z.spec.ts/s-%02d.png", i)] = "PNG"
	}
	code, out = checked(t, "screenshot-baselines", fold, worktree(many), nil)
	if code != 1 || !strings.Contains(out, "s-19.png.ref") || strings.Contains(out, "s-20.png.ref") || !strings.Contains(out, "… and 3 more") {
		t.Fatalf("23 missing: %d %s", code, out)
	}

	// The worktree's references are not what the check reads: one the build
	// wrote does not pass its screenshot, one the build pruned (an orphan, the
	// screenshots CLI's business) fails nothing.
	placement := "src/app/y/__screenshots__/y.spec.ts/placement-light.png"
	code, out = checked(t, "screenshot-baselines", fold, worktree(map[string]string{placement: "PNG", ".baselines/" + placement + ".ref": ref}), nil)
	if code != 1 || !strings.Contains(out, ".baselines/"+placement+".ref") {
		t.Fatalf("a reference the build wrote: %d %s", code, out)
	}
	orphaned := map[string]string{".baselines/src/app/gone/__screenshots__/g.spec.ts/g.png.ref": ref}
	for p, c := range fold {
		orphaned[p] = c
	}
	if code, out := checked(t, "screenshot-baselines", orphaned, worktree(nil), nil); code != 0 {
		t.Fatalf("an orphan reference: %d %s", code, out)
	}

	// Rendered files under node_modules, .git or a nested repository are not the fold's.
	elsewhere := worktree(map[string]string{
		"node_modules/p/__screenshots__/a.png": "PNG",
		"vendor/lib/.git/HEAD":                 "ref: x\n",
		"vendor/lib/src/__screenshots__/a.png": "PNG",
		".baselines/src/__screenshots__/b.png": "PNG",
	})
	if code, out := checked(t, "screenshot-baselines", fold, elsewhere, nil); code != 0 {
		t.Fatalf("outside the fold's rendering: %d %s", code, out)
	}

	// A fold with no .baselines/ keeps its baselines in git: the gitignored
	// rendered files are not its outputs, as before.
	plain := map[string]string{".gitignore": fold[".gitignore"], "src/testing/browser/renderer.txt": "chromium\n"}
	if code, out := checked(t, "screenshot-baselines", plain, map[string]string{".gitignore": plain[".gitignore"],
		"src/testing/browser/renderer.txt": "chromium\n", placement: "PNG"}, nil); code != 0 {
		t.Fatalf("no .baselines/: %d %s", code, out)
	}

	// Only a kind that leaves its references out of the manifest reads a
	// references set, from the variable or from a legacy line.
	payload, err := encodeReferences(nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, env := range map[string]map[string]string{
		"a references line for entity-diagram":      {EnvCheckKind: "entity-diagram", EnvCheckManifest: "references " + payload},
		"QITS_CHECK_REFERENCES for entity-diagram":  {EnvCheckKind: "entity-diagram", EnvCheckReferences: payload},
		"a malformed QITS_CHECK_REFERENCES":         {EnvCheckKind: "screenshot-baselines", EnvCheckReferences: "AAAA"},
		"a QITS_CHECK_REFERENCES that is no base64": {EnvCheckKind: "screenshot-baselines", EnvCheckReferences: "!!"},
	} {
		env["QITS_WORKTREE"] = t.TempDir()
		var buf bytes.Buffer
		if code := CheckMain(func(k string) string { return env[k] }, &buf, &buf); code != 2 {
			t.Fatalf("%s: %d %s", name, code, buf.String())
		}
		if env[EnvCheckReferences] != "" && !strings.Contains(buf.String(), EnvCheckReferences) {
			t.Fatalf("%s names no %s: %s", name, EnvCheckReferences, buf.String())
		}
	}

	// Both carried: the variable wins over the legacy line.
	k, _ := KindOf("screenshot-baselines")
	var all githost.Changes
	for p, c := range fold {
		all.Files = append(all.Files, githost.FileChange{Path: p, NewMode: ptr("100644"), NewSha: ptr(blob(t, c))})
	}
	in, err := Manifest(k, all)
	if err != nil {
		t.Fatal(err)
	}
	none, err := encodeReferences(nil)
	if err != nil {
		t.Fatal(err)
	}
	wt := t.TempDir()
	for p, c := range worktree(nil) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(wt, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, p), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		line, variable string
		want           int
	}{
		{none, in.References, 0},
		{in.References, none, 1},
	} {
		env := map[string]string{"QITS_WORKTREE": wt, EnvCheckKind: k.Name,
			EnvCheckManifest: in.Manifest + "\nreferences " + c.line, EnvCheckReferences: c.variable}
		var buf bytes.Buffer
		if code := CheckMain(func(k string) string { return env[k] }, &buf, &buf); code != c.want {
			t.Fatalf("both carried, the variable's set the one read: %d, want %d: %s", code, c.want, buf.String())
		}
	}
}

// qlana-rr-141 (qits-5211): two pages changed, the build rendered them in an
// update run, and the check asked only that a reference is there. A rendered
// PNG is held to the content its reference names; a frozen page, its manifest
// and its files are not.
func TestTheScreenshotCheckHoldsEachPNGToItsReference(t *testing.T) {
	const (
		list    = "src/app/x/__screenshots__/x.spec.ts/list-light.png"
		detail  = "src/app/x/__screenshots__/x.spec.ts/detail-light.png"
		page    = "src/testing/browser/freezes/src/app/x/list-light.html"
		asset   = "src/testing/browser/freezes/assets/logo.png"
		freezes = "src/testing/browser/freezes/manifest.json"
		kind    = "screenshot-baselines"
	)
	rendered := map[string]string{list: "PNG list", detail: "PNG detail", page: "<html/>", asset: "PNG logo", freezes: "{}"}
	fold := map[string]string{".gitignore": "/src/**/__screenshots__/\n/src/testing/browser/freezes/\n", "src/testing/browser/renderer.txt": "chromium\n",
		// Nothing renders it: an orphan, not this check's business.
		".baselines/src/app/gone/__screenshots__/g.spec.ts/g.png.ref": refOf("PNG gone")}
	for p, c := range rendered {
		fold[baselineRefPath(p)] = refOf(c)
	}
	with := func(changed map[string]string) map[string]string {
		files := maps.Clone(rendered)
		maps.Copy(files, map[string]string{".gitignore": fold[".gitignore"], "src/testing/browser/renderer.txt": "chromium\n"})
		maps.Copy(files, changed)
		return files
	}
	if code, out := checked(t, kind, fold, with(nil), nil); code != 0 || !strings.Contains(out, "is what the fold holds") {
		t.Fatalf("the pictures the references name: %d %s", code, out)
	}
	if code, out := checked(t, kind, fold, with(map[string]string{page: "<html>new css</html>", asset: "PNG other", freezes: `{"x":1}`}), nil); code != 0 {
		t.Fatalf("other freezes: %d %s", code, out)
	}
	other := with(map[string]string{list: "PNG LIST"})
	code, out := checked(t, kind, fold, other, nil)
	if code != 1 || !strings.Contains(out, "Screenshot baselines is stale: 1 picture(s) look different from the reference the fold holds") ||
		!strings.Contains(out, "qits release-request regenerate --kind screenshot-baselines") || !strings.Contains(out, "  "+list+"\n") ||
		strings.Contains(out, detail) || strings.Contains(out, "whose reference the fold does not hold") {
		t.Fatalf("another picture: %d %s", code, out)
	}
	for name, carry := range map[string]carrier{"older service": viaOlderService, "legacy line": viaLegacyLine} {
		if code, out := checkedVia(t, carry, kind, fold, other, nil); code != 0 {
			t.Fatalf("%s, told no digests: %d %s", name, code, out)
		}
	}
	// A different picture is reported beside a stale file and a missing reference.
	added := "src/app/x/__screenshots__/x.spec.ts/new-light.png"
	code, out = checked(t, kind, fold, with(map[string]string{list: "PNG LIST", added: "PNG new", "src/testing/browser/renderer.txt": "chromium 2\n"}), nil)
	if code != 1 || !strings.Contains(out, "1 picture(s) look different") || !strings.Contains(out, "  "+list+"\n") ||
		!strings.Contains(out, "rendered 1 baseline(s)") || !strings.Contains(out, "  "+baselineRefPath(added)+"\n") ||
		!strings.Contains(out, "  src/testing/browser/renderer.txt\n") {
		t.Fatalf("all three: %d %s", code, out)
	}
	// A link in place of a picture is refused, even to the very picture.
	code, out = checked(t, kind, fold, with(nil), func(wt string) {
		if err := os.Rename(filepath.Join(wt, list), filepath.Join(wt, "src/real.png")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../../../../real.png", filepath.Join(wt, list)); err != nil {
			t.Fatal(err)
		}
	})
	if code != 1 || !strings.Contains(out, list) {
		t.Fatalf("a link: %d %s", code, out)
	}
}

// The digests bind to the PNGs of the references set: any other value, or
// digests without a set, is a bad environment.
func TestTheDigestsAreReadStrictly(t *testing.T) {
	refs := map[string]string{"src/__screenshots__/b.png": strings.Repeat("b", 40), "src/__screenshots__/a.png": strings.Repeat("a", 40),
		"src/testing/browser/freezes/a.html": ""}
	set, err := encodeReferences(slices.Collect(maps.Keys(refs)))
	if err != nil {
		t.Fatal(err)
	}
	good, err := encodeDigests(refs)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeDigests(good, map[string]bool{"src/__screenshots__/b.png": true, "src/__screenshots__/a.png": true, "src/testing/browser/freezes/a.html": true})
	if err != nil || !maps.Equal(got, map[string]string{"src/__screenshots__/a.png": strings.Repeat("a", 16), "src/__screenshots__/b.png": strings.Repeat("b", 16)}) {
		t.Fatalf("%v %v", got, err)
	}
	for _, id := range []string{"", "abcd", strings.Repeat("x", 40)} {
		if _, err := encodeDigests(map[string]string{"src/__screenshots__/a.png": id}); err == nil || !strings.Contains(err.Error(), ".baselines/src/__screenshots__/a.png.ref") {
			t.Errorf("a blob id %q: %v", id, err)
		}
	}
	raw := func(n int) string { return base64.StdEncoding.EncodeToString(make([]byte, n)) }
	for name, c := range map[string]struct {
		kind, refs, digests string
		want                int
	}{
		"the digests":           {"screenshot-baselines", set, good, 0},
		"no base64":             {"screenshot-baselines", set, "!!", 2},
		"a line break":          {"screenshot-baselines", set, good[:4] + "\n" + good[4:], 2},
		"loose trailing bits":   {"screenshot-baselines", set, good[:len(good)-3] + "v==", 2},
		"one PNG too few":       {"screenshot-baselines", set, raw(8), 2},
		"one PNG too many":      {"screenshot-baselines", set, raw(24), 2},
		"half a digest":         {"screenshot-baselines", set, raw(12), 2},
		"digests without a set": {"screenshot-baselines", "", good, 2},
		"digests for cli-tapes": {"cli-tapes", "", good, 2},
		"digests for a diagram": {"entity-diagram", "", good, 2},
	} {
		env := map[string]string{"QITS_WORKTREE": t.TempDir(), EnvCheckKind: c.kind, EnvCheckReferences: c.refs, EnvCheckDigests: c.digests}
		var out bytes.Buffer
		if code := CheckMain(func(k string) string { return env[k] }, &out, &out); code != c.want || c.want == 2 && !strings.Contains(out.String(), EnvCheckDigests) {
			t.Errorf("%s: %d, want %d: %s", name, code, c.want, out.String())
		}
	}
}

// The references set reads back exactly, and refuses what it never writes.
func TestTheReferencesSet(t *testing.T) {
	paths := []string{"src/b/__screenshots__/s/y.png", "src/a/__screenshots__/s/x.png", "src/a/__screenshots__/s/x.png",
		"src/a/__screenshots__/s/xx.png", "src/testing/browser/freezes/manifest.json"}
	payload, err := encodeReferences(paths)
	if err != nil {
		t.Fatal(err)
	}
	set, err := decodeReferences(payload)
	if err != nil || len(set) != 4 {
		t.Fatalf("%v %v", set, err)
	}
	for _, p := range paths {
		if !set[p] {
			t.Errorf("%s is missing", p)
		}
	}
	for _, bad := range []string{"!!", "AAAA"} {
		if _, err := decodeReferences(bad); err == nil {
			t.Errorf("%q read", bad)
		}
	}
	unsafe, _ := encodeReferences([]string{"../etc/passwd"})
	if _, err := decodeReferences(unsafe); err == nil {
		t.Error("an unsafe path read")
	}
}

// The manifest of a fold with .baselines/ holds only manifest lines, the
// grammar the lagging release-tools binary reads (qits-4158); the references
// set and the digests travel apart, and the tree fallback carries the same
// ones as the full listing, reading no reference. It fails when the listing
// lacks a PNG's reference, whose blob id is then unknown (qits-5211).
func TestManifestFromTreeCarriesTheReferences(t *testing.T) {
	k, _ := KindOf("screenshot-baselines")
	files := map[string]string{
		".baselines/README.md":                                "r\n",
		".baselines/src/a/__screenshots__/s/x.png.ref":        "sha256:" + strings.Repeat("1", 64) + " 3\n",
		".baselines/src/a/__screenshots__/s/y.png.ref":        "sha256:" + strings.Repeat("2", 64) + " 4\n",
		".baselines/src/testing/browser/freezes/s/x.html.ref": "sha256:" + strings.Repeat("3", 64) + " 5\n",
		"src/testing/browser/renderer.txt":                    "chromium\n",
	}
	var full, listed githost.Changes
	listed.Truncated = true
	paths := slices.Sorted(maps.Keys(files))
	for _, p := range paths {
		f := githost.FileChange{Path: p, NewMode: ptr("100644"), NewSha: ptr(blob(t, files[p]))}
		full.Files = append(full.Files, f)
		// The PNGs' references alone: a freeze's needs no blob id.
		if strings.HasSuffix(p, ".png.ref") {
			listed.Files = append(listed.Files, f)
		}
	}
	want, err := Manifest(k, full)
	if err != nil {
		t.Fatal(err)
	}
	read := func(p string) (TreeFile, error) {
		if strings.HasPrefix(p, ".baselines/") {
			t.Errorf("read %s", p)
		}
		return TreeFile{Mode: "100644", Content: []byte(files[p])}, nil
	}
	got, err := ManifestFromTree(k, listed, paths, read)
	if err != nil || got != want {
		t.Fatalf("ManifestFromTree:\n%+v %v\nwant:\n%+v", got, err, want)
	}
	if want.Manifest == "" || strings.Contains(want.Manifest, ".baselines/") {
		t.Fatalf("the manifest: %q", want.Manifest)
	}
	for _, line := range strings.Split(want.Manifest, "\n") {
		if !manifestLine.MatchString(line) {
			t.Fatalf("a line no older binary reads: %q", line)
		}
	}
	const x, y = "src/a/__screenshots__/s/x.png", "src/a/__screenshots__/s/y.png"
	set, err := decodeReferences(want.References)
	if err != nil || len(set) != 3 || !set[x] || !set[y] {
		t.Fatalf("the references %v %v", set, err)
	}
	digests, err := decodeDigests(want.Digests, set)
	if err != nil || len(digests) != 2 || digests[x] != blob(t, files[baselineRefPath(x)])[:16] || digests[y] != blob(t, files[baselineRefPath(y)])[:16] {
		t.Fatalf("the digests %v %v", digests, err)
	}
	listed.Files = listed.Files[:1]
	if _, err := ManifestFromTree(k, listed, paths, read); err == nil || !strings.Contains(err.Error(), baselineRefPath(y)) {
		t.Fatalf("a PNG reference the listing lacks: %v", err)
	}
}

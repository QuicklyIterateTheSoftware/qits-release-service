package checkout

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// foldFixture is one file of a fold the tree githost holds.
type foldFixture struct {
	mode    string
	content string
}

// treeHost is the githost of a fold larger than its changes cap: the
// listing against the empty tree answers limit files a page and says it is
// truncated; the tree, the raw reads and the patches answer every file. With
// stuck, it is one older than qits-4002: every page is the first again, so
// the listing stays truncated.
type treeHost struct {
	Githost
	t     *testing.T
	files map[string]foldFixture
	limit int
	stuck bool
	pages int
	raws  []string
}

func (h *treeHost) sorted() []string {
	return slices.Sorted(func(yield func(string) bool) {
		for p := range h.files {
			if !yield(p) {
				return
			}
		}
	})
}

// full is the listing the githost would answer had it no cap.
func (h *treeHost) full() githost.Changes {
	var c githost.Changes
	for _, p := range h.sorted() {
		f := h.files[p]
		sha := f.content
		if f.mode != "160000" {
			sha = blobOf(h.t, f.content)
		}
		c.Files = append(c.Files, githost.FileChange{Path: p, ChangeType: "ADDED", NewMode: &f.mode, NewSha: &sha})
	}
	c.Total = len(c.Files)
	return c
}

func (h *treeHost) Changes(ctx context.Context, repoID, commit, base string) (githost.Changes, error) {
	return h.ChangesFrom(ctx, repoID, commit, base, 0)
}

func (h *treeHost) ChangesFrom(_ context.Context, repoID, commit, base string, offset int) (githost.Changes, error) {
	if repoID != "repo-1" || commit != "fold" || base != githost.EmptyTree {
		h.t.Errorf("changes of %s %s against %s", repoID, commit, base)
	}
	h.pages++
	c := h.full()
	if !h.stuck {
		c.Files = c.Files[offset:]
	}
	if len(c.Files) > h.limit {
		c.Files, c.Truncated = c.Files[:h.limit], true
	}
	return c, nil
}

// Tree leaves the gitlinks out, as the githost does.
func (h *treeHost) Tree(_ context.Context, _, rev string) ([]string, error) {
	if rev != "fold" {
		h.t.Errorf("the tree at %s", rev)
	}
	var out []string
	for _, p := range h.sorted() {
		if h.files[p].mode != "160000" {
			out = append(out, p)
		}
	}
	return out, nil
}

func (h *treeHost) Raw(_ context.Context, _, rev, p string) ([]byte, error) {
	f, ok := h.files[p]
	if !ok || f.mode == "160000" || rev != "fold" {
		return nil, githost.ErrNotFound
	}
	h.raws = append(h.raws, p)
	return []byte(f.content), nil
}

// Diff answers the patch git writes of a file against the empty tree; one
// past the githost's 1 MiB cap comes without its text.
func (h *treeHost) Diff(_ context.Context, _, commit, base, p string) (githost.FileDiff, error) {
	f, ok := h.files[p]
	if !ok || commit != "fold" || base != githost.EmptyTree {
		return githost.FileDiff{}, githost.ErrNotFound
	}
	d := githost.FileDiff{Path: p, ChangeType: "ADDED"}
	if len(f.content) > 1<<20 {
		d.Truncated = true
		return d, nil
	}
	head := fmt.Sprintf("diff --git a/%s b/%s\nnew file mode %s\nindex 0000000..%s\n", p, p, f.mode, blobOf(h.t, f.content)[:7])
	if strings.ContainsRune(f.content, 0) {
		d.Diff = head + fmt.Sprintf("Binary files /dev/null and b/%s differ\n", p)
	} else {
		d.Diff = head + "--- /dev/null\n+++ b/" + p + "\n@@ -0,0 +1 @@\n+" + f.content + "\n"
	}
	return d, nil
}

func blobOf(t *testing.T, content string) string {
	t.Helper()
	in, err := automations.ManifestFromTree(automations.Kind{Name: "x", Paths: []string{"f"}}, githost.Changes{}, []string{"f"},
		func(string) (automations.TreeFile, error) {
			return automations.TreeFile{Mode: "100644", Content: []byte(content)}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(in.Manifest)[1]
}

// projectsServiceFold is a fold shaped like qits-projects-service's: a
// Java service with its Angular webui, migrations, pacts, the entity
// diagram and the screenshot baselines, some 3400 files in all, so the
// changes listing (cap 2000) is cut short. The kinds' outputs sit on both
// sides of the cut, among them an executable, a link, binary baselines and
// one file whose patch is past the githost's diff cap.
func projectsServiceFold() map[string]foldFixture {
	files := map[string]foldFixture{}
	add := func(p, mode, content string) { files[p] = foldFixture{mode, content} }
	add(".gitignore", "100644", "target/\n")
	add(".gitmodules", "100644", "[submodule \"webui\"]\n")
	add("mvnw", "100755", "#!/bin/sh\n")
	add("pom.xml", "100644", "<project/>\n")
	add(".config/qits/release.yml", "100644", "archetype: java-service\n")
	for i := range 14 {
		add(fmt.Sprintf("docs/database/entity-%02d.md", i), "100644", fmt.Sprintf("erDiagram\n  E%d ||--o{ F : x\n", i))
	}
	add("docs/database/render.sh", "100755", "#!/bin/sh\nqits database diagram\n")
	add("docs/database/latest.md", "120000", "entity-00.md")
	add("docs/database/schema.png", "100644", "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	for i := range 60 {
		add(fmt.Sprintf("pacts/qits-projects-service_consumer-%02d.json", i), "100644", fmt.Sprintf("{\"n\":%d}\n", i))
	}
	for pkg := range 54 {
		for c := range 30 {
			add(fmt.Sprintf("src/main/java/eu/wohlben/qits/projects/p%02d/Class%02d.java", pkg, c), "100644", fmt.Sprintf("class C%d_%d {}\n", pkg, c))
		}
		for c := range 15 {
			add(fmt.Sprintf("src/test/java/eu/wohlben/qits/projects/p%02d/Class%02dTest.java", pkg, c), "100644", fmt.Sprintf("class T%d_%d {}\n", pkg, c))
		}
	}
	for v := range 220 {
		add(fmt.Sprintf("src/main/resources/db/migration/V%d__change.sql", v+1), "100644", fmt.Sprintf("-- V%d\n", v+1))
	}
	add("src/main/webui/.gitignore", "100644", "node_modules/\n.angular/\n")
	add("src/main/webui/testing/browser/routes.json", "100644", "[\"/projects\"]\n")
	add("src/main/webui/testing/browser/renderer.txt", "100644", "chromium 131\n")
	for feature := range 25 {
		dir := fmt.Sprintf("src/main/webui/src/app/feature-%02d", feature)
		for c := range 10 {
			add(fmt.Sprintf("%s/part-%02d.component.ts", dir, c), "100644", fmt.Sprintf("export class P%d {}\n", c))
			add(fmt.Sprintf("%s/part-%02d.component.spec.ts", dir, c), "100644", fmt.Sprintf("describe('%d', () => {});\n", c))
		}
		for s := range 4 {
			add(fmt.Sprintf("%s/__screenshots__/view-%d.png", dir, s), "100644", fmt.Sprintf("\x89PNG\r\n\x1a\n\x00%c%c", feature, s))
		}
	}
	add("src/main/webui/src/app/feature-00/__screenshots__/update.sh", "100755", "#!/bin/sh\nnpm run screenshots\n")
	add("src/main/webui/src/app/feature-00/__screenshots__/current.png", "120000", "view-0.png")
	add("src/main/webui/src/app/feature-01/__screenshots__/trace.txt", "100644", strings.Repeat("frame\n", 200_000))
	add("src/main/webui", "160000", strings.Repeat("c", 40))
	return files
}

// checkEnv on a fold the githost lists only part of (qits-3764): the
// manifest comes from the fold's whole tree and is exactly the one an
// untruncated listing would give, for an output on either side of the cut.
func TestCheckEnvOnAFoldPastTheListingCap(t *testing.T) {
	files := projectsServiceFold()
	if len(files) < 3000 {
		t.Fatalf("a fold of %d files is no qits-projects-service", len(files))
	}
	for _, c := range []struct {
		kind  string
		limit int
	}{
		{"entity-diagram", 2000}, // the diagram listed, the webui's .gitignore not
		{"entity-diagram", 1},    // nothing of the kind listed
		{"screenshot-baselines", 2000},
		{"pacts-go", 2000},
	} {
		t.Run(fmt.Sprintf("%s-%d", c.kind, c.limit), func(t *testing.T) {
			h := &treeHost{t: t, files: files, limit: c.limit, stuck: true}
			s := &Service{Githost: h}
			env, err := s.checkEnv(context.Background(), store.ReleaseRequest{RepoID: "repo-1"}, store.ReleaseStepRun{Sha: "fold"},
				dsl.PlanStep{Builtin: dsl.BuiltinCheckOutputs, Kind: c.kind})
			if err != nil {
				t.Fatal(err)
			}
			k, _ := automations.KindOf(c.kind)
			want, err := automations.Manifest(k, h.full())
			if err != nil {
				t.Fatal(err)
			}
			got := env[automations.EnvCheckManifest]
			if env[automations.EnvCheckKind] != c.kind || got != want.Manifest {
				t.Fatalf("the manifest from the tree:\n%s\nwant:\n%s", got, want.Manifest)
			}
			if got == "" || strings.Count(got, "\n")+1 < 3 {
				t.Fatalf("a manifest of nothing: %q", got)
			}
			needed := func(p string) bool {
				return path.Base(p) == ".gitignore" || slices.ContainsFunc(k.Paths, func(g string) bool { return dsl.MatchGlob(g, p) })
			}
			listed := map[string]bool{}
			for _, f := range h.full().Files[:min(c.limit, len(files))] {
				listed[f.Path] = true
			}
			for _, p := range h.raws {
				if listed[p] || !needed(p) {
					t.Errorf("read %s, which the listing holds or the check does not need", p)
				}
			}
		})
	}
	// The kind's modes and binary files were read, not assumed.
	got := manifestOf(t, files, "screenshot-baselines")
	for _, line := range []string{
		"100755 " + blobOf(t, files["src/main/webui/src/app/feature-00/__screenshots__/update.sh"].content) + " src/main/webui/src/app/feature-00/__screenshots__/update.sh",
		"120000 " + blobOf(t, "view-0.png") + " src/main/webui/src/app/feature-00/__screenshots__/current.png",
		"100644 " + blobOf(t, files["src/main/webui/src/app/feature-03/__screenshots__/view-2.png"].content) + " src/main/webui/src/app/feature-03/__screenshots__/view-2.png",
		"100644 " + blobOf(t, files["src/main/webui/src/app/feature-01/__screenshots__/trace.txt"].content) + " src/main/webui/src/app/feature-01/__screenshots__/trace.txt",
	} {
		if !strings.Contains(got, line+"\n") && !strings.HasSuffix(got, line) {
			t.Errorf("the manifest lacks %q", line)
		}
	}
}

func manifestOf(t *testing.T, files map[string]foldFixture, kind string) string {
	t.Helper()
	s := &Service{Githost: &treeHost{t: t, files: files, limit: 2000, stuck: true}}
	env, err := s.checkEnv(context.Background(), store.ReleaseRequest{RepoID: "repo-1"}, store.ReleaseStepRun{Sha: "fold"},
		dsl.PlanStep{Builtin: dsl.BuiltinCheckOutputs, Kind: kind})
	if err != nil {
		t.Fatal(err)
	}
	return env[automations.EnvCheckManifest]
}

// checkEnvOf is what the check of kind is told of h's fold.
func checkEnvOf(h *treeHost, kind string) (map[string]string, error) {
	return (&Service{Githost: h}).checkEnv(context.Background(), store.ReleaseRequest{RepoID: "repo-1"}, store.ReleaseStepRun{Sha: "fold"},
		dsl.PlanStep{Builtin: dsl.BuiltinCheckOutputs, Kind: kind})
}

// qits-4158, qits-5211: a screenshot-baselines fold with .baselines/ has its
// references set told in QITS_CHECK_REFERENCES and their digests in
// QITS_CHECK_DIGESTS, never in the manifest, whose grammar the lagging
// release-tools binary reads. The listing is read page by page, so no file is
// read; one that stays truncated fails the check when it lacks a PNG's
// reference. A fold without .baselines/ is told neither.
func TestCheckEnvCarriesTheReferencesApart(t *testing.T) {
	files := map[string]foldFixture{
		".gitignore":                       {"100644", "/src/**/__screenshots__/\n"},
		".baselines/README.md":             {"100644", "references\n"},
		"src/testing/browser/renderer.txt": {"100644", "chromium\n"},
	}
	var ids []byte
	for i := range 7 {
		ref := fmt.Sprintf("sha256:%064d 3\n", i)
		files[fmt.Sprintf(".baselines/src/a/__screenshots__/s/%d.png.ref", i)] = foldFixture{"100644", ref}
		id, err := hex.DecodeString(blobOf(t, ref))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id[:8]...)
	}
	for limit, pages := range map[int]int{100: 1, 3: 4, 1: 10} {
		h := &treeHost{t: t, files: files, limit: limit}
		env, err := checkEnvOf(h, "screenshot-baselines")
		if err != nil {
			t.Fatal(err)
		}
		k, _ := automations.KindOf("screenshot-baselines")
		want, err := automations.Manifest(k, h.full())
		if err != nil || want.References == "" {
			t.Fatalf("the fold's references: %+v %v", want, err)
		}
		manifest := env[automations.EnvCheckManifest]
		if env[automations.EnvCheckReferences] != want.References || env[automations.EnvCheckDigests] != base64.StdEncoding.EncodeToString(ids) ||
			strings.Contains(manifest, "references") || strings.Contains(manifest, want.References) || !strings.Contains(manifest, " src/testing/browser/renderer.txt") {
			t.Fatalf("limit %d: %v", limit, env)
		}
		if h.pages != pages || len(h.raws) != 0 {
			t.Fatalf("limit %d: %d pages, want %d; read %v", limit, h.pages, pages, h.raws)
		}
	}
	// The first page holds the README and four of the seven references.
	h := &treeHost{t: t, files: files, limit: 5, stuck: true}
	if env, err := checkEnvOf(h, "screenshot-baselines"); err == nil || !strings.Contains(err.Error(), ".baselines/src/a/__screenshots__/s/4.png.ref") {
		t.Fatalf("a listing that stays truncated: %v %v", env, err)
	}
	for _, p := range h.raws {
		if strings.HasPrefix(p, ".baselines/") {
			t.Errorf("read %s", p)
		}
	}
	// Every PNG reference listed, the rest from the tree.
	h = &treeHost{t: t, files: files, limit: 8, stuck: true}
	if env, err := checkEnvOf(h, "screenshot-baselines"); err != nil || env[automations.EnvCheckDigests] != base64.StdEncoding.EncodeToString(ids) {
		t.Fatalf("a truncated listing with every reference: %v %v", env, err)
	}
	for p := range files {
		if strings.HasPrefix(p, ".baselines/") {
			delete(files, p)
		}
	}
	env, err := checkEnvOf(&treeHost{t: t, files: files, limit: 100}, "screenshot-baselines")
	_, refs := env[automations.EnvCheckReferences]
	if _, digests := env[automations.EnvCheckDigests]; err != nil || refs || digests {
		t.Fatalf("a fold without .baselines/: %v %v", env, err)
	}
}

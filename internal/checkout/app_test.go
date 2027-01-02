package checkout_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

const appRelease = "archetype: app\nartifacts:\n  - { type: docker, name: qits/x }\n  - { type: go, name: qits-x, path: golib }\n"

// appSteps are an app's steps in small: the fold's build says it is the
// fold's, and `npm run build`, which only a release runs, says so.
const appSteps = `dependencies:
  - name: npm packages
    key: [package-lock.json]
    script: "true"
build:
  - name: build and test
    script: mkdir -p dist/x/server && echo fold > dist/x/server/server.mjs
`

func appRepository(version string) map[string]string {
	return map[string]string{
		".config/qits/release.yml": appRelease, ".config/qits/release-steps.yml": appSteps,
		"package.json": `{"name":"x","version":"` + version + `","scripts":{"build":"mkdir -p dist/x/server && echo release > dist/x/server/server.mjs"}}` + "\n",
	}
}

// worktreeImages are images built from the release's worktree, once its
// steps before them ran.
type worktreeImages struct{ *routedImages }

func (worktreeImages) NeedsWorktree() bool { return true }

func (worktreeImages) Stored(context.Context, checkout.ImageBuild) (checkout.ImageState, error) {
	return checkout.ImageState{}, nil
}

// qits-5522: the image of an app without a Dockerfile is built from the
// release's worktree with the platform's Dockerfile, and holds the app the
// fold built; one whose release commit changes more than the version is
// built from that commit.
func TestAnAppWithoutADockerfileShipsWhatItsFoldBuilt(t *testing.T) {
	parallel(t)
	for _, c := range []struct{ name, path, now, app string }{
		{"the version alone", "package.json", appRepository(relVersion)["package.json"], "fold\n"},
		{"another file", "README.md", "new\n", "release\n"},
	} {
		t.Run(strings.ReplaceAll(c.name, " ", "-"), func(t *testing.T) {
			f := newFixture(t)
			r, fold := f.lendable(appRepository("2026.1.1"))
			r, rel := f.tagRelease(r, fold, f.repo.Commit(r.FoldBranch, c.path, c.now), c.path)
			b := &routedImages{states: map[string]checkout.ImageState{"qits/x": {State: checkout.ImageBuilding, Detail: "lease 7"}}}
			f.s.Builds = worktreeImages{b}
			f.until("the image is asked for", func() bool {
				out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
				if err != nil || out.State == requests.PhaseFailed || out.State == requests.PhaseBlocked {
					t.Fatalf("%+v %v\n%s", out, err, f.describe())
				}
				return len(b.builds) > 0
			})
			ib := b.builds[0]
			if ib.DockerfileDir != dsl.AppImageDir || ib.Dockerfile != "Dockerfile" || ib.Target != "" || ib.GitURL != "" || ib.RepoName != "" ||
				ib.Worktree != "fold" || ib.MemoryMB > checkout.DefaultImageBuildMB {
				t.Fatalf("%+v", ib)
			}
			at := filepath.Join(f.sys.volume, "fold", dsl.AppImageDir)
			if app, _ := os.ReadFile(at + "/bundle/server/server.mjs"); string(app) != c.app {
				t.Fatalf("the image holds %q, want %q\n%s", app, c.app, f.describe())
			}
			if d, _ := os.ReadFile(at + "/Dockerfile"); string(d) != string(dsl.AppDockerfile) {
				t.Fatalf("%s", d)
			}
		})
	}
}

// An app that declares its own Dockerfile is planned as before: nothing is
// kept, and its image is built from that file. One without build.dockerfile
// uses the platform image even when a leftover docker/Dockerfile sits on disk
// (qits-3026).
func TestAnAppWithADockerfileKeepsItsBuild(t *testing.T) {
	f := newFixture(t)
	r, rel := f.declaredRelease("archetype: app\nartifacts:\n  - { type: docker, name: qits/x, build: { dockerfile: docker/Dockerfile } }\n")
	b := &routedImages{states: map[string]checkout.ImageState{"qits/x": {State: checkout.ImageBuilding, Detail: "lease 7"}}}
	f.s.Builds = b
	if _, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
		t.Fatal(err)
	}
	if len(b.builds) != 1 || b.builds[0].DockerfileDir != "docker" {
		t.Fatalf("%+v", b.builds)
	}
	f.pass()
	for _, s := range f.steps(r.ID) {
		if s.Step == dsl.AppKeepStep || s.Step == dsl.AppBundleStep {
			t.Fatalf("%+v", s)
		}
	}
}

func TestAnAppWithoutBuildDockerfileIgnoresDiskDockerfile(t *testing.T) {
	f := newFixture(t)
	r, rel := f.declaredRelease("archetype: app\nartifacts:\n  - { type: docker, name: qits/x }\n")
	b := &routedImages{states: map[string]checkout.ImageState{"qits/x": {State: checkout.ImageBuilding, Detail: "lease 7"}}}
	f.s.Builds = b
	if _, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
		t.Fatal(err)
	}
	if len(b.builds) != 1 || b.builds[0].DockerfileDir != dsl.AppImageDir {
		t.Fatalf("%+v, want DockerfileDir %q", b.builds, dsl.AppImageDir)
	}
}

// qits-5664: `publish/app bundle` asks for its declared memory whenever its
// volume holds no kept bundle of the fold (for instance, when the fold ran
// on one node and the publish runs on another, or when the release commit
// changes more than the version), and still asks for its small learned
// figure when it only copies a kept bundle.
func TestAppBundleMemoryDependsOnKeptBundle(t *testing.T) {
	parallel(t)
	f := newFixture(t)
	c := f.clock()
	f.s.Releases = tagReads{gitGithost: f.gh}
	f.sys.shim = f.t.TempDir()
	shim := "#!/bin/sh\nif [ \"$1\" = publish-artifacts ]; then\n" +
		"  echo \"$QITS_STEP_NONCE \"'qits-release-publish: {\"artifacts\":[{\"id\":\"a1\",\"type\":\"go\",\"name\":\"qits-x\",\"version\":\"" + relGo + "\",\"outcome\":\"published\"}]}'\n" +
		"  exit 0\nfi\nexec " + filepath.Join(binDir(t), "qits-release-service") + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(f.sys.shim, "qits-release-service"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	tgt := f.usePipeline(4)
	tgt.Capacity = 20000
	cg := fakeCgroup(t)
	setPeak := func(bytes string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(cg, "memory.current"), []byte(bytes+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tgt.Env = append(tgt.Env, "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
	// Each (work key, target) has its own volume directory, so a request
	// moved from target-1 to target-2 lands on an empty volume with no kept
	// bundle from the fold.
	base := t.TempDir()
	targetOf := func(workKey string) string {
		f.sys.mu.Lock()
		defer f.sys.mu.Unlock()
		return f.sys.heldVolume(workKey).TargetID
	}
	tgt.Where = targetOf
	tgt.Volume = func(workKey string) string {
		d := filepath.Join(base, workKey, targetOf(workKey))
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		return d
	}

	pkgJSON := func(version string) string {
		// When `npm run build` runs, spike the fake cgroup to 3700 MiB
		// (3600 MiB working set) so we also verify an unkept full build
		// does not raise the learned figure of later copying runs.
		return `{"name":"x","version":"` + version + `","scripts":{"build":"echo 3879731200 > \"$QITS_MEMORY_CGROUP/memory.current\"; mkdir -p dist/x/server && echo release > dist/x/server/server.mjs"}}` + "\n"
	}

	runRelease := func(version, editPath, editContent string, moveNode bool) (checkout.StepView, string) {
		t.Helper()
		// 150 MiB total less 100 MiB file cache = 50 MiB working set ->
		// learned figure 50 + 256 = 306 -> 320 MB.
		setPeak("157286400")
		r := f.open(requests.Pending)
		f.repo.Commit(r.FoldBranch, ".config/qits/release.yml", appRelease)
		f.repo.Commit(r.FoldBranch, ".config/qits/release-steps.yml", appSteps)
		f.repo.Commit(r.FoldBranch, "golib/x.go", "package x\n")
		f.repo.Commit(r.FoldBranch, "golib/go.mod", "module qits.example.org/qits-x\n\ngo 1.27\n")
		f.repo.Commit(r.FoldBranch, "package.json", pkgJSON("2026.1.1"))
		fold := f.fold(r, requests.Folded, map[string]string{"VERSION": version + "\n"})
		f.untilLong("the fold is built", f.foldIs(r.ID, checkout.Ready))
		r = f.request(r.ID)

		if moveNode {
			key := f.view(r.ID).Volume.WorkKey
			f.sys.lose(key)
			c.add(time.Minute)
			f.untilLong("volume held on target-2", f.heldOnTarget2(r.ID))
		}

		sha := f.repo.Commit(r.FoldBranch, editPath, editContent)
		gv := "v0." + strings.Replace(version, ".", "", 1)
		rel, err := f.q.InsertRelease(f.ctx, store.InsertReleaseParams{
			RequestID: r.ID, FoldSha: fold, Mode: "LIVE", Stage: requests.StagePublishing,
			Version: version, GoVersion: &gv, Tag: version, Plan: []byte("{}"), CreatedAt: f.s.Now(),
		})
		if err != nil {
			t.Fatal(err)
		}
		var p release.Plan
		p.Edits = append(p.Edits, release.Edit{Path: editPath})
		rel.Plan, _ = json.Marshal(p)
		rel.ReleaseSha = &sha
		if _, err := f.s.DB.Exec(f.ctx, "update release_release set plan = $1, release_sha = $2 where id = $3", rel.Plan, sha, rel.ID); err != nil {
			t.Fatal(err)
		}
		gitserver.Git(t, f.repo.Bare(), "tag", "-f", version, sha)
		if _, err := f.s.DB.Exec(f.ctx, "update release_request set state = 'RELEASED', version = $1 where id = $2", version, r.ID); err != nil {
			t.Fatal(err)
		}
		r = f.request(r.ID)

		b := &routedImages{states: map[string]checkout.ImageState{"qits/x": {State: checkout.ImageBuilding, Detail: "lease 7"}}}
		f.s.Builds = worktreeImages{b}
		f.untilLong("the image is asked for", func() bool {
			out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
			if err != nil || out.State == requests.PhaseFailed || out.State == requests.PhaseBlocked {
				t.Fatalf("%+v %v\n%s", out, err, f.describe())
			}
			return len(b.builds) > 0
		})
		step := f.step(r.ID, apigen.ReleaseWorktreeKindRelease.String(), dsl.AppBundleStep)
		vol := tgt.Volume(f.view(r.ID).Volume.WorkKey)
		app, _ := os.ReadFile(filepath.Join(vol, "fold", dsl.AppImageDir, "bundle", "server", "server.mjs"))
		// End the request so its volume does not accumulate.
		f.setState(r.ID, requests.Withdrawn, nil)
		f.pass()
		return step, string(app)
	}

	// 1. First release (same node): no history yet, asks declared 6000 MB,
	// copies the fold's bundle and teaches ~50 MB (learned 320 MB).
	first, app := runRelease("2026.1228.1", "package.json", pkgJSON("2026.1228.1"), false)
	if first.MemoryMb == nil || *first.MemoryMb != dsl.AppBundleMB || first.Attempt != 1 || app != "fold\n" {
		t.Fatalf("first release: mem=%v attempt=%d app=%q", first.MemoryMb, first.Attempt, app)
	}

	// 2. Second release (same node, kept bundle present): only copies, so
	// it asks for its small learned figure (320 MB).
	copied, app := runRelease("2026.1228.2", "package.json", pkgJSON("2026.1228.2"), false)
	if copied.MemoryMb == nil || *copied.MemoryMb != 320 || copied.Attempt != 1 || app != "fold\n" {
		t.Fatalf("same-node copy: mem=%v attempt=%d app=%q (want 320 MB, fold)", copied.MemoryMb, copied.Attempt, app)
	}

	// 3. Third release (build on target-1, publish on target-2): target-2's
	// volume holds no kept bundle, so it asks declared 6000 MB and builds
	// the app from the release commit on attempt 1.
	moved, app := runRelease("2026.1228.3", "package.json", pkgJSON("2026.1228.3"), true)
	if moved.MemoryMb == nil || *moved.MemoryMb != dsl.AppBundleMB || moved.Attempt != 1 || app != "release\n" {
		t.Fatalf("cross-node publish: mem=%v attempt=%d app=%q (want %d MB, release)", moved.MemoryMb, moved.Attempt, app, dsl.AppBundleMB)
	}

	// 4. Fourth release (same node, kept bundle present): still asks for
	// little memory (320 MB), not raised by the cross-node full build.
	afterMove, app := runRelease("2026.1228.4", "package.json", pkgJSON("2026.1228.4"), false)
	if afterMove.MemoryMb == nil || *afterMove.MemoryMb != 320 || afterMove.Attempt != 1 || app != "fold\n" {
		t.Fatalf("same-node copy after cross-node build: mem=%v attempt=%d app=%q (want 320 MB, fold)", afterMove.MemoryMb, afterMove.Attempt, app)
	}

	// 5. Fifth release (same node, release commit changes another file):
	// QITS_APP_FOLD is not set, so it asks declared 6000 MB and builds.
	otherFile, app := runRelease("2026.1228.5", "README.md", "changed\n", false)
	if otherFile.MemoryMb == nil || *otherFile.MemoryMb != dsl.AppBundleMB || otherFile.Attempt != 1 || app != "release\n" {
		t.Fatalf("non-version release commit: mem=%v attempt=%d app=%q (want %d MB, release)", otherFile.MemoryMb, otherFile.Attempt, app, dsl.AppBundleMB)
	}
}

// qits-6230: AppBundleStep reuses the fold's built app bundle (QITS_APP_FOLD)
// when the release commit only edits version files plus
// docs/release-notes/<version>/* — unless angular.json or package.json
// references "release-notes", in which case it rebuilds from the release commit.
func TestAppBundleReuseWithReleaseNotesFiles(t *testing.T) {
	parallel(t)
	for _, c := range []struct {
		name        string
		angularJSON string
		wantApp     string
	}{
		{"ignores release-notes", `{"projects":{"x":{}}}` + "\n", "fold\n"},
		{"bundles release-notes", `{"projects":{"x":{"assets":["docs/release-notes"]}}}` + "\n", "release\n"},
	} {
		t.Run(strings.ReplaceAll(c.name, " ", "-"), func(t *testing.T) {
			f := newFixture(t)
			files := appRepository("2026.1.1")
			files["angular.json"] = c.angularJSON
			r, fold := f.lendable(files)
			relPath := release.ReleaseNotesPrefix(relVersion) + "CHANGELOG.md"
			sha := f.repo.Commit(r.FoldBranch, relPath, "# x "+relVersion+"\n\nassociated tickets:\n")
			r, rel := f.tagRelease(r, fold, sha, relPath)
			b := &routedImages{states: map[string]checkout.ImageState{"qits/x": {State: checkout.ImageBuilding, Detail: "lease 7"}}}
			f.s.Builds = worktreeImages{b}
			f.until("the image is asked for", func() bool {
				out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
				if err != nil || out.State == requests.PhaseFailed || out.State == requests.PhaseBlocked {
					t.Fatalf("%+v %v\n%s", out, err, f.describe())
				}
				return len(b.builds) > 0
			})
			at := filepath.Join(f.sys.volume, "fold", dsl.AppImageDir)
			if app, _ := os.ReadFile(at + "/bundle/server/server.mjs"); string(app) != c.wantApp {
				t.Fatalf("the image holds %q, want %q\n%s", app, c.wantApp, f.describe())
			}
		})
	}
}

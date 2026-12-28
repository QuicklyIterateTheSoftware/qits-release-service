package checkout_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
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

// An app that brings a Dockerfile is planned as before: nothing is kept, and
// its image is built from that file.
func TestAnAppWithADockerfileKeepsItsBuild(t *testing.T) {
	f := newFixture(t)
	r, rel := f.declaredRelease("archetype: app\nartifacts:\n  - { type: docker, name: qits/x }\n")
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

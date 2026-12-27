package dsl

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

func TestAppImageProvided(t *testing.T) {
	const app = "archetype: app\nartifacts:\n  - { type: docker, name: qits/x"
	for name, c := range map[string]struct {
		release string
		want    bool
	}{
		"an app":                  {app + ", sbom: .sbom/sbom.json }\n", true},
		"with other build fields": {app + ", build: { latest: true } }\n", true},
		"its own Dockerfile":      {app + ", build: { dockerfile: a/Dockerfile } }\n", false},
		"a stage of its own":      {app + ", build: { target: x } }\n", false},
		"no image":                {"archetype: app\n", false},
		"another archetype":       {strings.Replace(app, "app", "oci", 1) + " }\n", false},
	} {
		if got, err := AppImageProvided([]byte(c.release)); err != nil || got != c.want {
			t.Errorf("%s: %v %v", name, got, err)
		}
	}
	if got, err := AppImageProvided([]byte("\tx")); err == nil || got {
		t.Errorf("not YAML: %v %v", got, err)
	}
}

// The fold keeps the app right after it made it; the release's bundle step
// replaces the image build and the source map export of the archetype, and
// a publish step of the repository stays.
func TestWithAppImageReplacesTheImageBuilds(t *testing.T) {
	arch := mustArchetype(t, base)
	arch.Steps[Publish] = append(arch.Steps[Publish], Step{Name: "push the image", MemoryMB: 6000, Buildkit: true, Script: "buildctl build\n"})
	over := mustOverrides(t, "publish:\n  - { name: mine, memory: 100, buildkit: true, script: echo mine }\n")
	for _, maps := range []bool{true, false} {
		plain, err := Compose(arch, over, Inputs{HasSourcemaps: maps})
		if err != nil {
			t.Fatal(err)
		}
		before := plain.Text()
		p := WithAppImage(plain)
		if !p.AppImage || plain.AppImage || plain.Text() != before {
			t.Fatal("the plan it was made from changed")
		}
		names := func(ph Phase) (out []string) {
			for _, x := range p.Phases {
				if x.Phase == ph {
					for _, s := range x.Steps {
						out = append(out, s.Name)
					}
				}
			}
			return out
		}
		if got := names(Publish); slices.Contains(got, "push the image") || slices.Contains(got, ExportSourcemapsStep) ||
			slices.Index(got, "mine") < 0 || slices.Index(got, "mine")+1 != slices.Index(got, AppBundleStep) {
			t.Errorf("publish: %q", got)
		}
		b := step(t, p, Publish, AppBundleStep)
		if b.MemoryMB != AppBundleMB || b.LimitMB != AppBundleMB || b.Buildkit || strings.HasPrefix(b.Script, "export QITS_APP_SOURCEMAPS=1\n") != maps {
			t.Errorf("%+v", b)
		}
		if got := names(Build); slices.Index(got, AppKeepStep) != slices.Index(got, "build and test")+1 || !slices.Contains(got, "build and test") {
			t.Errorf("build: %q", got)
		}
	}
}

// appTree is a volume with a fold whose build left files.
type appTree struct {
	*volume
	bin string
}

const (
	appFold    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	appVersion = "2026.1227.2"
)

var appFiles = map[string]string{
	"dist/x/server/server.mjs":     "serve\n",
	"dist/x/server/server.mjs.map": "{}",
	"dist/x/browser/main-A.js":     "main\n",
	"dist/x/browser/main-A.js.map": "{\"main\":1}",
	"dist/x/browser/sub/b.js.map":  "{\"b\":1}",
}

func newAppTree(t *testing.T, files map[string]string) *appTree {
	a := &appTree{volume: newVolume(t, gitserver.New(t)), bin: t.TempDir()}
	for _, tool := range []string{"npm", "pnpm"} {
		write(t, a.bin+"/"+tool, "#!/bin/sh\necho \"BUILT by "+tool+" $*\"\n[ -z \"$NO_DIST\" ] || exit 0\n"+
			"mkdir -p dist/x/server dist/x/browser && echo anew > dist/x/server/server.mjs && echo '{}' > dist/x/browser/new.js.map\n", 0o755)
	}
	a.env = append(a.env, "PATH="+a.bin+":"+os.Getenv("PATH"))
	write(t, a.root+"/fold/package.json", `{"name":"x","version":"2026.1227.1"}`, 0o644)
	for p, c := range files {
		write(t, filepath.Join(a.root, "fold", p), c, 0o644)
	}
	return a
}

func (a *appTree) keep(t *testing.T) string {
	t.Helper()
	out, code := a.run(platformFileStep(Build, AppKeepStep, "app-keep.sh", 1), map[string]string{"QITS_WORKTREE": "/workspace/fold", "QITS_CI_SHA": appFold})
	if code != 0 {
		t.Fatalf("%d\n%s", code, out)
	}
	return out
}

func (a *appTree) bundle(t *testing.T, env map[string]string) (string, int) {
	t.Helper()
	p, err := Compose(mustArchetype(t, base), nil, Inputs{HasSourcemaps: env["maps"] != "no"})
	if err != nil {
		t.Fatal(err)
	}
	e := map[string]string{"QITS_WORKTREE": "/workspace/fold", "QITS_VERSION": appVersion, AppFoldEnv: appFold}
	maps.Copy(e, env)
	return a.run(step(t, WithAppImage(p), Publish, AppBundleStep), e)
}

func (a *appTree) read(p string) string {
	b, _ := os.ReadFile(filepath.Join(a.root, p))
	return string(b)
}

// The app the fold built becomes the image's context after the move removed
// dist/: every file but the maps, which are published flat.
func TestTheReleaseShipsTheAppItsFoldBuilt(t *testing.T) {
	a := newAppTree(t, appFiles)
	a.keep(t)
	mustDo(t, os.RemoveAll(a.root+"/fold/dist"))
	for range 2 { // a rerun finds the kept app again
		out, code := a.bundle(t, nil)
		if code != 0 || strings.Contains(out, "BUILT") {
			t.Fatalf("%d\n%s", code, out)
		}
		if got := snapshot(t, a.root+"/fold/.qits-app/bundle"); !slices.Equal(got, []string{"./", "browser/", "browser/main-A.js = main\n", "browser/sub/", "server/", "server/server.mjs = serve\n"}) {
			t.Fatalf("%q", got)
		}
		if got := snapshot(t, a.root+"/fold/.qits-sourcemaps"); !slices.Equal(got, []string{"./", "b.js.map = {\"b\":1}", "main-A.js.map = {\"main\":1}"}) {
			t.Fatalf("%q", got)
		}
	}
	if a.read("fold/.qits-app/Dockerfile") != string(AppDockerfile) || a.read("fold/.qits-app/Dockerfile.dockerignore") != "*\n!.qits-app/bundle\n" {
		t.Fatalf("%s\n%s", a.read("fold/.qits-app/Dockerfile"), a.read("fold/.qits-app/Dockerfile.dockerignore"))
	}
}

// Whenever the fold's app may not be the release's, the release builds one.
func TestTheReleaseBuildsTheAppWhenTheFoldsIsNotItsOwn(t *testing.T) {
	for name, c := range map[string]struct {
		files map[string]string
		env   map[string]string
		after func(a *appTree)
		why   string
	}{
		"more than the version changed": {env: map[string]string{AppFoldEnv: ""}, why: "changes more than its version"},
		"another volume":                {after: func(a *appTree) { mustDo(t, os.RemoveAll(a.root+"/bundle")) }, why: "holds no build of the fold"},
		"an older fold's build":         {env: map[string]string{AppFoldEnv: strings.Repeat("b", 40)}, why: "is of " + appFold},
		"the version is in the app":     {files: map[string]string{"dist/x/browser/v.js": "v='2026.1227.1'"}, why: "holds the version it was built with"},
	} {
		t.Run(name, func(t *testing.T) {
			files := maps.Clone(appFiles)
			maps.Copy(files, c.files)
			a := newAppTree(t, files)
			a.keep(t)
			if c.after != nil {
				c.after(a)
			}
			out, code := a.bundle(t, c.env)
			if code != 0 || !strings.Contains(out, c.why) || !strings.Contains(out, "BUILT by npm run build") {
				t.Fatalf("%d\n%s", code, out)
			}
			if a.read("fold/.qits-app/bundle/server/server.mjs") != "anew\n" || a.read("fold/.qits-app/bundle/browser/main-A.js") != "" {
				t.Fatalf("the fold's app is in the image\n%s", out)
			}
		})
	}
	// A pnpm repository is built by pnpm.
	a := newAppTree(t, map[string]string{"pnpm-lock.yaml": ""})
	if out, code := a.bundle(t, nil); code != 0 || !strings.Contains(out, "BUILT by pnpm run build") {
		t.Fatalf("%d\n%s", code, out)
	}
}

// A new fold's build that left nothing keeps nothing of the one before.
func TestAFoldWithoutADistKeepsNoOlderApp(t *testing.T) {
	a := newAppTree(t, appFiles)
	a.keep(t)
	mustDo(t, os.RemoveAll(a.root+"/fold/dist"))
	if out := a.keep(t); !strings.Contains(out, "left no dist/") {
		t.Fatal(out)
	}
	if _, err := os.Stat(a.root + "/bundle"); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

// What must never ship, or be published, fails the release and says why.
func TestAnAppThatCannotShipFailsItsRelease(t *testing.T) {
	for name, c := range map[string]struct {
		files, env map[string]string
		drop       []string
		want       string
	}{
		"no server":            {drop: []string{"dist/x/server/server.mjs"}, want: "must leave exactly one"},
		"two apps":             {files: map[string]string{"dist/y/server/server.mjs": "y"}, want: "must leave exactly one"},
		"an empty server":      {files: map[string]string{"dist/x/server/server.mjs": ""}, want: "must leave exactly one"},
		"no maps":              {drop: []string{"dist/x/browser/main-A.js.map", "dist/x/browser/sub/b.js.map"}, want: "wrote none under browser/"},
		"two maps of one name": {files: map[string]string{"dist/x/browser/sub/main-A.js.map": "{}"}, want: "share a name: main-A.js.map"},
		"a map that is named":  {files: map[string]string{"dist/x/browser/main-A.js": "x\n//# sourceMappingURL=main-A.js.map\n"}, want: "names its source map"},
		"a build of nothing":   {env: map[string]string{AppFoldEnv: "", "NO_DIST": "1"}, want: "no app to make an image of"},
	} {
		t.Run(name, func(t *testing.T) {
			files := maps.Clone(appFiles)
			maps.Copy(files, c.files)
			for _, p := range c.drop {
				delete(files, p)
			}
			a := newAppTree(t, files)
			a.keep(t)
			out, code := a.bundle(t, c.env)
			if code == 0 || !strings.Contains(out, c.want) {
				t.Fatalf("%d\n%s", code, out)
			}
			if a.read("fold/.qits-app/Dockerfile") != "" {
				t.Fatal("it left a Dockerfile, so an image could be built")
			}
		})
	}
	// Without a declared docs site nothing is asked of the maps, and none ships.
	a := newAppTree(t, map[string]string{"dist/x/server/server.mjs": "s", "dist/x/server/a.map": "{}"})
	a.keep(t)
	if out, code := a.bundle(t, map[string]string{"maps": "no"}); code != 0 || a.read("fold/.qits-app/bundle/server/a.map") != "" {
		t.Fatalf("%d\n%s", code, out)
	}
}

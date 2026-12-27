package archetypes

import (
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
)

// pnpmInstalls are the app's scripts that install a pnpm repository (qits-5494).
func pnpmInstalls(t *testing.T) []npmInstall {
	t.Helper()
	a, err := Load("app")
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(a.Steps[dsl.Dependencies], func(s dsl.Step) bool { return strings.Contains(s.Script, "pnpm install") })
	k, ok := automations.KindOf("screenshot-baselines")
	if i < 0 || !ok {
		t.Fatal("the app recipe or the screenshot automation has no pnpm install")
	}
	s := a.Steps[dsl.Dependencies][i]
	if !slices.Contains(s.Key, "pnpm-lock.yaml") || !slices.Contains(s.Key, "package-lock.json") {
		t.Errorf("the step's key is %q; a changed lockfile of either tool must run it", s.Key)
	}
	return []npmInstall{
		{"app", ".", dsl.PlanStep{Phase: dsl.Dependencies, Name: s.Name, Script: s.Script}},
		{"screenshot-baselines", ".", dsl.PlanStep{Phase: dsl.Automation, Name: k.Name, Script: k.Script}},
	}
}

// pnpmTree is a repository of npmPackages with a pnpm-lock.yaml.
func pnpmTree(t *testing.T) string {
	t.Helper()
	tree, deps := t.TempDir(), map[string]string{}
	var names []string
	for name := range npmPackages {
		deps[name] = "1.0.0"
		names = append(names, name)
	}
	sort.Strings(names)
	var importers, packages, snapshots strings.Builder
	for _, name := range names {
		sum := sha512.Sum512(npmTarball(t, name))
		fmt.Fprintf(&importers, "      '%s':\n        specifier: 1.0.0\n        version: 1.0.0\n", name)
		fmt.Fprintf(&packages, "  '%s@1.0.0':\n    resolution: {integrity: sha512-%s}\n", name, base64.StdEncoding.EncodeToString(sum[:]))
		fmt.Fprintf(&snapshots, "  '%s@1.0.0': {}\n", name)
	}
	manifest, err := json.Marshal(map[string]any{"name": "app", "version": "1.0.0", "packageManager": "pnpm@10.33.0",
		"dependencies": deps, "scripts": map[string]string{"test:browser": "true"}})
	if err != nil {
		t.Fatal(err)
	}
	for file, content := range map[string]string{
		"package.json": string(manifest),
		"pnpm-lock.yaml": "lockfileVersion: '9.0'\n\nsettings:\n  autoInstallPeers: true\n  excludeLinksFromLockfile: false\n\n" +
			"importers:\n\n  .:\n    dependencies:\n" + importers.String() + "\npackages:\n\n" + packages.String() + "\nsnapshots:\n\n" + snapshots.String(),
		// As qits-landing-app commits it; what the step is told comes first.
		".npmrc": "registry=https://" + ownRegistry + "/artifacts/npm/npmjs/\n@qits:registry=https://" + ownRegistry + "/artifacts/npm/npm/\n",
	} {
		if err := os.WriteFile(filepath.Join(tree, file), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return tree
}

// With pnpm itself: each package comes from where the step is told, and a
// second worktree of the request fetches nothing. Whether pnpm links or clones
// from the store is the filesystem's: on ZFS it clones.
func TestAPnpmAppInstallsThroughTheRequestsStore(t *testing.T) {
	if _, err := exec.LookPath("pnpm"); err != nil {
		t.Fatal("pnpm is not on PATH; the ci-slot image has it")
	}
	noStepRegistries(t)
	n := newNpmNet(t)
	bin, ci := npmBin(t, true)
	for _, in := range pnpmInstalls(t) {
		for host, env := range map[string][]string{ownRegistry: nil, strings.TrimPrefix(n.mirror, "http://"): throughMirror(n.mirror)} {
			n.mu.Lock()
			n.asked, n.other = nil, nil
			n.mu.Unlock()
			store := t.TempDir()
			env = slices.Concat(n.env, []string{"npm_config_store_dir=" + store, "pnpm_config_store_dir=" + store, "npm_config_cache=" + t.TempDir()}, env)
			for range 2 {
				tree := pnpmTree(t)
				out, _, err := tryStep(t, in.step, tree, bin, env...)
				if err != nil {
					t.Fatalf("%s from %s: %v\n%s", in.name, host, err, out)
				}
				if _, err := os.Stat(filepath.Join(tree, "node_modules", "plain", "package.json")); err != nil {
					t.Fatalf("%s from %s: %v\n%s", in.name, host, err, out)
				}
			}
			var want []string
			for name := range npmPackages {
				want = append(want, host+" "+tarballPath(name))
			}
			slices.Sort(want)
			n.mu.Lock()
			slices.Sort(n.asked)
			if !slices.Equal(n.asked, want) {
				t.Errorf("%s from %s: fetched %q, want each once: %q", in.name, host, n.asked, want)
			}
			n.mu.Unlock()
		}
	}
	if b, err := os.ReadFile(ci); err == nil {
		t.Errorf("a pnpm repository ran npm ci: %s", b)
	}
}

// A worktree npm installed, or one that lost files, is installed anew.
func TestAPnpmAppReplacesWhatIsInNodeModules(t *testing.T) {
	noStepRegistries(t)
	n := newNpmNet(t)
	bin, _ := npmBin(t, true)
	tree, in := pnpmTree(t), pnpmInstalls(t)[0]
	left := filepath.Join(tree, "node_modules", "left", "package.json")
	if err := os.MkdirAll(filepath.Dir(left), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(left, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	env := slices.Concat(n.env, []string{"npm_config_store_dir=" + t.TempDir()}, throughMirror(n.mirror))
	plain := filepath.Join(tree, "node_modules", "plain", "package.json")
	for range 2 {
		out, _, err := tryStep(t, in.step, tree, bin, env...)
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if _, err := os.Stat(plain); err != nil {
			t.Fatalf("not installed: %v\n%s", err, out)
		}
		if _, err := os.Stat(left); err == nil {
			t.Error("what npm left is still there")
		}
		real, err := filepath.EvalSymlinks(plain)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(real); err != nil {
			t.Fatal(err)
		}
	}
}

// The image build of a pnpm app is told the npm repository, never the
// registry's root, which pnpm could not read.
func TestAPnpmAppsImageBuildIsToldTheNpmRepository(t *testing.T) {
	noStepRegistries(t)
	a, err := Load("app")
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(a.Steps[dsl.Publish], func(s dsl.Step) bool { return strings.Contains(s.Script, "buildctl build") })
	step := dsl.PlanStep{Phase: dsl.Publish, Name: a.Steps[dsl.Publish][i].Name, Script: a.Steps[dsl.Publish][i].Script}
	release := "archetype: app\nartifacts:\n  - { type: docker, name: qits/x, sbom: .sbom/sbom.json }\n  - { type: docs, name: \"@sourcemaps/x\" }\n"
	dir := repoDir(t, release, false)
	if err := os.WriteFile(filepath.Join(dir, "pnpm-lock.yaml"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	bin := fakeTools(t, "buildctl", "npm")
	out, _, err := tryStep(t, step, dir, bin, "QITS_IMAGE_REPOSITORY=qits", "QITS_PUBLISH_TOKEN_COMMAND=", toldPrefix)
	if err == nil || !strings.Contains(out, "holds no .map file") {
		t.Fatalf("%v\n%s", err, out)
	}
	b, _ := os.ReadFile(filepath.Join(bin, "buildctl.calls"))
	if want := "build-arg:QITS_NPM_PROXY_URL=https://" + ownRegistry + "/artifacts/npm/npmjs/ "; strings.Count(string(b), want) != 2 {
		t.Errorf("the two builds lack %q:\n%s", want, b)
	}
}

// qits-5522: a pnpm app's scripts are run by pnpm, which takes a script's
// arguments as they are; npm wants them after a --.
func TestAnAppsScriptsRunWithItsPackageManager(t *testing.T) {
	plan, err := Plan([]byte("archetype: app\n"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	step, _ := planStep(t, plan, dsl.Build, "build and test")
	const flags = "--reporters=junit --reporters=default --output-file=.qits-reports/vitest-unit.xml"
	for _, c := range []struct {
		runs, other string
		locks       []string
		sep         string
	}{
		{"pnpm", "npm", []string{"pnpm-lock.yaml"}, ""},
		{"npm", "pnpm", []string{"package-lock.json"}, "-- "},
		{"npm", "pnpm", []string{"package-lock.json", "pnpm-lock.yaml"}, "-- "},
	} {
		dir, bin := repoDir(t, "archetype: app\n", false), fakeTools(t, "npm", "pnpm")
		for _, l := range c.locks {
			if err := os.WriteFile(filepath.Join(dir, l), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if out, _, err := tryStep(t, step, dir, bin); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		b, _ := os.ReadFile(filepath.Join(bin, c.runs+".calls"))
		want := ""
		for _, args := range []string{"run --if-present lint", "run --if-present test " + c.sep + flags, "run build"} {
			want += dir + ": " + args + "\n"
		}
		if string(b) != want {
			t.Errorf("%v:\n%swant\n%s", c.locks, b, want)
		}
		if b, err := os.ReadFile(filepath.Join(bin, c.other+".calls")); err == nil {
			t.Errorf("%v: %s ran: %s", c.locks, c.other, b)
		}
	}
}

package automations

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// Same content as Java (feature qits-3378): each kind's real script runs
// in the worktree with fake tools that write what the real tools write,
// plus what must never be committed; the publish step then commits. The
// commit must be the one qits-ci's postlude makes for the same output
// (CiAutomationComposer.java, qits-ci-service/ci/src/main/java/eu/wohlben/
// qits/ci/control): it stages the kind's commit paths only, and git
// ignores build output (`git ls-files --exclude-standard`, `git add -A` of
// the paths, :635-647); the subject is
// `chore(<item>): update <kind, dashes as spaces>` (:459 and :687-689);
// the author and committer are `qits maintenance <maintenance@qits.local>`
// with no body (:696-697, `commit -q -m "$subject"`).

// runKind runs kind's script as its run step does (set -eu, in the
// worktree, no token), with tools on PATH, then tells the publish step the
// kind's rules.
func (f *fixture) runKind(kind string, tools map[string]string, env ...string) string {
	f.t.Helper()
	k, _ := KindOf(kind)
	bin := f.t.TempDir()
	for name, script := range tools {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/bash\nset -eu\n"+script), 0o755); err != nil {
			f.t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", "-c", "set -eu\ncd \"$QITS_WORKTREE\"\n"+k.Script)
	cmd.Env = append([]string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + f.t.TempDir(), "QITS_WORKTREE=" + f.wt,
		"QITS_DOMAIN=" + domain, "TMPDIR=" + f.t.TempDir()}, env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("the %s run failed: %v\n%s", kind, err, out)
	}
	for key, v := range (Rules{Kind: kind, Paths: k.Paths, Item: "qits-12"}).Env() {
		f.env[key] = v
	}
	return string(out)
}

// javaCommit publishes and checks the commit is Java's: exactly paths
// changed against the fold, Java's identity, Java's subject and no body.
func (f *fixture) javaCommit(kind string, paths ...string) string {
	f.t.Helper()
	if code := f.publish(); code != 0 {
		f.t.Fatalf("%d %s", code, f.stderr.String())
	}
	commit := f.pushed(kind, paths...)
	head, msg, _ := strings.Cut(f.server("cat-file", "commit", commit), "\n\n")
	if !strings.Contains(head, "\nauthor qits maintenance <maintenance@qits.local> ") ||
		!strings.Contains(head, "\ncommitter qits maintenance <maintenance@qits.local> ") {
		f.t.Fatal(head)
	}
	if want := "chore(qits-12): update " + strings.ReplaceAll(kind, "-", " "); msg != want {
		f.t.Fatalf("%q, want %q", msg, want)
	}
	return commit
}

func TestEntityDiagramIsJavasCommit(t *testing.T) {
	f := newFixture(t, "entity-diagram", nil, "go.mod", "module x\n", "internal/db/docs_test.go", "package db\n\nfunc TestEntityDiagram(t *testing.T) {}\n",
		"docs/database/old.md", diagramMarker+" -->\nold\n", "docs/database/same.md", "same\n")
	f.runKind("entity-diagram", map[string]string{
		// The test writes one file per schema, the stale one gone; a cache
		// beside it.
		"go": `[ "$QITS_GOLDEN_UPDATE $*" = "true test -count=1 -run ^TestEntityDiagram$ ./internal/db" ] || exit 2
rm docs/database/old.md
printf '` + diagramMarker + ` -->\nnew\n' > docs/database/public.md
echo same > docs/database/same.md
mkdir -p .qits-cache && echo x > .qits-cache/diagram.tmp
`})
	commit := f.javaCommit("entity-diagram", "docs/database/old.md", "docs/database/public.md")
	if got := f.server("show", commit+":docs/database/public.md"); !strings.HasSuffix(got, "\nnew") {
		t.Fatal(got)
	}
}

// A Maven repository keeps its diagram by hand (qits-4716): the script runs
// nothing there and changes nothing.
func TestEntityDiagramLeavesAMavenRepositoryAlone(t *testing.T) {
	const page = "<!-- Kept by hand. -->\n"
	f := newFixture(t, "entity-diagram", nil, "pom.xml", "<project/>\n", "docs/database/a.md", page)
	out := f.runKind("entity-diagram", map[string]string{"go": "exit 1\n", "qits": "exit 1\n", "mvn": "exit 1\n"})
	if b, err := os.ReadFile(filepath.Join(f.wt, "docs/database/a.md")); err != nil || string(b) != page || !strings.Contains(out, "kept by hand") {
		t.Fatalf("%q %v\n%s", b, err, out)
	}
}

func TestGoldenRecordingsMavenIsJavasCommit(t *testing.T) {
	f := newFixture(t, "golden-recordings-maven", nil, "pom.xml", "<project><modules><module>service</module></modules></project>\n",
		"service/pom.xml", "<project/>\n", "pacts/a_b.json", "{\"v\":1}\n",
		"+x mvnw", `#!/bin/bash
[ "$QITS_GOLDEN_UPDATE" = true ] || exit 2
echo '{"v":2}' > pacts/a_b.json
echo '{"v":1}' > pacts/a_c.json
mkdir -p service/target/pacts && echo '{}' > service/target/pacts/x.json
echo log > service/surefire.log
`)
	f.runKind("golden-recordings-maven", nil)
	commit := f.javaCommit("golden-recordings-maven", "pacts/a_b.json", "pacts/a_c.json")
	if got := f.server("show", commit+":pacts/a_b.json"); got != `{"v":2}` {
		t.Fatal(got)
	}
}

func TestGoldenRecordingsNpmIsJavasCommit(t *testing.T) {
	f := newFixture(t, "golden-recordings-npm", nil, "package.json", "{\"scripts\":{\"test\":\"vitest\"}}\n", "package-lock.json", "{}\n",
		"pacts/app_svc.json", "{\"v\":1}\n")
	f.runKind("golden-recordings-npm", map[string]string{"npm": `case "$1" in
  ci) [ "$2" = --ignore-scripts ] || exit 4
      mkdir -p node_modules/x && echo x > node_modules/x/index.js ;;
  run) [ "$QITS_GOLDEN_UPDATE" = true ] || exit 2
       echo '{"v":2}' > pacts/app_svc.json
       mkdir -p coverage && echo x > coverage/lcov.info ;;
  *) exit 3 ;;
esac
`})
	f.javaCommit("golden-recordings-npm", "pacts/app_svc.json")
}

func TestCliTapesIsJavasCommit(t *testing.T) {
	f := newFixture(t, "cli-tapes", nil, "tapes/prepare.sh", "export TAPE_READY=1\n", "tapes/a.tape", "Output x.gif\nType \"qits help\"\n",
		"tapes/golden/a.txt", "old\n", "tapes/golden/gone.txt", "gone\n")
	f.runKind("cli-tapes", map[string]string{
		// vhs plays a tape into the file its first line names.
		"vhs": `[ "$TAPE_READY" = 1 ] || exit 2
out=$(sed -n '1s/^Output //p' "$1")
case "$out" in *.gif) printf 'GIF89a' > "$out" ;; *) echo new > "$out" ;; esac
echo frame > /tmp/vhs-frame.png 2>/dev/null || true
`})
	commit := f.javaCommit("cli-tapes", "tapes/golden/a.txt", "tapes/golden/gone.txt", "tapes/recordings/a.gif")
	if got := f.server("show", commit+":tapes/golden/a.txt"); got != "new" {
		t.Fatal(got)
	}
}

func TestScreenshotBaselinesIsJavasCommit(t *testing.T) {
	f := newFixture(t, "screenshot-baselines", nil, "package.json", "{\"scripts\":{\"test:browser\":\"vitest --browser\"}}\n",
		"src/testing/browser/renderer.txt", "chromium 1\n", "src/app/__screenshots__/a.png", "old")
	f.runKind("screenshot-baselines", map[string]string{"npm": `case "$1 ${2:-}" in
  "ci --ignore-scripts") mkdir -p node_modules && echo x > node_modules/.package-lock.json ;;
  "run test:browser") [ "$UPDATE_SNAPSHOT" = all ] || exit 2
     printf new > src/app/__screenshots__/a.png
     printf added > src/app/__screenshots__/b.png
     echo '["/"]' > src/testing/browser/routes.json
     mkdir -p src/app/__screenshots__/.vitest && echo x > test-results.json ;;
  "run --if-present") ;;
  *) exit 3 ;;
esac
`})
	f.javaCommit("screenshot-baselines", "src/app/__screenshots__/a.png", "src/app/__screenshots__/b.png", "src/testing/browser/routes.json")
}

// The estate pins' commit: the rules the service computes from the
// githost, committed. Each moved gitlink is a 160000 entry at the tag's
// commit (estate-pins.yml:186, `update-index --cacheinfo 160000,…`), the
// others stay, and the message is Java's `bump(<item>): N dependencies`
// with one `- gitlink <name> <from> -> <tag> (<path>)` line per pin
// (estate-pins.yml:197 and :229-231). Java's message also carries the
// changelogs qits-maintenance's ChangelogRanges resolved; this service
// computes no range for the estate pins (see the README).
func TestEstatePinsIsJavasCommit(t *testing.T) {
	w := newWorld(t)
	w.gh.repos = []githost.Repository{{ID: "repo", Name: ptr("qits"), Archetype: ptr("PROJECT")}, {ID: "s1", Name: ptr("qits-a")}, {ID: "s2", Name: ptr("qits-b")}}
	old, newest := strings.Repeat("a", 40), strings.Repeat("b", 40)
	w.gh.tags = map[string][]githost.Tag{
		"s1": {{Name: "2026.1201.1", CommitSha: old}, {Name: "2026.1207.1", CommitSha: newest}},
		"s2": {{Name: "2026.1201.1", CommitSha: old}},
	}
	modules := "[submodule \"qits-a\"]\n\tpath = components/a\n\turl = ../qits-a.git\n[submodule \"qits-b\"]\n\tpath = components/b\n\turl = ../qits-b.git\n"
	w.gh.links[sha1Fold] = map[string]string{"components/a": old, "components/b": old}
	w.gh.log = []string{"feat(qits-12): y"}
	w.fold(sha1Fold, map[string]string{".gitmodules": modules})
	w.pass()
	rules, err := w.s.Rules(ctx, mustRequest(t, w), w.row(sha1Fold, "estate-pins"))
	if err != nil {
		t.Fatal(err)
	}

	f := newFixture(t, "estate-pins", nil, ".gitmodules", modules)
	// The fold's own gitlinks, at the old release.
	work := t.TempDir()
	gitserver.Git(t, "", "clone", "--quiet", "--branch", foldBranch, f.remote.Bare(), work)
	for _, p := range []string{"components/a", "components/b"} {
		gitserver.Git(t, work, "update-index", "--add", "--cacheinfo", "160000,"+old+","+p)
	}
	gitserver.Git(t, work, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "--quiet", "-m", "pins")
	gitserver.Git(t, work, "push", "--quiet", f.remote.Bare(), "HEAD:refs/heads/"+foldBranch)
	f.base = gitserver.Git(t, work, "rev-parse", "HEAD")
	f.env["QITS_CI_SHA"] = f.base
	for k, v := range rules.Env() {
		f.env[k] = v
	}
	if code := f.publish(); code != 0 {
		t.Fatal(f.stderr.String())
	}
	commit := f.pushed("estate-pins", "components/a")
	tree := f.server("ls-tree", commit, "components/")
	if tree != "160000 commit "+newest+"\tcomponents/a\n160000 commit "+old+"\tcomponents/b" {
		t.Fatal(tree)
	}
	head, msg, _ := strings.Cut(f.server("cat-file", "commit", commit), "\n\n")
	if !strings.Contains(head, "\nauthor qits maintenance <maintenance@qits.local> ") ||
		msg != "bump(qits-12): 1 dependencies\n\n- gitlink qits-a aaaaaaaaaaaa -> 2026.1207.1 (components/a)" {
		t.Fatalf("%s\n%q", head, msg)
	}
}

// pacts-go (qits-3737) runs TestOwnPacts alone, in update mode with cgo on,
// from each package that declares it, nested modules too; a side effect
// outside pacts/*.json is restored, so only the pacts are committed.
func TestPactsGoIsJavasCommit(t *testing.T) {
	test := "package contracts\n\nfunc TestOwnPacts(t *testing.T) {}\n"
	f := newFixture(t, "pacts-go", nil, "go.mod", "module x\n", "internal/contracts/pacts_test.go", test,
		"tools/go.mod", "module y\n", "tools/c/pacts_test.go", test, "vendor/v/pacts_test.go", test,
		"pacts/a_b.json", "{\"v\":1}\n", "docs/openapi.yml", "old\n")
	out := f.runKind("pacts-go", map[string]string{"go": `[ "$*" = "test -count=1 -run ^TestOwnPacts$ ." ] || exit 2
[ "$QITS_GOLDEN_UPDATE" = true ] && [ "$CGO_ENABLED" = 1 ] || exit 3
case "$PWD" in
  */internal/contracts) echo '{"v":2}' > ../../pacts/a_b.json; echo new > ../../docs/openapi.yml ;;
  */tools/c) echo '{"v":1}' > ../../pacts/a_c.json ;;
  *) exit 4 ;;
esac
`})
	if strings.Contains(out, "vendor") {
		t.Fatal(out)
	}
	commit := f.javaCommit("pacts-go", "pacts/a_b.json", "pacts/a_c.json")
	if got := f.server("show", commit+":pacts/a_b.json"); got != `{"v":2}` {
		t.Fatal(got)
	}
}

// openapigen (qits-4859) runs the generator go.mod names, under the platform's
// module prefix, and commits the one generated file; unchanged code is no
// commit.
func TestOpenapigenCommitsTheGeneratedCode(t *testing.T) {
	for prefix, module := range map[string]string{"": "qits." + domain, "qits.sources.example": "qits.sources.example"} {
		f := newFixture(t, "openapigen", nil, "go.mod", "module x\n", "docs/openapi.yml", "openapi: 3.1.0\n",
			"internal/apigen/openapi.gen.go", "package apigen // old\n", "internal/api/api.go", "package api\n")
		tools := map[string]string{"go": `[ "$*" = "run ` + module + `/qits-integrations-golib/openapigen generate" ] || exit 2
echo "package apigen // new" > internal/apigen/openapi.gen.go
`}
		f.runKind("openapigen", tools, "QITS_GO_MODULE_PREFIX="+prefix)
		commit := f.javaCommit("openapigen", "internal/apigen/openapi.gen.go")
		if got := f.server("show", commit+":internal/apigen/openapi.gen.go"); got != "package apigen // new" {
			t.Fatal(got)
		}
	}
	// A generator that refuses the document fails the kind.
	k := mustKind(t, "openapigen")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-c", "set -eu\n"+k.Script)
	cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "QITS_DOMAIN=" + domain}
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("a refused document passed: %s", out)
	}
}

// pacts-go's own refusals: a root pom.xml or no go.mod fails; pacts with no
// TestOwnPacts fails; neither records nothing and passes.
func TestPactsGoRefusals(t *testing.T) {
	k, _ := KindOf("pacts-go")
	for name, c := range map[string]struct {
		files map[string]string
		pass  bool
	}{
		"a root pom.xml":       {map[string]string{"go.mod": "module x\n", "pom.xml": "<project/>\n"}, false},
		"no go.mod":            {map[string]string{"pacts/a.json": "{}\n"}, false},
		"pacts and no test":    {map[string]string{"go.mod": "module x\n", "pacts/a.json": "{}\n"}, false},
		"no pacts and no test": {map[string]string{"go.mod": "module x\n", "main.go": "package main\n"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for p, content := range c.files {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, p), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "go"), []byte("#!/bin/sh\nexit 9\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", "-c", "set -eu\n"+k.Script)
			cmd.Dir = dir
			cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + t.TempDir()}
			out, err := cmd.CombinedOutput()
			if (err == nil) != c.pass {
				t.Fatalf("err %v, want pass %v\n%s", err, c.pass, out)
			}
		})
	}
}

// readOnlyWorktree moves the fixture's worktree onto a linked worktree of
// the request's object store and makes the store read-only, as the
// request's container mounts it (qits-3510, GIT_READ_ONLY): the worktree's
// index then lives in a directory git cannot write.
func (f *fixture) readOnlyWorktree() {
	f.t.Helper()
	store := filepath.Join(f.volume, "git")
	f.wt = filepath.Join(f.volume, "auto", "ro-"+filepath.Base(f.wt))
	gitserver.Git(f.t, store, "worktree", "add", "--quiet", "--detach", f.wt, f.base)
	if err := exec.Command("chmod", "-R", "a-w", store).Run(); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = exec.Command("chmod", "-R", "u+w", store).Run() })
	if probe, err := os.Create(filepath.Join(store, "probe")); err == nil {
		probe.Close()
		f.t.Skip("the store stays writable here (root?): a read-only mount cannot be shown")
	}
}

// The run steps that restore what a test rewrote outside pacts/*.json run
// in the request's container, whose git store is read-only (qits-3510).
// `git checkout -- <paths>` takes the worktree's index.lock in the store
// and failed there with "Read-only file system" (qrels-rr-122, step 73312,
// exit 128): the restore goes through a private copy of the index.
func TestPactRestoreWorksOnAReadOnlyStore(t *testing.T) {
	test := "package contracts\n\nfunc TestOwnPacts(t *testing.T) {}\n"
	for name, c := range map[string]struct {
		files []string
		tools map[string]string
	}{
		"pacts-go": {
			files: []string{"go.mod", "module x\n", "internal/contracts/pacts_test.go", test,
				"pacts/a_b.json", "{\"v\":1}\n", "docs/openapi.yml", "old\n"},
			tools: map[string]string{"go": "echo '{\"v\":2}' > ../../pacts/a_b.json; echo new > ../../docs/openapi.yml\n"},
		},
		"golden-recordings-maven": {
			files: []string{"pom.xml", "<project/>\n", "pacts/a_b.json", "{\"v\":1}\n", "docs/openapi.yml", "old\n",
				"+x mvnw", "#!/bin/bash\necho '{\"v\":2}' > pacts/a_b.json\necho new > docs/openapi.yml\n"},
		},
		"golden-recordings-npm": {
			files: []string{"package.json", "{\"scripts\":{\"test\":\"vitest\"}}\n", "package-lock.json", "{}\n",
				"pacts/a_b.json", "{\"v\":1}\n", "docs/openapi.yml", "old\n"},
			tools: map[string]string{"npm": "[ \"$1\" = run ] || exit 0\necho '{\"v\":2}' > pacts/a_b.json\necho new > docs/openapi.yml\n"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, name, nil, c.files...)
			f.readOnlyWorktree()
			f.runKind(name, c.tools)
			if b, _ := os.ReadFile(filepath.Join(f.wt, "docs/openapi.yml")); string(b) != "old\n" {
				t.Fatalf("docs/openapi.yml was not restored: %q", b)
			}
			if b, _ := os.ReadFile(filepath.Join(f.wt, "pacts/a_b.json")); string(b) != "{\"v\":2}\n" {
				t.Fatalf("the recording was not kept: %q", b)
			}
		})
	}
}

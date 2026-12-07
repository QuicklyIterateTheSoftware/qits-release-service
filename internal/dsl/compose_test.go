package dsl

import (
	"errors"
	"io/fs"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

const base = `archetype: java-service
defaults:
  timeout: 1200
checkout:
  - name: submodules
    script: git submodule update --init
dependencies:
  - name: packages
    key: ["**/package-lock.json"]
    script: npm ci
build:
  - name: build image
    memory: 2000
    buildkit: true
    script: buildctl build
  - name: build and test
    memory: 6000
    qits-cli: true
    check-outputs: [entity-diagram]
    script: mvn verify
publish:
  - name: publish image
    memory: 1000
    image: qits/build-images/maven-base:latest
    script: buildctl build --push
`

func mustArchetype(t *testing.T, src string) *Archetype {
	t.Helper()
	a, err := ParseArchetype("a.yml", "java-service", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	return &a
}

func mustOverrides(t *testing.T, src string) *Overrides {
	t.Helper()
	o, err := ParseOverrides(OverridesPath, []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	return &o
}

func stepNames(p Plan, phase Phase) []string {
	for _, ph := range p.Phases {
		if ph.Phase == phase {
			var n []string
			for _, s := range ph.Steps {
				n = append(n, s.Name)
			}
			return n
		}
	}
	return nil
}

func step(t *testing.T, p Plan, phase Phase, name string) PlanStep {
	t.Helper()
	for _, ph := range p.Phases {
		for _, s := range ph.Steps {
			if s.Phase == phase && s.Name == name {
				return s
			}
		}
	}
	t.Fatalf("no step %s/%s; the phase has %v", phase, name, stepNames(p, phase))
	return PlanStep{}
}

func TestComposeArchetype(t *testing.T) {
	p, err := Compose(mustArchetype(t, base), nil, Inputs{CoverageGate: true})
	if err != nil {
		t.Fatal(err)
	}
	want := map[Phase][]string{
		Checkout:     {"checkout", "submodules", "check lockfile origins", "check migration versions", "check go module origins"},
		Dependencies: {"fetch the qits CLI", "packages"},
		Build:        {"check application consistency", "check pact parity", "build image", "build and test", "check entity-diagram", "check golden-master coverage", "submit reports"},
		Publish: {"checkout the tag", "check lockfile origins", "check migration versions", "check go module origins", "publish image",
			"publish artifacts", "publish contracts", "publish docs", "publish changelog", "submit SBOMs", "check SBOMs", "announce the release"},
	}
	for phase, names := range want {
		if got := stepNames(p, phase); !slices.Equal(got, names) {
			t.Errorf("%s = %v, want %v", phase, got, names)
		}
	}
	bt := step(t, p, Build, "build and test")
	if bt.MemoryMB != 6000 || bt.LimitMB != 6000 || bt.TimeoutSeconds != 1200 || bt.Image != DefaultImage || bt.User != DefaultUser || bt.Owner != OwnerArchetype || bt.Worktrees() != "fold" {
		t.Errorf("build and test = %+v", bt)
	}
	deps := step(t, p, Dependencies, "packages")
	if deps.MemoryMB != 0 || deps.LimitMB != FixedLimitMB || deps.Worktrees() != "each" {
		t.Errorf("packages = %+v", deps)
	}
	if pi := step(t, p, Publish, "publish image"); pi.Image != "qits/build-images/maven-base:latest" {
		t.Errorf("publish image image = %s", pi.Image)
	}
	if r := step(t, p, Build, "submit reports"); !r.Always || r.Builtin != BuiltinReports || r.Feature != "qits-3377" {
		t.Errorf("submit reports = %+v", r)
	}
	if c := step(t, p, Build, "check entity-diagram"); c.Kind != "entity-diagram" || c.Builtin != BuiltinCheckOutputs {
		t.Errorf("check entity-diagram = %+v", c)
	}
	if !strings.Contains(p.Text(), "builtin: publish-changelog, brought by qits-3379") {
		t.Error("the plan text does not name the changelog builtin")
	}
}

func TestComposeNoCliWithoutNeed(t *testing.T) {
	a := mustArchetype(t, strings.Replace(strings.Replace(base, "archetype: java-service", "archetype: java-service", 1), "    qits-cli: true\n", "", 1))
	a.Name = "oci"
	p, err := Compose(a, nil, Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(stepNames(p, Dependencies), "fetch the qits CLI") {
		t.Error("the CLI is fetched although no step needs it")
	}
	if slices.Contains(stepNames(p, Build), "check golden-master coverage") {
		t.Error("an oci plan has the coverage check")
	}
}

func TestComposeOverrides(t *testing.T) {
	over := mustOverrides(t, `memory:
  build/build image: 3000
build:
  - name: build and test
    timeout: 3000
    script: mvn verify -Pfast
  - name: lint
    memory: 500
    before: build image
    script: make lint
  - name: smoke
    memory: 700
    after: build image
    user: tester
    script: make smoke
  - name: last
    memory: 100
    script: make last
publish:
  - name: publish image
    memory: 1500
    script: push
`)
	p, err := Compose(mustArchetype(t, base), over, Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"check application consistency", "check pact parity", "lint", "build image", "smoke", "build and test", "last", "check golden-master coverage", "submit reports"}
	if got := stepNames(p, Build); !slices.Equal(got, want) {
		t.Fatalf("build = %v, want %v", got, want)
	}
	bt := step(t, p, Build, "build and test")
	if bt.MemoryMB != 6000 || bt.TimeoutSeconds != 3000 || bt.Owner != OwnerRepository || bt.Source != OverridesPath || bt.QitsCli {
		t.Errorf("replaced build and test = %+v (memory kept, the rest replaced)", bt)
	}
	if bi := step(t, p, Build, "build image"); bi.MemoryMB != 3000 || bi.LimitMB != 3000 {
		t.Errorf("build image memory = %d/%d, want 3000", bi.MemoryMB, bi.LimitMB)
	}
	if sm := step(t, p, Build, "smoke"); sm.User != "tester" || sm.TimeoutSeconds != 1200 {
		t.Errorf("smoke = %+v (archetype defaults for what it leaves out)", sm)
	}
	if pi := step(t, p, Publish, "publish image"); pi.MemoryMB != 1500 || pi.Image != DefaultImage {
		t.Errorf("publish image = %+v", pi)
	}
}

func TestComposeOverrideErrors(t *testing.T) {
	cases := map[string]struct{ over, want string }{
		"memory of no step":  {"memory:\n  build/nope: 1\n", `memory: names build/nope, and the plan has no such step; its build steps are "build image", "build and test"`},
		"new step no memory": {"build:\n  - name: new\n    script: s\n", `build step "new" is a new step and needs memory:`},
		"bad anchor":         {"build:\n  - name: new\n    memory: 1\n    after: nope\n    script: s\n", `is placed next to "nope", and the build phase has no such step`},
		"anchor on replace":  {"build:\n  - name: build image\n    after: build and test\n    script: s\n", "keeps its place; drop before:/after:"},
		"memory no steps":    {"memory:\n  publish/x: 1\n", `its publish steps are "publish image"`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Compose(mustArchetype(t, base), mustOverrides(t, c.over), Inputs{})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want one containing %q", err, c.want)
			}
		})
	}
}

func TestComposeWithoutArchetype(t *testing.T) {
	if _, err := Compose(nil, nil, Inputs{}); err == nil || !strings.Contains(err.Error(), OverridesPath+": the plan has no build step") {
		t.Fatalf("err = %v", err)
	}
	over := mustOverrides(t, "memory:\n  publish/p: 5\n")
	if _, err := Compose(nil, over, Inputs{}); err == nil || !strings.Contains(err.Error(), "its publish steps are none") {
		t.Fatalf("err = %v", err)
	}
	over = mustOverrides(t, "build:\n  - name: b\n    memory: 10\n    script: s\n")
	p, err := Compose(nil, over, Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	b := step(t, p, Build, "b")
	if b.Image != DefaultImage || b.User != DefaultUser || b.TimeoutSeconds != DefaultTimeoutSeconds {
		t.Errorf("b = %+v", b)
	}
	if !strings.HasPrefix(p.Text(), `# plan of archetype ""`) {
		t.Errorf("text = %q", p.Text()[:40])
	}
}

func coverageScript(t *testing.T, in Inputs) string {
	t.Helper()
	p, err := Compose(mustArchetype(t, base), nil, in)
	if err != nil {
		t.Fatal(err)
	}
	return step(t, p, Build, "check golden-master coverage").Script
}

func TestCoverageStep(t *testing.T) {
	none := coverageScript(t, Inputs{CoverageGate: true})
	if !strings.Contains(none, "--no-golden-masters") || !strings.Contains(none, "not applicable") || !strings.Contains(none, "exit 1") {
		t.Errorf("gate, no golden masters:\n%s", none)
	}
	def := coverageScript(t, Inputs{GoldenMasters: true, GoldenMastersFrom: "golden-masters/", CoverageGate: true})
	if strings.Contains(def, "--index") || strings.Contains(def, "not applicable") {
		t.Errorf("default golden masters:\n%s", def)
	}
	other := coverageScript(t, Inputs{GoldenMasters: true, GoldenMastersFrom: "it's/"})
	if !strings.Contains(other, `--index 'it'\''s/index.json'`) || !strings.Contains(other, "report-only") || strings.Contains(other, "exit 1") {
		t.Errorf("report mode, other index:\n%s", other)
	}
	for _, s := range []string{none, def, other} {
		cmd := exec.Command("sh", "-n")
		cmd.Stdin = strings.NewReader(s)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("sh -n: %v %s\n%s", err, out, s)
		}
	}
}

// The coverage check runs: with a fake qits, each exit code gives the
// verdict qits-ci gave.
func TestCoverageStepRuns(t *testing.T) {
	cases := []struct {
		gate     bool
		cliExit  string
		wantExit int
	}{
		{true, "0", 0}, {true, "3", 1}, {true, "1", 1}, {true, "2", 1}, {true, "9", 1},
		{false, "3", 0}, {false, "0", 0},
	}
	for _, c := range cases {
		dir := t.TempDir()
		script := coverageScript(t, Inputs{GoldenMasters: true, CoverageGate: c.gate})
		cmd := exec.Command("sh", "-c", "qits() { return "+c.cliExit+"; }\n"+script)
		cmd.Dir = dir
		err := cmd.Run()
		got := 0
		if ee, ok := err.(*exec.ExitError); ok {
			got = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if got != c.wantExit {
			t.Errorf("gate %v, CLI exit %s: step exit %d, want %d", c.gate, c.cliExit, got, c.wantExit)
		}
	}
	// No golden masters and no OpenAPI: not applicable, whatever the CLI says.
	cmd := exec.Command("sh", "-c", "qits() { return 3; }\n"+coverageScript(t, Inputs{CoverageGate: true}))
	cmd.Dir = t.TempDir()
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "not applicable") {
		t.Errorf("not applicable: %v %s", err, out)
	}
}

func TestRender(t *testing.T) {
	p, err := Compose(mustArchetype(t, base), nil, Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	bi := Render(step(t, p, Build, "build image"))
	for _, want := range []string{"set -eu\n", "BUILDKIT_HOST:?", "/tmp/qits-client-secret", "cd \"$QITS_WORKTREE\"", "export GOMODCACHE=\"/workspace/cache/go/mod\"", "buildctl build\n"} {
		if !strings.Contains(bi, want) {
			t.Errorf("build image render lacks %q", want)
		}
	}
	if strings.Contains(bi, "qits-release: stores") || strings.Contains(bi, "/workspace/tools/qits") {
		t.Error("a build step prints the stores or puts the CLI on PATH")
	}
	if strings.Contains(bi, GitCredentialHelper) {
		t.Error("a build step gets the git credential helper")
	}
	if !strings.Contains(Render(step(t, p, Checkout, "submodules")), "credential.https://$qits_githost.helper") {
		t.Error("a checkout step lacks the githost's git credential helper")
	}
	bt := Render(step(t, p, Build, "build and test"))
	if !strings.Contains(bt, "export PATH=\"/workspace/tools/qits/$QITS_ARTIFACTS_CLI_VERSION:$PATH\"") || strings.Contains(bt, "BUILDKIT_HOST") {
		t.Error("build and test render: wrong CLI or buildkit lines")
	}
	if !strings.Contains(Render(step(t, p, Dependencies, "packages")), "qits-release: stores") {
		t.Error("a dependency step does not print the stores")
	}
	if Render(step(t, p, Build, "submit reports")) != "" {
		t.Error("a builtin renders a script")
	}
	s := step(t, p, Checkout, "submodules")
	s.Script = "echo no newline"
	if !strings.HasSuffix(Render(s), "echo no newline\n") {
		t.Error("render does not end the script with a newline")
	}
}

// A rendered step runs: the prologue goes to the worktree, writes the git
// credential helper and runs the script with the stores in the environment.
//
// The helper goes to a temporary path. Its real path, /tmp/qits-git-credential,
// is also where a CI slot keeps its own helper: writing it here replaced the
// slot's helper during QA, and the publish run on the same lease then had no
// git credential ("could not read Username", qits-release-service-rr-4 and -5).
func TestRenderRuns(t *testing.T) {
	wt := t.TempDir() + "/fold"
	helper := t.TempDir() + "/helper"
	s := PlanStep{Phase: Checkout, Name: "t", Owner: OwnerArchetype, Script: `[ "$PWD" = "$QITS_WORKTREE" ] && echo "home=$HOME gomod=$GOMODCACHE" && ` + GitCredentialHelper + ` get`}
	text := strings.ReplaceAll(Render(s), "/workspace", t.TempDir())
	text = strings.ReplaceAll(text, GitCredentialHelper, helper)
	text = strings.ReplaceAll(text, "mkdir -p \"$HOME\"", "mkdir -p \"$HOME\" 2>/dev/null || true; :")
	cmd := exec.Command("bash", "-c", text)
	cmd.Env = []string{"QITS_DOMAIN=example.org", "QITS_WORKTREE=" + wt, "QITS_TOKEN=tok", "PATH=/usr/bin:/bin",
		"QITS_CI_REPOSITORY_URL=https://githost.example.org/git/p/r.git"}
	cmd.Stdin = strings.NewReader("protocol=https\nhost=githost.example.org\n\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(string(out), "home=/tmp/qits-home gomod=") || !strings.Contains(string(out), "password=tok") {
		t.Fatalf("output:\n%s", out)
	}
}

func TestLockFilesAndKey(t *testing.T) {
	fsys := fstest.MapFS{
		"package-lock.json":                        {Data: []byte("a")},
		"web/package-lock.json":                    {Data: []byte("b")},
		"node_modules/x/package-lock.json":         {Data: []byte("c")},
		"target/package-lock.json":                 {Data: []byte("d")},
		".git/package-lock.json":                   {Data: []byte("e")},
		"go.sum":                                   {Data: []byte("f")},
		"service/src/main/webui/package-lock.json": {Data: []byte("g")},
	}
	files, err := LockFiles(fsys, []string{"**/package-lock.json"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"package-lock.json", "service/src/main/webui/package-lock.json", "web/package-lock.json"}; !slices.Equal(files, want) {
		t.Fatalf("files = %v, want %v", files, want)
	}
	s := PlanStep{Key: []string{"**/package-lock.json"}, Image: DefaultImage, User: "build", Script: "npm ci"}
	k1, err := DependencyKey(fsys, s)
	if err != nil {
		t.Fatal(err)
	}
	if k2, _ := DependencyKey(fsys, s); k2 != k1 {
		t.Error("the key is not stable")
	}
	fsys["node_modules/x/package-lock.json"] = &fstest.MapFile{Data: []byte("changed")}
	if k, _ := DependencyKey(fsys, s); k != k1 {
		t.Error("a file under node_modules changed the key")
	}
	fsys["web/package-lock.json"] = &fstest.MapFile{Data: []byte("changed")}
	k3, _ := DependencyKey(fsys, s)
	if k3 == k1 {
		t.Error("a changed lockfile kept the key")
	}
	s.Script = "npm ci --no-audit"
	if k, _ := DependencyKey(fsys, s); k == k3 {
		t.Error("a changed script kept the key")
	}
	fsys["new/package-lock.json"] = &fstest.MapFile{Data: []byte("x")}
	if k, _ := DependencyKey(fsys, s); k == k3 {
		t.Error("a new lockfile kept the key")
	}
	none := PlanStep{Key: []string{"pnpm-lock.yaml"}}
	if k, err := DependencyKey(fsys, none); err != nil || len(k) != 64 {
		t.Errorf("no match: key %q, err %v", k, err)
	}
	if _, err := LockFiles(fstest.MapFS{}, []string{"a"}); err != nil {
		t.Errorf("an empty tree: %v", err)
	}
	if _, err := DependencyKey(brokenFS{}, none); err == nil {
		t.Error("a tree that cannot be read gave a key")
	}
}

type brokenFS struct{}

func (brokenFS) Open(string) (fs.File, error) { return nil, errors.New("broken") }

func TestMatchGlob(t *testing.T) {
	cases := []struct {
		glob, path string
		want       bool
	}{
		{"**/go.sum", "go.sum", true},
		{"**/go.sum", "a/b/go.sum", true},
		{"**/go.sum", "a/go.summary", false},
		{"go.sum", "a/go.sum", false},
		{"a/**/b/*.lock", "a/b/x.lock", true},
		{"a/**/b/*.lock", "a/x/y/b/z.lock", true},
		{"a/**/b/*.lock", "a/x/y/c/z.lock", false},
		{"a/**", "a", true},
		{"a/**", "a/b/c", true},
		{"src/*/go.sum", "src/x/go.sum", true},
		{"src/*/go.sum", "src/x/y/go.sum", false},
		{"a/b", "a", false},
	}
	for _, c := range cases {
		if got := MatchGlob(c.glob, c.path); got != c.want {
			t.Errorf("MatchGlob(%q, %q) = %v, want %v", c.glob, c.path, got, c.want)
		}
	}
}

func TestLayout(t *testing.T) {
	a, b := SourceWorktree("ticket/a-b"), SourceWorktree("ticket-a/b")
	if a == b || !strings.HasPrefix(a, SourcesDir+"/ticket-a-b-") {
		t.Errorf("worktrees %q and %q", a, b)
	}
	long := SourceWorktree(strings.Repeat("x", 200))
	if len(long) > len(SourcesDir)+1+60+9 {
		t.Errorf("a long branch makes %q", long)
	}
	if w := AutomationWorktree("screenshot-baselines"); !strings.HasPrefix(w, AutomationsDir+"/screenshot-baselines-") {
		t.Errorf("automation worktree %q", w)
	}
	if (StepRef{Build, "x"}).String() != "build/x" || (PlanStep{Phase: Build, Name: "x"}).Ref() != (StepRef{Build, "x"}) {
		t.Error("step refs")
	}
	if Phase("nope").valid() || !Build.valid() {
		t.Error("phase validity")
	}
}

func TestPlatformScriptPanicsWhenMissing(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("a missing platform script did not panic")
		}
	}()
	platformScript("nope.sh")
}

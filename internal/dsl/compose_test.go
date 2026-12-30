package dsl

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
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
		Dependencies: {"fetch deployed pacts", "packages"},
		Build:        {"check application consistency", "check pact parity", "build image", "build and test", "check entity-diagram", "check golden-master coverage", "submit reports"},
		Publish:      {"publish image", "stage artifacts", "publish artifacts"},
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
	if !strings.Contains(p.Text(), "builtin: publish-artifacts, brought by qits-3379") {
		t.Error("the plan text does not name the publish builtin")
	}
}

func TestComposeOciHasNoCoverageCheck(t *testing.T) {
	a := mustArchetype(t, base)
	a.Name = "oci"
	p, err := Compose(a, nil, Inputs{})
	if err != nil {
		t.Fatal(err)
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
	if bt.MemoryMB != 6000 || bt.TimeoutSeconds != 3000 || bt.Owner != OwnerRepository || bt.Source != OverridesPath {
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

// A replacement may keep a before:/after: that its place already
// satisfies: a repository's step written before the archetype had one of
// that name keeps composing (qits-3756).
func TestComposeReplacementWithAnchorItsPlaceHolds(t *testing.T) {
	for _, over := range []string{
		"build:\n  - name: build and test\n    after: build image\n    script: s\n",
		"build:\n  - name: build image\n    before: build and test\n    script: s\n",
	} {
		p, err := Compose(mustArchetype(t, base), mustOverrides(t, over), Inputs{})
		if err != nil {
			t.Fatalf("%q: %v", over, err)
		}
		var declared []string
		for _, n := range stepNames(p, Build) {
			if n == "build image" || n == "build and test" {
				declared = append(declared, n)
			}
		}
		if !slices.Equal(declared, []string{"build image", "build and test"}) {
			t.Errorf("%q: build steps %v", over, stepNames(p, Build))
		}
	}
	over := mustOverrides(t, "build:\n  - name: build image\n    before: nope\n    script: s\n")
	if _, err := Compose(mustArchetype(t, base), over, Inputs{}); err == nil || !strings.Contains(err.Error(), "drop before:/after:") {
		t.Errorf("an anchor that names no step: err = %v", err)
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
	if !strings.Contains(none, "\nQITS_COVERAGE_GOLDEN_MASTERS='' qits-release-service check-golden-master-coverage ||") || !strings.Contains(none, "not applicable") || !strings.Contains(none, "exit 1") {
		t.Errorf("gate, no golden masters:\n%s", none)
	}
	def := coverageScript(t, Inputs{GoldenMasters: true, GoldenMastersFrom: "golden-masters/", CoverageGate: true})
	if !strings.Contains(def, "\nQITS_COVERAGE_GOLDEN_MASTERS='golden-masters' ") || strings.Contains(def, "not applicable") {
		t.Errorf("default golden masters:\n%s", def)
	}
	other := coverageScript(t, Inputs{GoldenMasters: true, GoldenMastersFrom: "it's/"})
	if !strings.Contains(other, `QITS_COVERAGE_GOLDEN_MASTERS='it'\''s' `) || !strings.Contains(other, "report-only") || strings.Contains(other, "exit 1") {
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

// The coverage check runs: with a fake qits-release-service, each exit code
// gives the verdict qits-ci gave, and no report of an earlier run is left. A
// tools image older than the check answers 1.
func TestCoverageStepRuns(t *testing.T) {
	cases := []struct {
		gate     bool
		cliExit  string
		wantExit int
	}{
		{true, "0", 0}, {true, "3", 1}, {true, "1", 1}, {true, "2", 1}, {true, "9", 1},
		{false, "3", 0}, {false, "0", 0}, {false, "1", 0}, {false, "2", 0},
	}
	for _, c := range cases {
		dir := t.TempDir()
		stale := filepath.Join(dir, ".qits-reports", "uncovered-operations.tsv")
		if err := errors.Join(os.Mkdir(filepath.Dir(stale), 0o755), os.WriteFile(stale, []byte("a\tGET\t/a\n"), 0o644)); err != nil {
			t.Fatal(err)
		}
		cmd := fakeCoverage(t, c.cliExit, coverageScript(t, Inputs{GoldenMasters: true, CoverageGate: c.gate}))
		cmd.Dir = dir
		err := cmd.Run()
		got := 0
		if ee, ok := err.(*exec.ExitError); ok {
			got = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if got != c.wantExit {
			t.Errorf("gate %v, check exit %s: step exit %d, want %d", c.gate, c.cliExit, got, c.wantExit)
		}
		if _, err := os.Stat(stale); !os.IsNotExist(err) {
			t.Error("the report of an earlier run is left", err)
		}
	}
	// No golden masters and no OpenAPI: not applicable, whatever the check says.
	cmd := fakeCoverage(t, "3", coverageScript(t, Inputs{CoverageGate: true}))
	cmd.Dir = t.TempDir()
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "not applicable") {
		t.Errorf("not applicable: %v %s", err, out)
	}
}

// fakeCoverage runs script with a qits-release-service that ends with exit.
func fakeCoverage(t *testing.T, exit, script string) *exec.Cmd {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "qits-release-service"),
		[]byte("#!/bin/sh\n[ \"$*\" = check-golden-master-coverage ] || exit 0\nexit "+exit+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	return cmd
}

func TestRender(t *testing.T) {
	p, err := Compose(mustArchetype(t, base), nil, Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	bi := Render(step(t, p, Build, "build image"))
	for _, want := range []string{"set -eu\n", "BUILDKIT_HOST:?", "/tmp/qits-client-secret", "qits_into \"$QITS_RELEASE_ROOT\" \"$qits_worktree\" make", "export GOMODCACHE=\"${QITS_RELEASE_ROOT}/cache/go/mod\"", "buildctl build\n"} {
		if !strings.Contains(bi, want) {
			t.Errorf("build image render lacks %q", want)
		}
	}
	if strings.Contains(bi, "qits-release: stores") {
		t.Error("a build step prints the stores")
	}
	if strings.Contains(bi, GitCredentialHelper) {
		t.Error("a build step gets the git credential helper")
	}
	if !strings.Contains(Render(step(t, p, Checkout, "submodules")), "credential.https://$qits_githost.helper") {
		t.Error("a checkout step lacks the githost's git credential helper")
	}
	bt := Render(step(t, p, Build, "build and test"))
	if strings.Contains(bt, "BUILDKIT_HOST") {
		t.Error("build and test render: it has buildkit lines")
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
// The helper is in the step's own directory, so this test touches no
// other step's helper.
func TestRenderRuns(t *testing.T) {
	volume := t.TempDir()
	wt := volume + "/fold"
	s := PlanStep{Phase: Checkout, Name: "t", Owner: OwnerArchetype, Script: `[ "$PWD" = "$QITS_WORKTREE" ] && echo "home=$HOME gomod=$GOMODCACHE" && ` + GitCredentialHelper + ` get`}
	text := strings.ReplaceAll(Render(s), "/workspace", volume)
	text = strings.ReplaceAll(text, "mkdir -p \"$HOME\"", "mkdir -p \"$HOME\" 2>/dev/null || true; :")
	cmd := exec.Command("bash", "-c", text)
	cmd.Env = []string{"QITS_DOMAIN=example.org", RootEnv + "=" + volume, "QITS_WORKTREE=" + wt, "QITS_TOKEN=tok", "PATH=/usr/bin:/bin",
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

// A dependency step runs again only when a changed path matches its key;
// paths under node_modules, target and .git never count.
func TestKeyTouched(t *testing.T) {
	globs := []string{"**/package-lock.json", "go.sum"}
	cases := []struct {
		changed []string
		want    bool
	}{
		{[]string{"README.md", "src/a.go"}, false},
		{[]string{"README.md", "web/package-lock.json"}, true},
		{[]string{"package-lock.json"}, true},
		{[]string{"go.sum"}, true},
		{[]string{"sub/go.sum"}, false},
		{[]string{"node_modules/x/package-lock.json", "target/package-lock.json", ".git/package-lock.json"}, false},
		{nil, false},
	}
	for _, c := range cases {
		if got := KeyTouched(globs, c.changed); got != c.want {
			t.Errorf("KeyTouched(%v) = %v, want %v", c.changed, got, c.want)
		}
	}
}

// The step digest changes with the image, the user and the script, and
// with nothing else.
func TestStepDigest(t *testing.T) {
	s := PlanStep{Name: "a", Key: []string{"x"}, Image: DefaultImage, User: "build", Script: "npm ci"}
	d := StepDigest(s)
	if len(d) != 64 {
		t.Fatalf("%q", d)
	}
	same := s
	same.Name, same.Key = "b", nil
	if StepDigest(same) != d {
		t.Error("the name or key changed the digest")
	}
	for _, changed := range []PlanStep{
		{Image: "qits/build-images/x:1", User: s.User, Script: s.Script},
		{Image: s.Image, User: "other", Script: s.Script},
		{Image: s.Image, User: s.User, Script: "npm ci --no-audit"},
	} {
		if StepDigest(changed) == d {
			t.Errorf("%+v kept the digest", changed)
		}
	}
}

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
	a, b := AutomationWorktree("ticket/a-b"), AutomationWorktree("ticket-a/b")
	if a == b || !strings.HasPrefix(a, AutomationsDir+"/ticket-a-b-") {
		t.Errorf("worktrees %q and %q", a, b)
	}
	long := AutomationWorktree(strings.Repeat("x", 200))
	if len(long) > len(AutomationsDir)+1+60+9 {
		t.Errorf("a long name makes %q", long)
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

// A repository step never takes a platform step's name.
func TestComposeRefusesAPlatformName(t *testing.T) {
	for _, name := range []string{"checkout", "stage artifacts", "publish artifacts", "check lockfile origins", ConsistencyStep, PactParityStep, "submit reports"} {
		over := &Overrides{Source: OverridesPath, Steps: map[Phase][]Step{Build: {{Name: "build", Script: "true", MemoryMB: 100}}, Publish: {{Name: name, Script: "true", MemoryMB: 100}}}}
		if _, err := Compose(nil, over, Inputs{}); err == nil || !strings.Contains(err.Error(), "reserves for its own steps") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A dependency step may ask for memory; without memory: it runs under the
// fixed limit. A repository may set it as for a build step.
func TestADependencyStepMayAskForMemory(t *testing.T) {
	p, err := Compose(mustArchetype(t, base), nil, Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	if d := step(t, p, Dependencies, "packages"); d.MemoryMB != 0 || d.LimitMB != FixedLimitMB {
		t.Fatalf("%+v", d)
	}
	asked := strings.Replace(base, "    script: npm ci\n", "    memory: 3000\n    script: npm ci\n", 1)
	if p, err = Compose(mustArchetype(t, asked), nil, Inputs{}); err != nil {
		t.Fatal(err)
	}
	if d := step(t, p, Dependencies, "packages"); d.MemoryMB != 3000 || d.LimitMB != 3000 {
		t.Fatalf("%+v", d)
	}
	if p, err = Compose(mustArchetype(t, base), mustOverrides(t, "memory:\n  dependencies/packages: 4000\n"), Inputs{}); err != nil {
		t.Fatal(err)
	}
	if d := step(t, p, Dependencies, "packages"); d.MemoryMB != 4000 || d.LimitMB != 4000 {
		t.Fatalf("%+v", d)
	}
}

// qits-4025: the source-map export builds an app in its own container, so
// it declares as much as an app's build.
func TestTheSourcemapsExportDeclaresAnAppBuildsMemory(t *testing.T) {
	p, err := Compose(mustArchetype(t, base), nil, Inputs{HasSourcemaps: true})
	if err != nil {
		t.Fatal(err)
	}
	if s := step(t, p, Publish, ExportSourcemapsStep); s.MemoryMB != 6000 || s.LimitMB != 6000 {
		t.Fatalf("%+v", s)
	}
}

// qits-4188: an archetype step that requires a capability is in the plan
// only when release.yml requires it too; otherwise the plan is the one
// without it.
func TestComposeLeavesOutAStepWhoseCapabilityIsNotRequired(t *testing.T) {
	bareSrc := strings.Replace(minimal, "archetype: x", "archetype: java-service", 1)
	arch := mustArchetype(t, bareSrc+"  - name: emulator\n    requires: [kvm]\n    memory: 100\n    script: make e\n")
	without, err := Compose(arch, nil, Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(stepNames(without, Build), "emulator") {
		t.Errorf("without requires: the plan has the step: %v", stepNames(without, Build))
	}
	bare, err := Compose(mustArchetype(t, bareSrc), nil, Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	if without.Text() != bare.Text() {
		t.Error("the plan without requires: differs from the archetype without the step")
	}
	with, err := Compose(arch, nil, Inputs{Requires: []string{"kvm"}})
	if err != nil {
		t.Fatal(err)
	}
	if got, i := stepNames(with, Build), slices.Index(stepNames(with, Build), "b"); i < 0 || i+1 >= len(got) || got[i+1] != "emulator" {
		t.Errorf("with requires: [kvm] the build is %v", got)
	}
}

// qits-5801: a step with only-when-declared: is in the plan only for a type it
// makes. A repository's step that replaces one takes nothing over of what it
// made, and the plan keeps what that was.
func TestComposeKeepsWhatAStepMakes(t *testing.T) {
	arch := mustArchetype(t, strings.Replace(minimal, "archetype: x", "archetype: java-service", 1)+"publish:\n  - name: sboms\n    memory: 100\n    only-when-declared: true\n    makes: [{ type: go, sbom: declared }]\n    script: make s\n")
	compose := func(over *Overrides, types ...string) Plan {
		p, err := Compose(arch, over, Inputs{ArtifactTypes: types})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, types := range [][]string{nil, {"docker", "npm"}} {
		if got := stepNames(compose(nil, types...), Publish); slices.Contains(got, "sboms") {
			t.Errorf("declared %v: %v", types, got)
		}
	}
	made := []Makes{{Type: "go", Sbom: MakesDeclared}}
	if s := step(t, compose(nil, "docker", "go"), Publish, "sboms"); !reflect.DeepEqual(s.Makes, made) || s.Replaced != nil {
		t.Errorf("%+v", s)
	}
	over := mustOverrides(t, "publish:\n  - name: sboms\n    writes: [a.json]\n    script: mine\n  - name: other\n    memory: 100\n    script: mine\n")
	p := compose(over, "go")
	if s := step(t, p, Publish, "sboms"); s.Makes != nil || !reflect.DeepEqual(s.Replaced, made) || !reflect.DeepEqual(s.Writes, []string{"a.json"}) || s.MemoryMB != 100 {
		t.Errorf("%+v", s)
	}
	if s := step(t, p, Publish, "other"); s.Makes != nil || s.Replaced != nil || s.Writes != nil {
		t.Errorf("%+v", s)
	}
}

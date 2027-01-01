package archetypes

import (
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
)

// The ten archetypes of qits-ci, each shipped here, android-library
// (qits-4185), android-app (qits-4186), and kotlin-android-library (qits-6157).
var want = []string{"android-app", "android-library", "app", "cli", "daemon", "go-library", "go-service", "java-service", "kotlin-android-library", "maven-library", "npm-library", "oci", "spa-frontend"}

func TestNames(t *testing.T) {
	if got := Names(); !slices.Equal(got, want) {
		t.Fatalf("Names() = %v, want %v", got, want)
	}
}

func TestLoadUnknown(t *testing.T) {
	for _, name := range []string{"nope", "../dsl", "java-service.yml"} {
		if _, err := Load(name); err == nil || !strings.Contains(err.Error(), "java-service") {
			t.Errorf("Load(%q) = %v, want an error listing the archetypes", name, err)
		}
	}
}

// Every archetype parses, has a build phase, declares memory on every build
// and publish step and a key on every dependency step, and composes.
func TestEveryArchetypeParsesAndComposes(t *testing.T) {
	for _, name := range Names() {
		t.Run(name, func(t *testing.T) {
			a, err := Load(name)
			if err != nil {
				t.Fatal(err)
			}
			if a.Name != name || len(a.Steps[dsl.Build]) == 0 {
				t.Fatalf("archetype %q has name %q and %d build steps", name, a.Name, len(a.Steps[dsl.Build]))
			}
			for _, phase := range dsl.Phases {
				for _, s := range a.Steps[phase] {
					if phase.Leased() && s.MemoryMB == 0 {
						t.Errorf("%s/%s has no memory", phase, s.Name)
					}
					if phase == dsl.Dependencies && len(s.Key) == 0 {
						t.Errorf("%s/%s has no key", phase, s.Name)
					}
				}
			}
			if _, err := dsl.Compose(&a, nil, dsl.Inputs{}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// The golden file of each archetype is its plan as text. A missing or
// different golden fails and writes the plan beside it as .got; with
// QITS_GOLDEN_UPDATE=true it writes the golden.
// goldenReleases are the plans beyond each archetype's bare one that have
// a golden file: a release.yml that changes which steps an archetype
// brings (qits-4188: android-app with requires: [kvm]; qits-5801: go-service
// with a Go module).
var goldenReleases = map[string]string{
	"android-app-kvm": "archetype: android-app\nrequires: [kvm]\n",
	"go-service-go":   "archetype: go-service\nartifacts:\n  - { type: docker, name: qits/x, sbom: .sbom/sbom.json }\n  - { type: go, name: x-golib, path: golib, sbom: golib/.sbom/sbom.json }\n",
	"app-provided":    "archetype: app\nartifacts:\n  - { type: docker, name: qits/x }\n  - { type: docs, name: \"@sourcemaps/x\" }\n",
}

// providedPlan is Plan, and for a release the platform makes the image of
// the plan of a repository without a Dockerfile (qits-5522).
func providedPlan(release string, coverageGate bool) (dsl.Plan, error) {
	plan, err := Plan([]byte(release), nil, coverageGate)
	if err != nil {
		return plan, err
	}
	provided, err := dsl.AppImageProvided([]byte(release))
	if provided {
		plan = dsl.WithAppImage(plan)
	}
	return plan, err
}

func TestGoldenPlans(t *testing.T) {
	releases := map[string]string{}
	for _, name := range Names() {
		releases[name] = "archetype: " + name + "\n"
	}
	for name, release := range goldenReleases {
		releases[name] = release
	}
	for name, release := range releases {
		t.Run(name, func(t *testing.T) {
			plan, err := providedPlan(release, true)
			if err != nil {
				t.Fatal(err)
			}
			got := plan.Text()
			path := filepath.Join("testdata", "golden", name+".plan")
			if os.Getenv("QITS_GOLDEN_UPDATE") == "true" {
				if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			b, err := os.ReadFile(path)
			if err != nil || string(b) != got {
				_ = os.WriteFile(path+".got", []byte(got), 0o644)
				t.Fatalf("%s differs from the composed plan (or is missing); the plan is in %s.got. Review it, then QITS_GOLDEN_UPDATE=true go test ./internal/archetypes/", path, path)
			}
		})
	}
}

// Every container step, rendered as the runner runs it, is valid bash.
func TestEveryRenderedStepIsValidShell(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal("bash is needed to check the scripts: ", err)
	}
	releases := slices.Collect(maps.Values(goldenReleases))
	for _, name := range Names() {
		releases = append(releases, "archetype: "+name+"\n")
	}
	for _, release := range releases {
		name := strings.TrimSpace(release)
		plan, err := providedPlan(release, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, ph := range plan.Phases {
			for _, s := range ph.Steps {
				if s.Builtin != "" {
					continue
				}
				cmd := exec.Command(bash, "-n")
				cmd.Stdin = strings.NewReader(dsl.Render(s))
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Errorf("%s %s/%s: bash -n: %v\n%s", name, s.Phase, s.Name, err, out)
				}
			}
		}
	}
}

// The preparer runs several checkout and dependency steps at once, and
// they share /tmp, so none of them names a fixed path there: each keeps
// its files in its own QITS_STEP_TMP or in a mktemp name. A fixed helper
// path was rewritten by one checkout while another ran it ("Text file
// busy"). HOME is the one shared path, a directory nothing writes to.
func TestNoPreparerStepNamesAFixedTmpPath(t *testing.T) {
	fixed := regexp.MustCompile(`/tmp/[A-Za-z0-9_.-]+`)
	for _, name := range Names() {
		plan, err := Plan([]byte("archetype: "+name+"\n"), nil, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, ph := range plan.Phases {
			for _, s := range ph.Steps {
				if s.Phase != dsl.Checkout && s.Phase != dsl.Dependencies {
					continue
				}
				for _, path := range fixed.FindAllString(dsl.Render(s), -1) {
					if !strings.HasSuffix(path, ".XXXXXX") && path != dsl.StepHome {
						t.Errorf("%s %s/%s names %s", name, s.Phase, s.Name, path)
					}
				}
			}
		}
	}
}

// The coverage check comes with java-service and go-service only.
func TestCoverageCheckOnServicesOnly(t *testing.T) {
	for _, name := range Names() {
		plan, err := Plan([]byte("archetype: "+name+"\n"), nil, true)
		if err != nil {
			t.Fatal(err)
		}
		has := slices.ContainsFunc(plan.Phases[2].Steps, func(s dsl.PlanStep) bool { return s.Name == "check golden-master coverage" })
		if has != slices.Contains(dsl.CoverageArchetypes, name) {
			t.Errorf("%s: coverage check %v", name, has)
		}
	}
}

func TestPlanWithOverrides(t *testing.T) {
	release := []byte("archetype: java-service\ncontracts:\n  application: x\n  golden-masters: { from: contracts/gm/ }\nuserflows: true\n")
	overrides := []byte("memory:\n  build/build and test: 8000\n")
	plan, err := Plan(release, overrides, true)
	if err != nil {
		t.Fatal(err)
	}
	var memory int
	var coverage string
	for _, s := range plan.Phases[2].Steps {
		switch s.Name {
		case "build and test":
			memory = s.MemoryMB
		case "check golden-master coverage":
			coverage = s.Script
		}
	}
	if memory != 8000 {
		t.Errorf("build and test memory = %d, want 8000", memory)
	}
	if !strings.Contains(coverage, "QITS_COVERAGE_GOLDEN_MASTERS='contracts/gm' ") {
		t.Errorf("the coverage check does not read the declared index:\n%s", coverage)
	}
}

func TestPlanErrors(t *testing.T) {
	cases := map[string]struct {
		release, overrides string
		want               string
	}{
		"bad release yaml":       {"archetype: [", "", "not YAML"},
		"unknown archetype":      {"archetype: rust-service\n", "", `no archetype "rust-service"`},
		"bad overrides":          {"archetype: oci\n", "steps: []\n", `unknown key "steps"`},
		"release-request slot":   {"archetype: oci\nrelease-request:\n  - script: echo\n", "", "declares release-request:"},
		"slot beside overrides":  {"archetype: oci\nrelease:\n  - script: echo\n", "build:\n  - name: check\n    memory: 500\n    script: ./check.sh\n", "declares release:"},
		"no archetype, no build": {"artifacts: []\n", "dependencies:\n  - name: x\n    key: [a]\n    script: echo\n", "no build step"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var over []byte
			if c.overrides != "" {
				over = []byte(c.overrides)
			}
			_, err := Plan([]byte(c.release), over, true)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want one containing %q", err, c.want)
			}
		})
	}
}

// A repository with no archetype composes from its overrides alone, as the
// wrapper's release.yml (no archetype:) would.
func TestPlanWithoutArchetype(t *testing.T) {
	plan, err := Plan([]byte("artifacts: []\n"), []byte("build:\n  - name: check\n    memory: 500\n    script: ./check.sh\n"), true)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Archetype != "" || !slices.ContainsFunc(plan.Phases[2].Steps, func(s dsl.PlanStep) bool { return s.Name == "check" && s.MemoryMB == 500 }) {
		t.Fatalf("plan = %+v", plan.Phases[2].Steps)
	}
}

// go-service's QA leaves TestOwnPacts to the pacts-go output check
// (qits-3737), and its script falls through to that check when green.
func TestGoServiceChecksItsOwnPacts(t *testing.T) {
	a, err := Load("go-service")
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(a.Steps[dsl.Build], func(s dsl.Step) bool { return s.Name == "build and test" })
	if i < 0 {
		t.Fatal("no build and test step")
	}
	s := a.Steps[dsl.Build][i]
	if !slices.Equal(s.CheckOutputs, []string{"pacts-go"}) {
		t.Errorf("check-outputs = %v, want [pacts-go]", s.CheckOutputs)
	}
	if !strings.Contains(s.Script, `skip='^TestOwnPacts$'`) || !strings.Contains(s.Script, `-skip "$skip"`) {
		t.Error("the go test run does not skip TestOwnPacts")
	}
	// go test's default 10m per package is too close to a database-heavy
	// package's real run (qits-4044).
	if !strings.Contains(s.Script, "-timeout 30m") {
		t.Error("the go test run does not set its -timeout")
	}
	if !strings.HasSuffix(strings.TrimSpace(s.Script), `[ "$status" = 0 ] || exit "$status"`) {
		t.Error("the script ends in an exit, so the appended check never runs")
	}
}

// Until the platform once had a deployed pact for a provider, its build
// passes when the fetch got none, and says that no contract was verified;
// from then on it fails on the empty list, and a fetch that left nothing
// fails always (qits-4846).
func TestGoServiceWithoutDeployedPacts(t *testing.T) {
	plan, err := Plan([]byte("archetype: go-service\n"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	step, _ := planStep(t, plan, dsl.Build, "build and test")
	const sha = "0123456789abcdef0123456789abcdef01234567"
	const said = "NO CONTRACT WAS VERIFIED: no deployed consumer has a pact for qits-x-service, and this platform never had one for qits-x-goservice"
	// The provider's own check, as qits-workspace-godaemon has it.
	const check = `if m, _ := filepath.Glob(os.Getenv("QITS_DEPLOYED_PACTS_DIR") + "/*/*/*.json"); len(m) != 2 { t.Fatal("no pact, or not every one: ", m) }`
	for name, c := range map[string]struct {
		had           string // what qits-release told the step
		fetched, pact bool
		other         string // another test's body
		green, told   bool
		want          string
	}{
		"never one, no pact":                    {had: "false", fetched: true, green: true, told: true},
		"never one, no pact, a red test":        {had: "false", fetched: true, other: `t.Fatal("red")`, told: true, want: "red"},
		"never one, a pact":                     {had: "false", fetched: true, pact: true, green: true},
		"never one, a failed fetch":             {had: "false", want: "fetched no deployed pacts"},
		"once one, no pact":                     {had: "true", fetched: true, want: "no pact"},
		"once one, a pact":                      {had: "true", fetched: true, pact: true, green: true},
		"a step not told whether there was one": {fetched: true, want: "no pact"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, root := repoDir(t, "archetype: go-service\ncontracts:\n  provider: qits-x-service\n", false), t.TempDir()
			bin := goTree(t, dir, "", c.other)
			test := "package x\n\nimport (\n\t\"os\"\n\t\"path/filepath\"\n\t\"testing\"\n)\n\nfunc TestConsumerPacts(t *testing.T) { " + check + " }\n\n" +
				"func TestOwnPacts(t *testing.T) { t.Fatal(\"the pacts-go check runs it\") }\n"
			if err := os.WriteFile(filepath.Join(dir, "pacts_test.go"), []byte(test), 0o644); err != nil {
				t.Fatal(err)
			}
			fetched := filepath.Join(root, "state", "deployed-pacts", sha)
			if c.fetched {
				if err := os.MkdirAll(fetched, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if c.pact {
				for _, name := range []string{"qits-y-service", "qits-z-service"} {
					consumer := filepath.Join(fetched, name, "2026.1.1")
					if err := os.MkdirAll(consumer, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(consumer, name+"_qits-x-service.json"), []byte("{}"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			out, _, err := tryStep(t, step, dir, bin, "QITS_CI_REPO_NAME=qits-x-goservice", "QITS_CI_SHA="+sha,
				dsl.RootEnv+"="+root, dsl.HadDeployedPactsEnv+"="+c.had)
			if (err == nil) != c.green || strings.Contains(out, said) != c.told || !strings.Contains(out, c.want) {
				t.Errorf("%v:\n%s", err, out)
			}
		})
	}
}

// planStep finds a step of a plan by phase and name, and its index.
func planStep(t *testing.T, plan dsl.Plan, phase dsl.Phase, name string) (dsl.PlanStep, int) {
	t.Helper()
	for _, ph := range plan.Phases {
		if ph.Phase != phase {
			continue
		}
		for i, s := range ph.Steps {
			if s.Name == name {
				return s, i
			}
		}
	}
	t.Fatalf("the plan has no %s step %q", phase, name)
	return dsl.PlanStep{}, -1
}

// Every native-image build asks the DSL's native build memory (qits-4024):
// at 6000 MB buildkitd, Maven and native-image in one container were
// OOM-killed.
func TestNativeBuildsAskTheNativeImageBuildMemory(t *testing.T) {
	for _, c := range []struct {
		archetype, release string
		phase              dsl.Phase
		step               string
	}{
		{"java-service", "", dsl.Build, "build image"},
		{"java-service", "", dsl.Publish, "publish image"},
		{"daemon", "", dsl.Build, "build daemon"},
		{"daemon", "", dsl.Publish, "publish daemon"},
		{"daemon", "artifacts:\n  - { type: daemon, name: qits-x-daemon, sbom: out/sbom.json }\n", dsl.Publish, dsl.ExportDaemonStep},
		{"daemon", "artifacts:\n  - { type: daemon, name: qits-x-daemon, sbom: out/sbom.json }\n", dsl.Publish, dsl.ExportDaemonSbomStep},
	} {
		t.Run(c.archetype+"/"+c.step, func(t *testing.T) {
			plan, err := Plan([]byte("archetype: "+c.archetype+"\n"+c.release), nil, true)
			if err != nil {
				t.Fatal(err)
			}
			s, _ := planStep(t, plan, c.phase, c.step)
			if s.MemoryMB != dsl.NativeImageBuildMB || !s.Buildkit {
				t.Errorf("%s/%s asks %d MB (buildkit %v), want %d", c.phase, c.step, s.MemoryMB, s.Buildkit, dsl.NativeImageBuildMB)
			}
		})
	}
}

// A daemon release runs the Maven suite before the native compile, with
// the dependencies fetched first (qits-3756).
func TestDaemonRunsTheMavenSuiteBeforeTheNativeBuild(t *testing.T) {
	plan, err := Plan([]byte("archetype: daemon\n"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	planStep(t, plan, dsl.Dependencies, "maven dependencies")
	test, ti := planStep(t, plan, dsl.Build, "build and test")
	_, di := planStep(t, plan, dsl.Build, "build daemon")
	if ti >= di {
		t.Errorf("build and test is step %d, build daemon %d: the suite runs first", ti, di)
	}
	if test.MemoryMB != 6000 || test.TimeoutSeconds != 2400 || test.Image != dsl.DefaultImage {
		t.Errorf("build and test = %d MB, %ds, %s", test.MemoryMB, test.TimeoutSeconds, test.Image)
	}
	if !strings.Contains(test.Script, "./mvnw -B -ntp -s .qits-maven-settings.xml verify") {
		t.Errorf("build and test does not run verify:\n%s", test.Script)
	}
}

// The daemon repositories that carried their own `build and test` (with
// before: build daemon, as qits-mirror-node-daemon's) still compose once
// the archetype has one: theirs replaces it in its place.
func TestDaemonRepositoryBuildAndTestStillReplacesTheArchetypes(t *testing.T) {
	overrides := "build:\n  - name: build and test\n    before: build daemon\n    memory: 6000\n    timeout: 2400\n    script: ./mvnw verify\n"
	plan, err := Plan([]byte("archetype: daemon\n"), []byte(overrides), false)
	if err != nil {
		t.Fatal(err)
	}
	test, ti := planStep(t, plan, dsl.Build, "build and test")
	_, di := planStep(t, plan, dsl.Build, "build daemon")
	if test.Owner != dsl.OwnerRepository || strings.TrimSpace(test.Script) != "./mvnw verify" || ti >= di {
		t.Errorf("build and test = %+v at %d (build daemon at %d)", test, ti, di)
	}
	var n int
	for _, s := range plan.Phases[2].Steps {
		if s.Name == "build and test" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d build and test steps", n)
	}
}

// The oci archetype's Maven steps: in the plan of every oci repository, in
// order. It packages no jar itself: the platform's publish oci jars does,
// where release.yml declares a maven artifact.
func TestOciHasTheMavenSteps(t *testing.T) {
	plan, err := Plan([]byte("archetype: oci\n"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	planStep(t, plan, dsl.Dependencies, "maven dependencies")
	_, ti := planStep(t, plan, dsl.Build, "build and test")
	_, bi := planStep(t, plan, dsl.Build, "build image")
	if ti >= bi {
		t.Errorf("build and test is step %d, build image %d", ti, bi)
	}
	for _, s := range plan.Phases[3].Steps {
		if s.Name == "publish jars" || s.Name == dsl.PublishOciMavenStep {
			t.Errorf("an oci repository with no maven artifact has a publish step %q", s.Name)
		}
	}
}

// runStep runs a step's own script (not the platform prologue) in dir,
// with a ./mvnw that records its arguments, and answers its output and
// the recorded calls.
func runStep(t *testing.T, s dsl.PlanStep, dir string) (string, string) {
	t.Helper()
	out, calls, err := tryStep(t, s, dir, "")
	if err != nil {
		t.Fatalf("%s/%s: %v\n%s", s.Phase, s.Name, err, out)
	}
	return out, calls
}

// tryStep is runStep for a step that may fail. bin, when set, is a
// directory put first in PATH; the mvnw exits with QITS_TEST_MVNW_EXIT.
func tryStep(t *testing.T, s dsl.PlanStep, dir, bin string, env ...string) (string, string, error) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(dir, "mvnw.calls")
	mvnw := "#!/bin/sh\necho \"$*\" >> " + calls + "\nexit \"${QITS_TEST_MVNW_EXIT:-0}\"\n"
	if err := os.WriteFile(filepath.Join(dir, "mvnw"), []byte(mvnw), 0o755); err != nil {
		t.Fatal(err)
	}
	// The step clears its pacts directory first. In this repository's own gate
	// that is the one internal/contracts reads at the same time.
	script := strings.ReplaceAll(s.Script, "/tmp/qits-deployed-pacts", filepath.Join(t.TempDir(), "qits-deployed-pacts"))
	cmd := exec.Command(bash, "-c", "set -eu\n"+script)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "QITS_DOMAIN=example.test", "QITS_STEP_TMP="+t.TempDir(), "QITS_VERSION=2026.1.1")
	if bin != "" {
		cmd.Env = append(cmd.Env, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	b, _ := os.ReadFile(calls)
	return string(out), string(b), err
}

func repoDir(t *testing.T, release string, pom bool) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".config", "qits"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".config", "qits", "release.yml"), []byte(release), 0o644); err != nil {
		t.Fatal(err)
	}
	if pom {
		if err := os.WriteFile(filepath.Join(dir, "pom.xml"), []byte("<project/>\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// An oci repository with no maven artifact (qits-workspace-oci has a
// pom.xml and declares only its image) runs no Maven; one that declares
// it (qits-workspace-editor-oci) fetches its dependencies and verifies it.
func TestOciMavenStepsRunOnlyForADeclaredMavenArtifact(t *testing.T) {
	imageOnly := "archetype: oci\nartifacts:\n  - { type: docker, name: qits/workspace-base, sbom: sbom.json }\n"
	editor := "archetype: oci\nartifacts:\n  - { type: docker, name: qits/workspace-editor, sbom: sbom.json }\n" +
		"  # a { type: maven } in a comment does not count\n" +
		"  - { type: maven, name: \"eu.wohlben.qits:qits-workspace-editor-image\", sbom: target/sbom.json }\n"
	plan, err := Plan([]byte(imageOnly), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	deps, _ := planStep(t, plan, dsl.Dependencies, "maven dependencies")
	test, _ := planStep(t, plan, dsl.Build, "build and test")
	for _, s := range []dsl.PlanStep{deps, test} {
		for _, pom := range []bool{false, true} {
			out, calls := runStep(t, s, repoDir(t, imageOnly, pom))
			if calls != "" || !strings.Contains(out, "declares no maven artifact") {
				t.Errorf("%s/%s with pom.xml %v, no maven artifact: ran %q, said %q", s.Phase, s.Name, pom, calls, out)
			}
		}
	}
	for _, s := range []dsl.PlanStep{deps, test} {
		out, calls := runStep(t, s, repoDir(t, editor, false))
		if calls != "" || !strings.Contains(out, "no pom.xml") {
			t.Errorf("%s/%s with no pom.xml: ran %q, said %q", s.Phase, s.Name, calls, out)
		}
	}
	want := map[string]string{
		deps.Name: "maven-dependency-plugin:3.8.1:go-offline",
		test.Name: "-s .qits-maven-settings.xml verify",
	}
	for _, s := range []dsl.PlanStep{deps, test} {
		_, calls := runStep(t, s, repoDir(t, editor, true))
		if !strings.Contains(calls, want[s.Name]) {
			t.Errorf("%s/%s ran %q, want %q", s.Phase, s.Name, calls, want[s.Name])
		}
	}
}

// daemonSteps are the dependency and test steps of the daemon archetype.
func daemonSteps(t *testing.T) (maven, goModules, test dsl.PlanStep) {
	t.Helper()
	plan, err := Plan([]byte("archetype: daemon\n"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	maven, _ = planStep(t, plan, dsl.Dependencies, "maven dependencies")
	goModules, _ = planStep(t, plan, dsl.Dependencies, "go modules")
	test, _ = planStep(t, plan, dsl.Build, "build and test")
	return maven, goModules, test
}

// goTree writes a Go module into dir/sub whose one test passes or fails,
// and answers a directory with a gotestsum that writes its two files and
// runs go test with what follows --.
func goTree(t *testing.T, dir, sub, body string) string {
	t.Helper()
	bin := t.TempDir()
	for p, content := range map[string]string{
		filepath.Join(dir, sub, "go.mod"):    "module example.test/x\n\ngo 1.21\n",
		filepath.Join(dir, sub, "x.go"):      "package x\n\nfunc X() int { return 1 }\n",
		filepath.Join(dir, sub, "x_test.go"): "package x\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { " + body + " }\n",
		filepath.Join(bin, "gotestsum"):      "#!/bin/sh\n[ \"$1\" = --junitfile ] && [ \"$3\" = --jsonfile ] && [ \"$5\" = -- ] || exit 2\necho '<testsuites/>' > \"$2\"\n: > \"$4\"\nshift 5\nexec go test \"$@\"\n",
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}

// A Maven-only daemon runs its Maven steps, and its suite's status is the
// step's; nothing of Go runs. A nested go.mod does not make it a Go daemon.
func TestDaemonMavenOnlyRunsMavenAlone(t *testing.T) {
	maven, goModules, test := daemonSteps(t)
	dir := repoDir(t, "archetype: daemon\n", true)
	bin := goTree(t, dir, "tools", `t.Fatal("not run")`)
	if _, calls := runStep(t, maven, dir); !strings.Contains(calls, "maven-dependency-plugin") {
		t.Errorf("maven dependencies ran %q", calls)
	}
	if out, _ := runStep(t, goModules, dir); !strings.Contains(out, "no go.mod") || strings.Contains(out, "go mod download") {
		t.Errorf("go modules said %q", out)
	}
	dir = repoDir(t, "archetype: daemon\n", true)
	// Empty: a release step has the address of its node's mirror here.
	out, calls, err := tryStep(t, test, dir, bin, "QITS_MAVEN_REPOSITORY_URL=")
	if want := "-B -ntp -s .qits-maven-settings.xml verify -Dqits.maven.repository.url=https://registry.qits.example.test/artifacts/maven/maven\n"; err != nil || calls != want || out != "" {
		t.Errorf("build and test: %v, ran %q, said %q", err, calls, out)
	}
	if _, err := os.Stat(filepath.Join(dir, ".qits-reports")); err == nil {
		t.Error("a Maven-only daemon got .qits-reports")
	}
	var exit *exec.ExitError
	if out, _, err := tryStep(t, test, dir, bin, "QITS_TEST_MVNW_EXIT=7"); !errors.As(err, &exit) || exit.ExitCode() != 7 {
		t.Errorf("a red Maven suite: %v\n%s", err, out)
	}
}

// A Go daemon vets and tests every module, with go-service's report files,
// and a failing test or go vet fails the step (qits-4659).
func TestDaemonGoOnlyRunsTheGoSuite(t *testing.T) {
	maven, goModules, test := daemonSteps(t)
	dir := repoDir(t, "archetype: daemon\n", false)
	goTree(t, dir, "", "X()")
	bin := goTree(t, dir, "tools/gen", "X()")
	if out, calls := runStep(t, maven, dir); calls != "" || !strings.Contains(out, "no pom.xml") {
		t.Errorf("maven dependencies ran %q, said %q", calls, out)
	}
	if out, _ := runStep(t, goModules, dir); !strings.Contains(out, "go mod download in .\n") || !strings.Contains(out, "go mod download in ./tools/gen\n") {
		t.Errorf("go modules said %q", out)
	}
	out, calls, err := tryStep(t, test, dir, bin)
	if err != nil || calls != "" {
		t.Fatalf("build and test: %v, ran %q\n%s", err, calls, out)
	}
	for _, f := range []string{"go-root.xml", "go-root.json", "go-cover.out", "go-tools-gen.xml", "go-tools-gen.json", "go-cover-tools-gen.out"} {
		if _, err := os.Stat(filepath.Join(dir, ".qits-reports", f)); err != nil {
			t.Error(err)
		}
	}
	for name, body := range map[string]string{"a failing test": `t.Fatal("red")`, "go vet": `t.Logf("%d", "x")`,
		// Only the full go vet finds it, not the part that go test runs by itself.
		"all of go vet": `return; X()`} {
		goTree(t, dir, "", body)
		if out, _, err := tryStep(t, test, dir, bin); err == nil {
			t.Errorf("%s passed:\n%s", name, out)
		}
	}
}

// A daemon with both languages runs both suites, whichever is red.
func TestDaemonWithBothLanguagesRunsBothSuites(t *testing.T) {
	_, _, test := daemonSteps(t)
	for _, c := range []struct {
		body, mvnw string
		green      bool
	}{{"X()", "0", true}, {"X()", "1", false}, {`t.Fatal("red")`, "0", false}} {
		dir := repoDir(t, "archetype: daemon\n", true)
		bin := goTree(t, dir, "", c.body)
		out, calls, err := tryStep(t, test, dir, bin, "QITS_TEST_MVNW_EXIT="+c.mvnw)
		if (err == nil) != c.green || !strings.Contains(calls, "verify") || !strings.Contains(out, "go vet and go test in .\n") {
			t.Errorf("mvnw exit %s, test %s: %v, ran %q\n%s", c.mvnw, c.body, err, calls, out)
		}
	}
}

// A daemon with neither language fails instead of passing untested.
func TestDaemonWithNeitherLanguageFails(t *testing.T) {
	_, _, test := daemonSteps(t)
	out, _, err := tryStep(t, test, repoDir(t, "archetype: daemon\n", false), "")
	if err == nil || !strings.Contains(out, "no pom.xml and no go.mod at the repository root") {
		t.Errorf("%v\n%s", err, out)
	}
}

// An oci repository that also declares a Maven artifact (such as
// qits-workspace-editor-oci's version coordinate jar) gets a publish step to
// package the jar and SBOM before stage-artifacts runs.
func TestOciWithMavenArtifactAddsPublishOciJarsStep(t *testing.T) {
	yml := "archetype: oci\nartifacts:\n  - { type: docker, name: qits/workspace-editor }\n  - { type: maven, name: \"eu.wohlben.qits:qits-workspace-editor-image\", sbom: target/sbom.json }\n"
	plan, err := Plan([]byte(yml), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	pub := plan.Phases[3].Steps
	jarIdx := slices.IndexFunc(pub, func(s dsl.PlanStep) bool { return s.Name == dsl.PublishOciMavenStep })
	stageIdx := slices.IndexFunc(pub, func(s dsl.PlanStep) bool { return s.Name == dsl.StageArtifactsStep })
	if jarIdx < 0 || stageIdx < 0 || jarIdx >= stageIdx {
		t.Fatalf("publish steps = %v, want %q before %q", pub, dsl.PublishOciMavenStep, dsl.StageArtifactsStep)
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bash, "-n")
	cmd.Stdin = strings.NewReader(dsl.Render(pub[jarIdx]))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bash -n: %v\n%s", err, out)
	}
}

// qits-5462: no archetype turns the memory probe (qits-4007) on; a
// repository's release.yml says otherwise with memory: {probe:}.
func TestTheMemoryProbeIsOffForEveryArchetype(t *testing.T) {
	for _, name := range Names() {
		plan, err := Plan([]byte("archetype: "+name+"\n"), nil, false)
		if err != nil {
			t.Fatal(err)
		}
		if plan.MemoryProbe {
			t.Errorf("%s: memory probe on, want off", name)
		}
	}
	for _, c := range []struct {
		release string
		want    bool
	}{
		{"archetype: go-service\nmemory: { probe: false }\n", false},
		{"archetype: go-library\nmemory:\n  probe: false\n", false},
		{"archetype: java-service\nmemory: { probe: true }\n", true},
		{"archetype: go-service\nmemory: { probe: true }\n", true},
		{"memory: { probe: true }\n", true},
	} {
		overrides := []byte(nil)
		if !strings.Contains(c.release, "archetype:") {
			overrides = []byte("build:\n  - name: b\n    memory: 100\n    script: make\n")
		}
		plan, err := Plan([]byte(c.release), overrides, false)
		if err != nil {
			t.Fatalf("%q: %v", c.release, err)
		}
		if plan.MemoryProbe != c.want {
			t.Errorf("%q: memory probe %v, want %v", c.release, plan.MemoryProbe, c.want)
		}
	}
}

// qits-4173: release.yml's requires: reaches the plan, which every RELEASE
// lease of the request reads it from.
func TestRequiresReachesThePlan(t *testing.T) {
	plan, err := Plan([]byte("archetype: go-service\nrequires: [kvm]\n"), nil, false)
	if err != nil || len(plan.Requires) != 1 || plan.Requires[0] != "kvm" {
		t.Fatalf("%v %v", plan.Requires, err)
	}
	if plan, err := Plan([]byte("archetype: go-service\n"), nil, false); err != nil || plan.Requires != nil {
		t.Fatalf("%v %v", plan.Requires, err)
	}
}

// The release steps that publish a Go module take the go.mod of the platform's
// module prefix: the domain's, or the one the step is told (qits-4823).
func TestGoModulesArePublishedUnderTheModulePrefix(t *testing.T) {
	const told = "QITS_GO_MODULE_PREFIX=qits.sources.example"
	for _, c := range []struct{ archetype, step string }{{"go-library", "publish modules"}, {"go-service", "SBOMs of the Go modules"}} {
		for _, r := range []struct {
			module, refused string // refused is "" for a pass
			env             []string
		}{
			{"qits.example.test/qits-demo", "", nil},
			{"qits.sources.example/qits-demo", "is published as qits.example.test/qits-demo", nil},
			{"qits.sources.example/qits-demo", "", []string{told}},
			{"qits.example.test/qits-demo", "is published as qits.sources.example/qits-demo", []string{told}},
		} {
			release := "archetype: " + c.archetype + "\nartifacts:\n  - { type: go, name: qits-demo, path: ., sbom: .sbom/sbom.json }\n"
			a, err := Load(c.archetype)
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(a.Steps[dsl.Publish], func(s dsl.Step) bool { return s.Name == c.step })
			if i < 0 {
				t.Fatalf("%s has no step %q", c.archetype, c.step)
			}
			dir := repoDir(t, release, false)
			for name, content := range map[string]string{"go.mod": "module " + r.module + "\n\ngo 1.22\n", "main.go": "package main\n\nfunc main() {}\n"} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			for _, args := range [][]string{{"init", "--quiet"}, {"add", "."},
				{"-c", "user.name=t", "-c", "user.email=t@example.test", "commit", "--quiet", "-m", "x"}, {"tag", "2026.1204.1"}} {
				if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v %s", args, err, out)
				}
			}
			out, _, err := tryStep(t, dsl.PlanStep{Phase: dsl.Publish, Name: c.step, Script: a.Steps[dsl.Publish][i].Script}, dir,
				fakeTools(t, "buildctl", "cyclonedx-gomod"), append([]string{"QITS_IMAGE_REPOSITORY=qits", "QITS_VERSION=2026.1204.1"}, r.env...)...)
			want := r.refused
			if want == "" {
				want = "wrote .sbom/sbom.json for " + r.module
			}
			if (err == nil) != (r.refused == "") || !strings.Contains(out, want) {
				t.Errorf("%s, %s, %v: %v, want %q:\n%s", c.archetype, r.module, r.env, err, want, out)
			}
		}
	}
}

// The step for Go modules is in a go-service's plan only when release.yml
// declares one, and a release runs it: it is no buildkit step (qits-5801).
func TestAGoServicesModuleStepIsThereOnlyForAModule(t *testing.T) {
	const step = "SBOMs of the Go modules"
	of := func(artifacts string) (found []dsl.PlanStep) {
		plan, err := Plan([]byte("archetype: go-service\nartifacts:\n  - { type: docker, name: qits/x, sbom: .sbom/sbom.json }\n"+artifacts), nil, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range plan.Phases[len(plan.Phases)-1].Steps {
			if s.Name == step {
				found = append(found, s)
			}
		}
		return found
	}
	if got := of("  - { type: npm, name: \"@qits/x\", sbom: sbom.json }\n"); got != nil {
		t.Errorf("without a Go module: %+v", got)
	}
	got := of("  - { type: go, name: x-golib, path: golib, sbom: golib/.sbom/sbom.json }\n")
	if len(got) != 1 || got[0].Buildkit || got[0].MemoryMB != 1000 || strings.Contains(got[0].Script, "@go-") {
		t.Errorf("with a Go module: %+v", got)
	}
	if strings.Contains(got[0].Script, "go build") || strings.Count(goModuleSboms, goBuildLine) != 1 {
		t.Error("the line of go-library's build is not left out of the step")
	}
}

// Each recipe says what it makes of the types it is for (qits-5801): a type
// left out turns the build of each repository that declares one red.
func TestTheRecipesSayWhatTheyMake(t *testing.T) {
	target := "{path}/target/sbom.json"
	for name, want := range map[string][]dsl.Makes{
		"android-app":            {{Type: "apk", File: dsl.MakesDeclared}},
		"android-library":        {{Type: "maven", File: dsl.MakesDeclared, Sbom: dsl.MakesDeclared}},
		"app":                    nil,
		"cli":                    nil,
		"daemon":                 {{Type: "maven", File: dsl.MakesDeclared, Sbom: target}},
		"go-library":             {{Type: "go", Sbom: dsl.MakesDeclared}},
		"go-service":             {{Type: "go", Sbom: dsl.MakesDeclared}},
		"java-service":           {{Type: "maven", File: dsl.MakesDeclared, Sbom: target}},
		"kotlin-android-library": {{Type: "maven", File: dsl.MakesDeclared, Sbom: dsl.MakesDeclared}},
		"maven-library":          {{Type: "maven", File: dsl.MakesDeclared, Sbom: target}},
		"npm-library":            {{Type: "npm", File: dsl.MakesDeclared, Sbom: "sbom.json"}, {Type: "docs", File: "storybook-static"}},
		"oci":                    nil,
		"spa-frontend":           nil,
	} {
		a, err := Load(name)
		if err != nil {
			t.Fatal(err)
		}
		var got []dsl.Makes
		for _, s := range a.Steps[dsl.Publish] {
			if s.Buildkit && s.Makes != nil {
				t.Errorf("%s: %q makes something, and a release does not run it", name, s.Name)
			}
			got = append(got, s.Makes...)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s makes %+v, want %+v", name, got, want)
		}
	}
	if len(want) != 13 {
		t.Errorf("%d recipes; say here what a new one makes", len(want))
	}
}

// qits-5243: rewrite-timestamp: changes no step of a repository's plan, so no
// step's digest: the platform builds the image itself, and only that build
// reads it.
func TestRewriteTimestampChangesNoPlan(t *testing.T) {
	plan := func(build string) dsl.Plan {
		t.Helper()
		p, err := Plan([]byte("archetype: oci\nartifacts:\n  - { type: docker, name: qits/a, build: { "+build+" } }\n"), nil, true)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	want := plan("latest: true")
	for _, build := range []string{"latest: true, rewrite-timestamp: true", "latest: true, rewrite-timestamp: false"} {
		if got := plan(build); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: another plan:\n%+v\nwant\n%+v", build, got, want)
		}
	}
}

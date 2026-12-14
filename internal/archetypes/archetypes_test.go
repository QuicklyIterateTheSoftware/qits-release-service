package archetypes

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
)

// The ten archetypes of qits-ci, each shipped here.
var want = []string{"app", "cli", "daemon", "go-library", "go-service", "java-service", "maven-library", "npm-library", "oci", "spa-frontend"}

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
func TestGoldenPlans(t *testing.T) {
	for _, name := range Names() {
		t.Run(name, func(t *testing.T) {
			plan, err := Plan([]byte("archetype: "+name+"\n"), nil, true)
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
	for _, name := range Names() {
		plan, err := Plan([]byte("archetype: "+name+"\n"), nil, false)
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
	if !strings.Contains(coverage, "--index 'contracts/gm/index.json'") {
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
		"no archetype, no build": {"artifacts: []\n", "checkout:\n  - name: x\n    script: echo\n", "no build step"},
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
	plan, err := Plan([]byte("release-request:\n  - script: echo\n"), []byte("build:\n  - name: check\n    memory: 500\n    script: ./check.sh\n"), true)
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
	if !strings.Contains(s.Script, `-skip '^TestOwnPacts$'`) {
		t.Error("the go test run does not skip TestOwnPacts")
	}
	if !strings.HasSuffix(strings.TrimSpace(s.Script), `[ "$status" = 0 ] || exit "$status"`) {
		t.Error("the script ends in an exit, so the appended check never runs")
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

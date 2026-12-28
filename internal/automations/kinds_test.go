package automations

import (
	"context"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
)

// Each kind runs its own script with its memory and no token, then the
// platform's publish step at 0 MB; the estate pins have no run step.
func TestStepsOfEachKind(t *testing.T) {
	for _, k := range Kinds {
		steps := Steps(k, "tools:1")
		publish := steps[len(steps)-1]
		if publish.Name != PublishStep(k.Name) || publish.Image != "tools:1" || publish.MemoryMB != 0 ||
			!strings.Contains(publish.Script, PublishCommand) || publish.Phase != dsl.Automation {
			t.Errorf("%s: %+v", k.Name, publish)
		}
		if kind, pub := KindOfStep(publish.Name); kind != k.Name || !pub {
			t.Errorf("%s: %s %v", k.Name, kind, pub)
		}
		if k.Script == "" {
			if len(steps) != 1 {
				t.Errorf("%s: %d steps", k.Name, len(steps))
			}
			continue
		}
		wantSteps := 2
		runIdx := 0
		if k.TapesKit {
			wantSteps = 3
			runIdx = 1
			build := steps[0]
			if build.Name != BuildStep(k.Name) || !build.Buildkit || build.MemoryMB != dsl.NativeImageBuildMB || build.LimitMB != dsl.NativeImageBuildMB || build.Phase != dsl.Automation {
				t.Errorf("%s build step: %+v", k.Name, build)
			}
			if kind, pub := KindOfStep(build.Name); kind != k.Name || pub {
				t.Errorf("%s build step kind: %s %v", k.Name, kind, pub)
			}
		}
		run := steps[runIdx]
		if len(steps) != wantSteps || run.Name != RunStep(k.Name) || run.MemoryMB != k.MemoryMB || run.MemoryMB == 0 || run.Script != k.Script || run.Image != dsl.DefaultImage || run.User == "" {
			t.Errorf("%s: %+v", k.Name, run)
		}
		if run.Buildkit || publish.Buildkit {
			t.Errorf("%s: unexpected buildkit on run=%v publish=%v", k.Name, run.Buildkit, publish.Buildkit)
		}
		if kind, pub := KindOfStep(run.Name); kind != k.Name || pub {
			t.Errorf("%s: %s %v", k.Name, kind, pub)
		}
	}
	if _, ok := KindOf("nope"); ok {
		t.Fatal("an unknown kind")
	}
	npm, ok := KindOf("golden-recordings-npm")
	if !ok || npm.MemoryMB < 5000 {
		t.Fatalf("golden-recordings-npm memory %d MB, want >= 5000 MB", npm.MemoryMB)
	}
	for _, name := range []string{"golden-recordings-maven", "golden-recordings-npm", "pacts-go"} {
		k, ok := KindOf(name)
		if !ok || !strings.Contains(k.Script, "checkout -- ':!pacts/*.json'") {
			t.Errorf("%s script must restore tracked files outside pacts/*.json", name)
		}
	}
}

// pacts-go (qits-3737): a derived kind committing pacts/*.json alone, QA
// checked but never deferred, with no approval, run again by a library bump (go.mod, go.sum) as by a source
// change; the run is the ci kind file's, TestOwnPacts alone in update mode.
func TestPactsGoKind(t *testing.T) {
	k, ok := KindOf("pacts-go")
	if !ok {
		t.Fatal("no pacts-go kind")
	}
	if k.Stage != StageDerived || len(k.Paths) != 1 || k.Paths[0] != "pacts/*.json" || !k.CheckedByQA || !k.RunsWhenChecked || len(k.Admits) != 0 ||
		k.User != dsl.DefaultUser || k.MemoryMB < 3000 || k.Bump || k.RunEnv {
		t.Fatalf("%+v", k)
	}
	for _, p := range []string{"go.mod", "go.sum", "tools/go.sum", "internal/x/y.go", dsl.ReleasePath} {
		if !touched([]string{p}, k.Inputs) {
			t.Errorf("%s is not an input", p)
		}
	}
	if touched([]string{"pacts/a_b.json", "README.md"}, k.Inputs) {
		t.Error("its own output or a README is an input")
	}
	for _, want := range []string{"QITS_GOLDEN_UPDATE=true go test -count=1 -run '^TestOwnPacts$' .", "export CGO_ENABLED=1",
		"'^func TestOwnPacts\\('"} {
		if !strings.Contains(k.Script, want) {
			t.Errorf("the script has no %s", want)
		}
	}
	if !slices.Contains(dsl.OutputKinds, "pacts-go") {
		t.Error("pacts-go is no check-outputs kind")
	}
}

// openapigen (qits-4859): a derived kind, so it runs after the dependency
// bump, that commits the one generated file with no approval. The document and
// the version of the generator make it run again, other code does not.
func TestOpenapigenKind(t *testing.T) {
	k := mustKind(t, "openapigen")
	if k.Stage != StageDerived || !slices.Equal(k.Paths, []string{"internal/apigen/openapi.gen.go"}) || len(k.Admits) != 0 || k.CheckedByQA || k.Bump {
		t.Fatalf("%+v", k)
	}
	for _, p := range []string{"docs/openapi.yml", "go.mod", "go.sum"} {
		if !touched([]string{p}, k.Inputs) {
			t.Errorf("%s is not an input", p)
		}
	}
	if touched([]string{"internal/apigen/openapi.gen.go", "internal/api/api.go", "tools/go.mod"}, k.Inputs) {
		t.Error("its own output or other code is an input")
	}
}

// The entity map's path: release.yml's, when it is a plain, safe path.
func TestEntitiesPath(t *testing.T) {
	for in, want := range map[string]string{
		"contracts:\n  entities: docs/e.json\n": "docs/e.json",
		"contracts:\n  entities: ../e.json\n":   "",
		"contracts:\n  entities: {path: a}\n":   "",
		"contracts: [":                          "",
		"archetype: go-service\n":               "",
	} {
		if got := EntitiesPath([]byte(in)); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// Run passes until its context ends.
func TestRunPassesUntilCancelled(t *testing.T) {
	w := newWorld(t)
	w.gh.files[sha1Fold] = map[string]string{"tapes/prepare.sh": ""}
	sha := sha1Fold
	if err := w.q.UpdateRequest(ctx, updateTo(sha)); err != nil {
		t.Fatal(err)
	}
	c, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { w.s.Run(c, 10*time.Millisecond); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for len(w.states(sha1Fold)) != len(Kinds) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if len(w.states(sha1Fold)) != len(Kinds) {
		t.Fatal("never decided")
	}
}

// qits-3958: an automation's worktree is kept across a request's folds, so a maven run that
// compiles starts clean: a class of a branch that left the fold since never runs again.
func TestMavenAutomationsStartClean(t *testing.T) {
	for _, kind := range []string{"golden-recordings-maven", "entity-exposure"} {
		text := script(kind)
		i := strings.Index(text, "./mvnw ")
		if i < 0 {
			t.Fatalf("%s runs no maven", kind)
		}
		call := text[i:]
		if end := strings.Index(call, "\n\n"); end >= 0 {
			call = call[:end]
		}
		if !strings.Contains(call, " clean ") {
			t.Errorf("%s's maven run does not start clean:\n%s", kind, call)
		}
	}
}

// The steps that run the tools image's binary say so (dsl.RunsTool): the
// service hands them their token in their environment, which a binary older
// than tool.Secret still reads (qits-3510). A kind's run is no such step.
func TestPublishAndReleaseCommitRunTheTool(t *testing.T) {
	for _, s := range Steps(mustKind(t, "entity-diagram"), "qits/build-images/release-tools:x") {
		if _, publish := KindOfStep(s.Name); dsl.RunsTool(s) != publish {
			t.Fatalf("%s: runs the tool %v", s.Name, dsl.RunsTool(s))
		}
	}
	if !dsl.RunsTool(ReleaseCommitStep("qits/build-images/release-tools:x")) {
		t.Fatal("the release commit step")
	}
	pub, ok := dsl.ToolCommand(dsl.BuiltinPublishArtifacts)
	if !ok || !dsl.RunsTool(dsl.ToolStep(dsl.PlanStep{Phase: dsl.Publish, Name: dsl.PublishArtifactsStep, Builtin: dsl.BuiltinPublishArtifacts}, "x")) || pub == "" {
		t.Fatal("the publish artifacts step")
	}
}

func mustKind(t *testing.T, name string) Kind {
	t.Helper()
	k, ok := KindOf(name)
	if !ok {
		t.Fatal(name)
	}
	return k
}

// Only the npm recordings' run step takes the CPU last (qits-5541), and its
// planned step, whose digest names it, stays as it is.
func TestTheNpmRecordingsTakeTheCPULast(t *testing.T) {
	for _, k := range Kinds {
		for _, step := range Steps(k, "tools:1") {
			got := Prioritised(step)
			want := step.Script
			if step.Name == "run golden-recordings-npm" {
				want = backgroundPriority + want
			}
			if got.Script != want || strings.Contains(step.Script, "renice") {
				t.Errorf("%s: the script starts %.80q", step.Name, got.Script)
			}
		}
	}
	// A repository's own step of that name is not the platform's.
	own := dsl.PlanStep{Phase: dsl.Build, Name: "run golden-recordings-npm", Owner: "repository", Script: "true\n"}
	if got := Prioritised(own); got.Script != own.Script {
		t.Errorf("a build step: %q", got.Script)
	}
}

// A container without renice, or one that refuses it, runs the step at the
// normal priority and says so.
func TestAStepRunsWithoutItsPriority(t *testing.T) {
	for name, renice := range map[string]string{"missing": "PATH=/nowhere\n", "refused": "renice() { return 1; }\n"} {
		out, err := exec.Command("/bin/sh", "-c", "set -eu\n"+renice+backgroundPriority+"echo ran\n").CombinedOutput()
		if err != nil || !strings.Contains(string(out), "normal CPU priority") || !strings.HasSuffix(string(out), "ran\n") {
			t.Errorf("%s: %v: %s", name, err, out)
		}
	}
}

package archetypes

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
)

const androidLibraryRelease = "archetype: android-library\n" +
	"android-library: { package: ./tunnel, javapkg: eu.wohlben.qits.tunnel, androidapi: 29 }\n" +
	"artifacts:\n  - { type: maven, name: \"eu.wohlben.qits:qits-network-access-tunnel\", path: core, sbom: core/target/sbom.json }\n"

// fakeTools puts recording stand-ins for the named commands on PATH: each
// appends its arguments to <dir>/<name>.calls and writes the file after -o
// or -output.
func fakeTools(t *testing.T, names ...string) (bin string) {
	t.Helper()
	bin = t.TempDir()
	for _, name := range names {
		script := "#!/bin/sh\necho \"$PWD: $*\" >> " + filepath.Join(bin, name+".calls") + "\n" +
			"while [ $# -gt 0 ]; do case \"$1\" in -o|-output) shift; echo out > \"$1\" ;; esac; shift; done\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}

func runIn(t *testing.T, s dsl.PlanStep, dir string, env ...string) string {
	t.Helper()
	cmd := exec.Command("bash", "-c", "set -eu\n"+s.Script)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s/%s: %v\n%s", s.Phase, s.Name, err, out)
	}
	return string(out)
}

// qits-4185: QA binds into the step's own directory; the publish binds the
// release's .aar where the stage step reads it, and the declared SBOM.
func TestAndroidLibraryBindsWithTheDeclaredValues(t *testing.T) {
	plan, err := Plan([]byte(androidLibraryRelease), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	bin := fakeTools(t, "gomobile", "cyclonedx-gomod")
	env := []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "ANDROID_HOME=/opt/android-sdk", "ANDROID_NDK_HOME=/opt/android-sdk/ndk/x",
		"QITS_VERSION=2026.1219.120000"}
	tree := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tree, "core"), 0o755); err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	smoke, _ := planStep(t, plan, dsl.Build, "smoke bind")
	runIn(t, smoke, tree, append(env, "QITS_STEP_TMP="+tmp)...)
	if _, err := os.Stat(filepath.Join(tmp, "smoke.aar")); err != nil {
		t.Fatal("the smoke bind wrote no .aar into the step's directory")
	}
	bind, _ := planStep(t, plan, dsl.Publish, "bind aar")
	runIn(t, bind, tree, append(env, "QITS_STEP_TMP="+tmp)...)
	for _, f := range []string{"core/target/qits-network-access-tunnel-2026.1219.120000.aar", "core/target/sbom.json"} {
		if _, err := os.Stat(filepath.Join(tree, f)); err != nil {
			t.Errorf("the publish wrote no %s", f)
		}
	}
	calls, _ := os.ReadFile(filepath.Join(bin, "gomobile.calls"))
	core, _ := filepath.EvalSymlinks(filepath.Join(tree, "core"))
	for _, line := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
		if !strings.HasPrefix(line, core+": bind -target android -androidapi 29 -javapkg eu.wohlben.qits.tunnel -o ") || !strings.HasSuffix(line, " ./tunnel") {
			t.Errorf("gomobile ran %q", line)
		}
	}
	if n := strings.Count(string(calls), "\n"); n != 2 {
		t.Errorf("gomobile ran %d times", n)
	}
	// Every Android step and the plan's platform steps around them are valid shell.
	for _, ph := range plan.Phases {
		for _, s := range ph.Steps {
			if s.Builtin != "" {
				continue
			}
			cmd := exec.Command("bash", "-n")
			cmd.Stdin = strings.NewReader(dsl.Render(s))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("%s/%s: bash -n: %v\n%s", s.Phase, s.Name, err, out)
			}
		}
	}
}

// Without android-library: in release.yml the plan composes, and the bind
// steps stop saying what is missing.
func TestAndroidLibraryWithoutItsValuesSaysSo(t *testing.T) {
	plan, err := Plan([]byte("archetype: android-library\n"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := planStep(t, plan, dsl.Publish, "bind aar")
	cmd := exec.Command("bash", "-c", "set -eu\n"+s.Script)
	cmd.Env = append(os.Environ(), "QITS_VERSION=2026.1219.120000")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "declares no android-library:") {
		t.Fatalf("%v %s", err, out)
	}
}

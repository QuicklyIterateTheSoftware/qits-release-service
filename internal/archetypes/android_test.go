package archetypes

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

// fakeGradle is a gradle on PATH that records its environment and
// arguments, and leaves what an Android build leaves: unit-test reports
// and, for assembleRelease, the unsigned APK.
func fakeGradle(t *testing.T) (bin string) {
	t.Helper()
	bin = t.TempDir()
	script := "#!/bin/sh\necho \"JAVA_HOME=$JAVA_HOME GRADLE_USER_HOME=$GRADLE_USER_HOME $*\" >> " + filepath.Join(bin, "gradle.calls") + "\n" +
		"case \" $* \" in *' testDebugUnitTest '*) mkdir -p app/build/test-results/testDebugUnitTest && " +
		"echo '<testsuite/>' > app/build/test-results/testDebugUnitTest/TEST-a.xml && echo '<testsuite/>' > app/build/test-results/testDebugUnitTest/TEST-b.xml ;; esac\n" +
		"case \" $* \" in *' assembleRelease '*) mkdir -p app/build/outputs/apk/release && echo apk > app/build/outputs/apk/release/app-release-unsigned.apk ;; esac\n" +
		"exit ${FAKE_GRADLE_EXIT:-0}\n"
	if err := os.WriteFile(filepath.Join(bin, "gradle"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// qits-4186: every Gradle call runs the image's Gradle on JDK 21 with no
// daemon and the platform's init script, and passes the domain and the
// version; QA builds versionCode 1, the release the platform's.
func TestAndroidAppCallsGradleAsThePlatformDoes(t *testing.T) {
	plan, err := Plan([]byte("archetype: android-app\nartifacts:\n  - { type: apk, name: qits-x-kotlinapp, path: app/build/outputs/apk/release/app-release.apk }\n"), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if plan.MemoryProbe || slices.ContainsFunc(plan.Phases[2].Steps, func(s dsl.PlanStep) bool { return s.QitsCli }) {
		t.Fatal("android-app probes its memory or needs the qits CLI")
	}
	bin := fakeGradle(t)
	tree := t.TempDir()
	env := []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "QITS_DOMAIN=example.test", "QITS_GRADLE_INIT=/tmp/qits-step.x/gradle-init.gradle.kts",
		"GRADLE_USER_HOME=/workspace/cache/gradle"}
	deps, _ := planStep(t, plan, dsl.Dependencies, "gradle dependencies")
	if strings.Join(deps.Key, ",") != "settings.gradle.kts,app/build.gradle.kts,gradle/libs.versions.toml" || deps.LimitMB != 3000 {
		t.Errorf("gradle dependencies: key %v, limit %d", deps.Key, deps.LimitMB)
	}
	runIn(t, deps, tree, env...)
	build, _ := planStep(t, plan, dsl.Build, "build and test")
	out := runIn(t, build, tree, env...)
	for _, f := range []string{"TEST-a.xml", "TEST-b.xml"} {
		if _, err := os.Stat(filepath.Join(tree, "target/surefire-reports", f)); err != nil {
			t.Errorf("the build did not copy %s where the reports are collected: %s", f, out)
		}
	}
	publish, _ := planStep(t, plan, dsl.Publish, "assemble release")
	runIn(t, publish, tree, append(env, "QITS_VERSION=2026.1218.162526", "QITS_APK_VERSION_CODE=506425")...)
	if b, err := os.ReadFile(filepath.Join(tree, "app/build/outputs/apk/release/app-release.apk")); err != nil || string(b) != "apk\n" {
		t.Errorf("the publish left no APK at the declared path: %q %v", b, err)
	}
	calls, _ := os.ReadFile(filepath.Join(bin, "gradle.calls"))
	prefix := "JAVA_HOME=/opt/jdk-21 GRADLE_USER_HOME=/workspace/cache/gradle --no-daemon -I /tmp/qits-step.x/gradle-init.gradle.kts -Pqits.domain=example.test "
	want := []string{
		prefix + "-Pqits.versionName=qa -Pqits.versionCode=1 :app:dependencies",
		prefix + "-Pqits.versionName=qa -Pqits.versionCode=1 lintDebug testDebugUnitTest assembleDebug",
		prefix + "-Pqits.versionName=2026.1218.162526 -Pqits.versionCode=506425 assembleRelease",
	}
	if got := strings.Split(strings.TrimSpace(string(calls)), "\n"); !slices.Equal(got, want) {
		t.Errorf("gradle ran\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A failing Gradle build still copies the reports it left, and fails; a
// publish told no versionCode, or a bad one, stops before Gradle.
func TestAndroidAppFailuresSaySo(t *testing.T) {
	plan, err := Plan([]byte("archetype: android-app\n"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	bin := fakeGradle(t)
	env := append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "QITS_DOMAIN=example.test", "QITS_GRADLE_INIT=/x.kts")
	build, _ := planStep(t, plan, dsl.Build, "build and test")
	tree := t.TempDir()
	cmd := exec.Command("bash", "-c", "set -eu\n"+build.Script)
	cmd.Dir, cmd.Env = tree, append(env, "FAKE_GRADLE_EXIT=1")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("a failing Gradle build passed: %s", out)
	}
	if _, err := os.Stat(filepath.Join(tree, "target/surefire-reports/TEST-a.xml")); err != nil {
		t.Error("a failing build copied no reports")
	}
	publish, _ := planStep(t, plan, dsl.Publish, "assemble release")
	for _, code := range []string{"", "0", "12a", "-1"} {
		cmd := exec.Command("bash", "-c", "set -eu\n"+publish.Script)
		cmd.Dir, cmd.Env = t.TempDir(), append(env, "QITS_VERSION=2026.1218.162526", "QITS_APK_VERSION_CODE="+code)
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "QITS_APK_VERSION_CODE") {
			t.Errorf("versionCode %q: %v %s", code, err, out)
		}
	}
	if calls, _ := os.ReadFile(filepath.Join(bin, "gradle.calls")); strings.Contains(string(calls), "assembleRelease") {
		t.Error("a publish with no good versionCode ran Gradle")
	}
}

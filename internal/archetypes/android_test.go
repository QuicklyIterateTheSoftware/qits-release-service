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
		"case \" $* \" in *' connectedDebugAndroidTest '*) d='app/build/outputs/androidTest-results/connected/debug' && mkdir -p \"$d\" && " +
		"echo '<testsuite/>' > \"$d/TEST-Pixel(AVD) - 16-_app-.xml\" && echo '<testsuite/>' > \"$d/TEST-emulator-5554-_app-.xml\" ;; esac\n" +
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

// fakeAndroidSdk is an ANDROID_HOME whose avdmanager, emulator and adb
// record their calls in <dir>/calls. The emulator stays up until adb's emu
// kill, unless FAKE_EMULATOR_EXIT says it dies at once; adb reports the
// boot completed.
func fakeAndroidSdk(t *testing.T) (home string) {
	t.Helper()
	home = t.TempDir()
	calls := filepath.Join(home, "calls")
	tools := map[string]string{
		"cmdline-tools/latest/bin/avdmanager": "read answer\necho \"avdmanager JAVA_HOME=$JAVA_HOME ANDROID_AVD_HOME=$ANDROID_AVD_HOME answer=$answer $*\" >> " + calls + "\n",
		"emulator/emulator": "echo \"emulator ANDROID_AVD_HOME=$ANDROID_AVD_HOME $*\" >> " + calls + "\necho booting\n" +
			"[ -n \"${FAKE_EMULATOR_EXIT:-}\" ] && { echo 'panic: no system image'; exit 1; }\n" +
			"echo $$ > " + filepath.Join(home, "emulator.pid") + "\nexec sleep 60\n",
		"platform-tools/adb": "echo \"adb ANDROID_SERIAL=$ANDROID_SERIAL $*\" >> " + calls + "\n" +
			"case \"$*\" in\n" +
			"  'wait-for-device') if [ -n \"${FAKE_EMULATOR_EXIT:-}\" ]; then exec sleep 60; fi ;;\n" +
			"  'shell getprop sys.boot_completed') printf '1\\r\\n' ;;\n" +
			"  *'emu kill') kill \"$(cat " + filepath.Join(home, "emulator.pid") + ")\" ;;\n" +
			"esac\n",
	}
	for rel, body := range tools {
		path := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

// qits-4188: android-app has emulator tests only when release.yml requires
// kvm; the plan without it is the one it always had.
func TestAndroidAppEmulatorTestsOnlyWithKvm(t *testing.T) {
	without, err := Plan([]byte("archetype: android-app\n"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, ph := range without.Phases {
		for _, s := range ph.Steps {
			if s.Name == "emulator tests" {
				t.Fatalf("without requires: [kvm] the plan has %s/%s", s.Phase, s.Name)
			}
		}
	}
	with, err := Plan([]byte("archetype: android-app\nrequires: [kvm]\n"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	emu, i := planStep(t, with, dsl.Build, "emulator tests")
	if _, j := planStep(t, with, dsl.Build, "build and test"); i != j+1 {
		t.Errorf("emulator tests is build step %d, build and test %d", i, j)
	}
	if emu.MemoryMB != 6000 || emu.TimeoutSeconds != 1800 || emu.Owner != dsl.OwnerArchetype {
		t.Errorf("emulator tests = %+v", emu)
	}
	if last := with.Phases[2].Steps[len(with.Phases[2].Steps)-1]; last.Name != dsl.ReportsStep || i > len(with.Phases[2].Steps)-2 {
		t.Errorf("the reports are not collected after the emulator tests: %s last", last.Name)
	}
}

// qits-4188: the step makes the AVD on the volume, boots the emulator
// headless, runs connectedDebugAndroidTest as build and test runs Gradle,
// copies the JUnit XML where the reports are collected, and leaves no
// emulator, adb server or AVD behind; an emulator that dies fails with its
// log.
func TestAndroidAppEmulatorTestsRunTheConnectedTests(t *testing.T) {
	plan, err := Plan([]byte("archetype: android-app\nrequires: [kvm]\n"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	emu, _ := planStep(t, plan, dsl.Build, "emulator tests")
	// The test machine has no /dev/kvm: a file the build user may read and
	// write stands in.
	kvm := filepath.Join(t.TempDir(), "kvm")
	if err := os.WriteFile(kvm, nil, 0o660); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(emu.Script, "/dev/kvm") {
		t.Fatal("the step does not check /dev/kvm")
	}
	emu.Script = strings.ReplaceAll(emu.Script, "/dev/kvm", kvm)
	sdk := fakeAndroidSdk(t)
	bin := fakeGradle(t)
	root, tree, stepTmp := t.TempDir(), t.TempDir(), t.TempDir()
	env := []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "ANDROID_HOME=" + sdk, "QITS_RELEASE_ROOT=" + root, "QITS_STEP_TMP=" + stepTmp,
		"QITS_DOMAIN=example.test", "QITS_GRADLE_INIT=/tmp/qits-step.x/gradle-init.gradle.kts", "GRADLE_USER_HOME=/workspace/cache/gradle"}
	out := runIn(t, emu, tree, env...)
	for _, f := range []string{"TEST-connectedDebugAndroidTest-1.xml", "TEST-connectedDebugAndroidTest-2.xml"} {
		if _, err := os.Stat(filepath.Join(tree, "target/surefire-reports", f)); err != nil {
			t.Errorf("the step did not copy %s: %s", f, out)
		}
	}
	calls, _ := os.ReadFile(filepath.Join(sdk, "calls"))
	gradle, _ := os.ReadFile(filepath.Join(bin, "gradle.calls"))
	avd := root + "/state/emulator/run."
	for _, want := range []string{
		"avdmanager JAVA_HOME=/opt/jdk-21 ANDROID_AVD_HOME=" + avd,
		"answer=no create avd --name qits --package system-images;android-37.0;google_apis;x86_64 --force\n",
		"emulator ANDROID_AVD_HOME=" + avd,
		"-avd qits -port 5554 -memory 2048 -no-window -no-audio -no-boot-anim -no-snapshot -gpu swiftshader_indirect -accel on\n",
		"adb ANDROID_SERIAL=emulator-5554 wait-for-device\n",
		"adb ANDROID_SERIAL=emulator-5554 shell getprop sys.boot_completed\n",
		"adb ANDROID_SERIAL=emulator-5554 -s emulator-5554 emu kill\n",
		"adb ANDROID_SERIAL=emulator-5554 kill-server\n",
	} {
		if !strings.Contains(string(calls), want) {
			t.Errorf("the tools were not called with %q:\n%s", want, calls)
		}
	}
	if want := "JAVA_HOME=/opt/jdk-21 GRADLE_USER_HOME=/workspace/cache/gradle --no-daemon -I /tmp/qits-step.x/gradle-init.gradle.kts " +
		"-Pqits.domain=example.test -Pqits.versionName=qa -Pqits.versionCode=1 connectedDebugAndroidTest\n"; string(gradle) != want {
		t.Errorf("gradle ran %q, want %q", gradle, want)
	}
	if left, _ := os.ReadDir(filepath.Join(root, "state/emulator")); len(left) != 0 {
		t.Errorf("the step left %v on the volume", left)
	}
	if _, err := os.Stat(stepTmp); !os.IsNotExist(err) {
		t.Error("the step's trap no longer removes QITS_STEP_TMP, as the prologue's did")
	}

	// An emulator that dies fails the step with its log, before Gradle.
	_ = os.Remove(filepath.Join(bin, "gradle.calls"))
	cmd := exec.Command("bash", "-c", "set -eu\n"+emu.Script)
	cmd.Dir, cmd.Env = t.TempDir(), append(os.Environ(), append(env, "QITS_STEP_TMP="+t.TempDir(), "FAKE_EMULATOR_EXIT=1")...)
	b, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(b), "the emulator exited before adb saw it; the emulator's log ends:") || !strings.Contains(string(b), "panic: no system image") {
		t.Errorf("a dead emulator: %v\n%s", err, b)
	}
	if _, err := os.Stat(filepath.Join(bin, "gradle.calls")); err == nil {
		t.Error("Gradle ran without a booted emulator")
	}
}

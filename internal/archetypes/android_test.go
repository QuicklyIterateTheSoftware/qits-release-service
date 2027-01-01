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
	if plan.MemoryProbe {
		t.Fatal("android-app probes its memory")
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
		prefix + "-Pqits.versionName=qa -Pqits.versionCode=1 -Pkotlin.compiler.execution.strategy=in-process lintDebug testDebugUnitTest assembleDebug",
		prefix + "-Pqits.versionName=2026.1218.162526 -Pqits.versionCode=506425 -Pkotlin.compiler.execution.strategy=in-process assembleRelease",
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

// emulatorTools puts stand-ins for avdmanager, the emulator, adb (under
// <dir>/sdk) and Gradle (<dir>/bin) in dir. Each records its call in
// $FAKE/calls; FAKE_CASE says what goes wrong. The emulator stays up until
// adb's emu kill. In died it is gone, and reaped by the step's bash, before
// Gradle ends. In dying it answers no more when Gradle ends, but its process
// is there until adb is asked: what a kill in the tests' last moment looks
// like while the kernel still frees the emulator's memory.
func emulatorTools(t *testing.T, dir string) {
	t.Helper()
	for rel, body := range map[string]string{
		"sdk/cmdline-tools/latest/bin/avdmanager": `read answer
echo "avdmanager JAVA_HOME=$JAVA_HOME ANDROID_AVD_HOME=$ANDROID_AVD_HOME answer=$answer $*" >> "$FAKE/calls"
`,
		"sdk/emulator/emulator": `echo "emulator ANDROID_AVD_HOME=$ANDROID_AVD_HOME $*" >> "$FAKE/calls"
[ "$FAKE_CASE" != no-boot ] || { echo 'panic: no system image'; exit 1; }
echo $$ > "$FAKE/emulator.pid"
exec sleep 60
`,
		"sdk/platform-tools/adb": `echo "adb ANDROID_SERIAL=$ANDROID_SERIAL $*" >> "$FAKE/calls"
case "$*" in
  wait-for-device) [ "$FAKE_CASE" != no-boot ] && [ -s "$FAKE/emulator.pid" ] || { sleep 0.1; exit 1; } ;;
  'shell getprop sys.boot_completed') printf '1\r\n' ;;
  'shell cat /proc/meminfo') printf 'MemTotal: 2000000 kB\r\n' ;;
  'shell echo alive')
    if [ -e "$FAKE/dying" ]; then kill -9 "$(cat "$FAKE/emulator.pid")" 2>/dev/null; exit 1; fi
    kill -0 "$(cat "$FAKE/emulator.pid")" 2>/dev/null && printf 'alive\r\n' ;;
  *'emu kill') kill "$(cat "$FAKE/emulator.pid")" ;;
esac
`,
		"bin/gradle": `echo "gradle JAVA_HOME=$JAVA_HOME $*" >> "$FAKE/calls"
[ -f "$3" ] || { echo "no init script $3"; exit 9; }
case "$*" in *connectedDebugAndroidTest) ;; *) exit 0 ;; esac
out=app/build/outputs/androidTest-results/connected/debug
[ ! -e "$out" ] || { echo 'stale results were left'; exit 9; }
case "$FAKE_CASE" in
  no-tests) exit 0 ;;
  died)
    kill -9 "$(cat "$FAKE/emulator.pid")"
    while kill -0 "$(cat "$FAKE/emulator.pid")" 2>/dev/null; do sleep 0.01; done ;;
  dying) : > "$FAKE/dying" ;;
esac
mkdir -p "$out"
{
  echo '<testsuite name="x">'
  case "$FAKE_CASE" in
    empty) ;;
    skipped) echo '<testcase name="a" classname="A"><skipped/></testcase>' ;;
    failed) echo '<testcase name="a" classname="A"><failure>no</failure></testcase>' ;;
    *) printf '%s' '<testcase name="a" classname="A"/><testcase name="b" classname="A"><skipped /></testcase>' ;;
  esac
  echo '</testsuite>'
} > "$out/TEST-qits(AVD) - 17-_app-.xml"
[ "$FAKE_CASE" != failed ]
`,
	} {
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// qits-4188, qits-4376: the step builds both APKs, boots the emulator
// headless with its AVD on the volume, runs connectedDebugAndroidTest,
// copies this run's JUnit XML where the reports are collected, and leaves
// no emulator, AVD or step directory behind. It fails when no instrumented
// test ran and when the emulator died. The text is the rendered step's, run
// as the platform runs one (checkout.Measured): bash on a file.
func TestAndroidAppEmulatorTests(t *testing.T) {
	plan, err := Plan([]byte("archetype: android-app\nrequires: [kvm]\n"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	emu, _ := planStep(t, plan, dsl.Build, "emulator tests")
	tools := t.TempDir()
	emulatorTools(t, tools)
	// The test machine has no /dev/kvm: a file the build user may read and
	// write stands in.
	kvm := filepath.Join(tools, "kvm")
	if err := os.WriteFile(kvm, nil, 0o660); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(emu.Script, "/dev/kvm") {
		t.Fatal("the step does not check /dev/kvm")
	}
	for _, c := range []struct {
		name string
		exit int
		says string
	}{
		{"ok", 0, "2 instrumented test(s), 1 skipped"},
		{"no-tests", 1, "no instrumented test ran"},
		{"empty", 1, "no instrumented test ran"},
		{"skipped", 1, "no instrumented test ran"},
		{"failed", 1, "connectedDebugAndroidTest failed; the emulator's log ends:"},
		{"died", 1, "the emulator died before the tests ended; the emulator's log ends:"},
		{"dying", 1, "the emulator died before the tests ended; the emulator's log ends:"},
		{"no-boot", 1, "panic: no system image"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, fake, tmp := t.TempDir(), t.TempDir(), t.TempDir()
			tree := filepath.Join(root, "fold")
			reports := filepath.Join(tree, "target/surefire-reports")
			// An earlier run's results, which must not count, and a unit test's
			// report, which must stay.
			for _, f := range []string{"app/build/outputs/androidTest-results/connected/debug/TEST-old.xml",
				"target/surefire-reports/TEST-connectedDebugAndroidTest-7.xml", "target/surefire-reports/TEST-a.xml"} {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(tree, f)), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(tree, f), []byte("<testsuite><testcase name=\"old\"/></testsuite>\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			text := strings.NewReplacer("/dev/kvm", kvm, "/tmp/qits-", filepath.Join(tmp, "qits-")).Replace(dsl.Render(emu))
			step := filepath.Join(fake, "step")
			if err := os.WriteFile(step, []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", step)
			cmd.Dir = root
			cmd.Env = []string{"PATH=" + filepath.Join(tools, "bin") + ":" + os.Getenv("PATH"), "ANDROID_HOME=" + filepath.Join(tools, "sdk"),
				"HOME=" + filepath.Join(tmp, "home"), dsl.RootEnv + "=" + root, "QITS_WORKTREE=" + tree, "QITS_DOMAIN=example.test", "FAKE=" + fake, "FAKE_CASE=" + c.name}
			b, _ := cmd.CombinedOutput()
			out := string(b)
			if code := cmd.ProcessState.ExitCode(); code != c.exit || !strings.Contains(out, c.says) {
				t.Fatalf("exit %d, want %d and %q:\n%s", code, c.exit, c.says, out)
			}
			if left, err := os.ReadDir(filepath.Join(root, "state/emulator")); err != nil || len(left) != 0 {
				t.Errorf("the step left %v on the volume (%v)", left, err)
			}
			if left, _ := filepath.Glob(filepath.Join(tmp, "qits-step.*")); len(left) != 0 {
				t.Errorf("the step's trap no longer removes QITS_STEP_TMP, as the prologue's did: %v", left)
			}
			if pid, err := os.ReadFile(filepath.Join(fake, "emulator.pid")); err == nil &&
				exec.Command("kill", "-0", strings.TrimSpace(string(pid))).Run() == nil {
				t.Error("the step left the emulator running")
			}
			want := []string{"TEST-a.xml", "TEST-connectedDebugAndroidTest-1.xml"}
			switch c.name {
			case "no-tests":
				want = want[:1]
			case "no-boot":
				want = []string{"TEST-a.xml", "TEST-connectedDebugAndroidTest-7.xml"}
			}
			var got []string
			entries, _ := os.ReadDir(reports)
			for _, e := range entries {
				got = append(got, e.Name())
			}
			if !slices.Equal(got, want) {
				t.Errorf("the reports are %v, want %v", got, want)
			}
			calls, _ := os.ReadFile(filepath.Join(fake, "calls"))
			if c.name == "no-boot" && strings.Contains(string(calls), "connectedDebugAndroidTest") {
				t.Error("the tests ran without a booted emulator")
			}
			if c.name != "ok" {
				return
			}
			if !strings.Contains(out, "the emulator stopped\n") || !strings.Contains(out, "the guest's MemTotal: 2000000 kB\n") {
				t.Errorf("the log misses the stop or the guest's memory:\n%s", out)
			}
			// In this order: the build, the emulator, the tests, the stop.
			gradle := "/gradle-init.gradle.kts -Pqits.domain=example.test -Pqits.versionName=qa -Pqits.versionCode=1 -Pkotlin.compiler.execution.strategy=in-process "
			avd := " ANDROID_AVD_HOME=" + root + "/state/emulator/run."
			rest := string(calls)
			for _, want := range []string{
				"gradle JAVA_HOME=/opt/jdk-21 --no-daemon -I " + tmp + "/qits-step.",
				gradle + "assembleDebug assembleDebugAndroidTest\n",
				"avdmanager JAVA_HOME=/opt/jdk-21" + avd,
				" answer=no create avd --name qits --package system-images;android-37.0;google_apis;x86_64 --force\n",
				"emulator" + avd,
				" -avd qits -port 5554 -memory 2048 -lowram -no-window -no-audio -no-boot-anim -no-snapshot -gpu swiftshader_indirect -accel on\n",
				"adb ANDROID_SERIAL=emulator-5554 shell getprop sys.boot_completed\n",
				gradle + "-Dorg.gradle.jvmargs=-Xmx1g -Dfile.encoding=UTF-8 connectedDebugAndroidTest\n",
				"adb ANDROID_SERIAL=emulator-5554 shell echo alive\n",
				"adb ANDROID_SERIAL=emulator-5554 -s emulator-5554 emu kill\n",
				"adb ANDROID_SERIAL=emulator-5554 kill-server\n",
			} {
				_, after, ok := strings.Cut(rest, want)
				if !ok {
					t.Fatalf("no call %q, or not in its order:\n%s", want, calls)
				}
				rest = after
			}
		})
	}
}

// fakeKotlinAndroidGradle is a gradle on PATH that records its environment and
// arguments, and writes what a com.android.library build writes: unit-test
// reports, release AAR, generated POM, and optional CycloneDX SBOM.
func fakeKotlinAndroidGradle(t *testing.T) (bin string) {
	t.Helper()
	bin = t.TempDir()
	script := `#!/bin/sh
echo "JAVA_HOME=$JAVA_HOME GRADLE_USER_HOME=$GRADLE_USER_HOME $*" >> ` + filepath.Join(bin, "gradle.calls") + `
dir="${FAKE_LIB_DIR:-.}"
sbom=""
for arg in "$@"; do
  case "$arg" in
    -Pqits.sbom=*) sbom="${arg#-Pqits.sbom=}" ;;
  esac
done
case " $* " in
  *' testDebugUnitTest '*)
    mkdir -p "$dir/build/test-results/testDebugUnitTest"
    echo '<testsuite/>' > "$dir/build/test-results/testDebugUnitTest/TEST-a.xml"
    echo '<testsuite/>' > "$dir/build/test-results/testDebugUnitTest/TEST-b.xml"
    ;;
esac
case " $* " in
  *' assembleRelease '*)
    if [ "${FAKE_NO_AAR:-}" != "1" ]; then
      mkdir -p "$dir/build/outputs/aar"
      echo aar > "$dir/build/outputs/aar/lib-release.aar"
      if [ "${FAKE_TWO_AARS:-}" = "1" ]; then
        echo aar2 > "$dir/build/outputs/aar/other-release.aar"
      fi
    fi
    ;;
esac
case " $* " in
  *' generatePomFileForReleasePublication '*)
    if [ "${FAKE_NO_POM:-}" != "1" ]; then
      mkdir -p "$dir/build/publications/release"
      echo '<project/>' > "$dir/build/publications/release/pom-default.xml"
    fi
    ;;
esac
case " $* " in
  *' writeReleaseSbom '*)
    if [ "${FAKE_NO_SBOM:-}" != "1" ] && [ -n "$sbom" ]; then
      echo '{"bomFormat":"CycloneDX"}' > "$sbom"
    fi
    ;;
esac
exit ${FAKE_GRADLE_EXIT:-0}
`
	if err := os.WriteFile(filepath.Join(bin, "gradle"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

const kotlinAndroidLibraryRelease = "archetype: kotlin-android-library\n" +
	"artifacts:\n  - { type: maven, name: \"eu.wohlben.qits:qits-integrations-android\", path: ., sbom: .sbom/sbom.json }\n"

// qits-6157: kotlin-android-library calls Gradle with JDK 21, no daemon, and
// QITS_GRADLE_INIT, copies unit test reports, and stages .aar, .pom, and SBOM.
func TestKotlinAndroidLibraryCallsGradleAndStagesOutputs(t *testing.T) {
	plan, err := Plan([]byte(kotlinAndroidLibraryRelease), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if plan.MemoryProbe {
		t.Fatal("kotlin-android-library probes its memory")
	}
	bin := fakeKotlinAndroidGradle(t)
	tree := t.TempDir()
	realTree, _ := filepath.EvalSymlinks(tree)
	env := []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "QITS_DOMAIN=example.test",
		"QITS_GRADLE_INIT=/tmp/qits-step.x/gradle-init.gradle.kts", "GRADLE_USER_HOME=/workspace/cache/gradle"}

	deps, _ := planStep(t, plan, dsl.Dependencies, "gradle dependencies")
	if strings.Join(deps.Key, ",") != "settings.gradle.kts,**/build.gradle.kts,gradle/libs.versions.toml" || deps.LimitMB != 3000 {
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

	publish, _ := planStep(t, plan, dsl.Publish, "assemble aar")
	runIn(t, publish, tree, append(env, "QITS_VERSION=2027.101.180000")...)
	if b, err := os.ReadFile(filepath.Join(tree, "target/qits-integrations-android-2027.101.180000.aar")); err != nil || string(b) != "aar\n" {
		t.Errorf("the publish left no .aar: %q %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(tree, "target/qits-integrations-android-2027.101.180000.pom")); err != nil || string(b) != "<project/>\n" {
		t.Errorf("the publish left no .pom: %q %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(tree, ".sbom/sbom.json")); err != nil || !strings.Contains(string(b), "CycloneDX") {
		t.Errorf("the publish left no SBOM: %q %v", b, err)
	}

	calls, _ := os.ReadFile(filepath.Join(bin, "gradle.calls"))
	prefix := "JAVA_HOME=/opt/jdk-21 GRADLE_USER_HOME=/workspace/cache/gradle --no-daemon -I /tmp/qits-step.x/gradle-init.gradle.kts "
	want := []string{
		prefix + "-Pqits.version=qa dependencies",
		prefix + "-Pqits.version=qa -Pkotlin.compiler.execution.strategy=in-process lintDebug testDebugUnitTest assembleRelease",
		prefix + "-Pqits.version=2027.101.180000 -Pkotlin.compiler.execution.strategy=in-process -Pqits.sbom=" + filepath.Join(realTree, ".sbom/sbom.json") + " assembleRelease generatePomFileForReleasePublication writeReleaseSbom",
	}
	if got := strings.Split(strings.TrimSpace(string(calls)), "\n"); !slices.Equal(got, want) {
		t.Errorf("gradle ran\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// Without SBOM declared, writeReleaseSbom is not invoked.
	planNoSbom, err := Plan([]byte("archetype: kotlin-android-library\nartifacts:\n  - { type: maven, name: \"eu.wohlben.qits:qits-integrations-android\", path: lib }\n"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	bin2 := fakeKotlinAndroidGradle(t)
	tree2 := t.TempDir()
	publish2, _ := planStep(t, planNoSbom, dsl.Publish, "assemble aar")
	runIn(t, publish2, tree2, "PATH="+bin2+":"+os.Getenv("PATH"), "QITS_DOMAIN=example.test",
		"QITS_GRADLE_INIT=/tmp/qits-step.x/gradle-init.gradle.kts", "GRADLE_USER_HOME=/workspace/cache/gradle",
		"QITS_VERSION=2027.101.180000", "FAKE_LIB_DIR=lib")
	if b, err := os.ReadFile(filepath.Join(tree2, "lib/target/qits-integrations-android-2027.101.180000.aar")); err != nil || string(b) != "aar\n" {
		t.Errorf("subproject .aar missing: %q %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(tree2, "lib/target/qits-integrations-android-2027.101.180000.pom")); err != nil || string(b) != "<project/>\n" {
		t.Errorf("subproject .pom missing: %q %v", b, err)
	}
	calls2, _ := os.ReadFile(filepath.Join(bin2, "gradle.calls"))
	if strings.Contains(string(calls2), "writeReleaseSbom") || strings.Contains(string(calls2), "qits.sbom") {
		t.Errorf("without sbom:, gradle still ran SBOM task: %s", calls2)
	}
}

func TestKotlinAndroidLibraryFailuresSaySo(t *testing.T) {
	// Without artifacts, compose works and assemble aar stops naming what is missing.
	barePlan, err := Plan([]byte("archetype: kotlin-android-library\n"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	barePub, _ := planStep(t, barePlan, dsl.Publish, "assemble aar")
	cmd := exec.Command("bash", "-c", "set -eu\n"+barePub.Script)
	cmd.Env = append(os.Environ(), "QITS_GRADLE_INIT=/x.kts", "QITS_VERSION=2027.101.180000")
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "declares no maven artifact") {
		t.Fatalf("%v %s", err, out)
	}

	plan, err := Plan([]byte(kotlinAndroidLibraryRelease), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	bin := fakeKotlinAndroidGradle(t)
	baseEnv := append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "QITS_DOMAIN=example.test", "QITS_GRADLE_INIT=/x.kts")

	// Failing build still copies JUnit reports and exits non-zero.
	build, _ := planStep(t, plan, dsl.Build, "build and test")
	tree := t.TempDir()
	cmd = exec.Command("bash", "-c", "set -eu\n"+build.Script)
	cmd.Dir, cmd.Env = tree, append(baseEnv, "FAKE_GRADLE_EXIT=1")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("a failing Gradle build passed: %s", out)
	}
	if _, err := os.Stat(filepath.Join(tree, "target/surefire-reports/TEST-a.xml")); err != nil {
		t.Error("a failing build copied no reports")
	}

	publish, _ := planStep(t, plan, dsl.Publish, "assemble aar")
	for _, c := range []struct {
		name, flag, want string
	}{
		{"missing aar", "FAKE_NO_AAR=1", "no *-release.aar"},
		{"two aars", "FAKE_TWO_AARS=1", "more than one release AAR"},
		{"missing pom", "FAKE_NO_POM=1", "pom-default.xml"},
		{"missing sbom", "FAKE_NO_SBOM=1", "writeReleaseSbom left no"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cmd := exec.Command("bash", "-c", "set -eu\n"+publish.Script)
			cmd.Dir = t.TempDir()
			cmd.Env = append(baseEnv, "QITS_VERSION=2027.101.180000", c.flag)
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), c.want) {
				t.Fatalf("%v %s", err, out)
			}
		})
	}
}

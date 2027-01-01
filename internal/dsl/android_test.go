package dsl

import (
	"os/exec"
	"strings"
	"testing"
)

const androidRelease = "archetype: android-library\n" +
	"android-library: { package: ./tunnel, javapkg: eu.wohlben.qits.tunnel, androidapi: 29 }\n" +
	"artifacts:\n  - { type: maven, name: \"eu.wohlben.qits:qits-network-access-tunnel\", path: core, sbom: core/target/sbom.json }\n"

// qits-4185: release.yml's android-library: and its one maven artifact are
// read into the facts.
func TestReadReleaseAndroidLibrary(t *testing.T) {
	f, err := ReadRelease([]byte(androidRelease))
	if err != nil {
		t.Fatal(err)
	}
	want := AndroidLibrary{Package: "./tunnel", Javapkg: "eu.wohlben.qits.tunnel", AndroidAPI: 29,
		Artifact: "qits-network-access-tunnel", Dir: "core", Sbom: "core/target/sbom.json"}
	if f.AndroidLibrary == nil || *f.AndroidLibrary != want {
		t.Fatalf("%+v", f.AndroidLibrary)
	}
	if f, err := ReadRelease([]byte("archetype: android-library\n")); err != nil || f.AndroidLibrary != nil {
		t.Fatalf("%+v %v", f.AndroidLibrary, err)
	}
	f, err = ReadRelease([]byte("archetype: android-library\nandroid-library:\n  package: qits.example.test/x/tunnel\n  javapkg: x\n  androidapi: 21\n" +
		"artifacts:\n  - { type: maven, name: \"g:a\" }\n"))
	if err != nil || f.AndroidLibrary.Dir != "." || f.AndroidLibrary.Package != "qits.example.test/x/tunnel" {
		t.Fatalf("%+v %v", f.AndroidLibrary, err)
	}
}

// A value outside its pattern, a missing or unknown key, the key on
// another archetype and anything but one maven artifact are refused.
func TestReadReleaseAndroidLibraryRefusals(t *testing.T) {
	art := "artifacts:\n  - { type: maven, name: \"g:a\" }\n"
	for name, c := range map[string]struct{ yml, want string }{
		"not a mapping":     {"archetype: android-library\nandroid-library: ./tunnel\n" + art, "is a mapping"},
		"unknown key":       {"archetype: android-library\nandroid-library: { package: ./t, javapkg: a.b, androidapi: 29, target: ios }\n" + art, `unknown key "target"`},
		"missing javapkg":   {"archetype: android-library\nandroid-library: { package: ./t, androidapi: 29 }\n" + art, "names package, javapkg and androidapi"},
		"package escapes":   {"archetype: android-library\nandroid-library: { package: ../t, javapkg: a.b, androidapi: 29 }\n" + art, "no Go package"},
		"package flag":      {"archetype: android-library\nandroid-library: { package: -o, javapkg: a.b, androidapi: 29 }\n" + art, "no Go package"},
		"package quote":     {"archetype: android-library\nandroid-library: { package: \"./t'x\", javapkg: a.b, androidapi: 29 }\n" + art, "no Go package"},
		"javapkg upper":     {"archetype: android-library\nandroid-library: { package: ./t, javapkg: Eu.X, androidapi: 29 }\n" + art, "no Java package"},
		"javapkg shell":     {"archetype: android-library\nandroid-library: { package: ./t, javapkg: \"a;b\", androidapi: 29 }\n" + art, "no Java package"},
		"api low":           {"archetype: android-library\nandroid-library: { package: ./t, javapkg: a.b, androidapi: 16 }\n" + art, "outside 21 to 99"},
		"api text":          {"archetype: android-library\nandroid-library: { package: ./t, javapkg: a.b, androidapi: \"29\" }\n" + art, "whole number"},
		"other archetype":   {"archetype: go-library\nandroid-library: { package: ./t, javapkg: a.b, androidapi: 29 }\n" + art, "only the android-library archetype reads"},
		"no maven artifact": {"archetype: android-library\nandroid-library: { package: ./t, javapkg: a.b, androidapi: 29 }\n", "declares 0"},
		"two maven":         {"archetype: android-library\nandroid-library: { package: ./t, javapkg: a.b, androidapi: 29 }\n" + art + "  - { type: maven, name: \"g:b\" }\n", "declares 2"},
		"artifact path":     {"archetype: android-library\nandroid-library: { package: ./t, javapkg: a.b, androidapi: 29 }\nartifacts:\n  - { type: maven, name: \"g:a\", path: ../x }\n", "no clean path"},
		"artifact name":     {"archetype: android-library\nandroid-library: { package: ./t, javapkg: a.b, androidapi: 29 }\nartifacts:\n  - { type: maven, name: \"g\" }\n", "no groupId:artifactId"},
	} {
		if _, err := ReadRelease([]byte(c.yml)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

// The values reach every build and publish step of the plan as exported
// variables, and nothing else.
func TestAndroidLibraryReachesTheBuildAndPublishSteps(t *testing.T) {
	f, err := ReadRelease([]byte(androidRelease))
	if err != nil {
		t.Fatal(err)
	}
	arch, err := ParseArchetype("a.yml", "android-library", []byte("archetype: android-library\n"+
		"dependencies:\n  - name: d\n    key: [go.sum]\n    script: go mod download\n"+
		"build:\n  - name: b\n    memory: 100\n    script: echo \"$QITS_ANDROID_PACKAGE $QITS_ANDROID_JAVAPKG $QITS_ANDROID_API $QITS_ANDROID_ARTIFACT $QITS_ANDROID_DIR $QITS_ANDROID_SBOM\"\n"+
		"publish:\n  - name: p\n    memory: 100\n    script: echo\n"))
	if err != nil {
		t.Fatal(err)
	}
	plan, err := Compose(&arch, nil, Inputs{AndroidLibrary: f.AndroidLibrary})
	if err != nil {
		t.Fatal(err)
	}
	for _, ph := range plan.Phases {
		for _, s := range ph.Steps {
			has := strings.Contains(s.Script, "export "+AndroidPackageEnv+"=")
			if want := s.Owner == OwnerArchetype && ph.Phase.Leased(); has != want {
				t.Errorf("%s/%s carries the android-library values: %v", ph.Phase, s.Name, has)
			}
		}
	}
	b := plan.Phases[2].Steps[2]
	out, err := exec.Command("bash", "-c", "set -eu\n"+b.Script).CombinedOutput()
	if err != nil || string(out) != "./tunnel eu.wohlben.qits.tunnel 29 qits-network-access-tunnel core core/target/sbom.json\n" {
		t.Fatalf("%s/%s said %q (%v)", b.Phase, b.Name, out, err)
	}
}

// qits-4186: Gradle's user home is the volume's cache, as every other
// tool's store, so the dependencies phase fills what the build reads.
func TestGradleUserHomeIsOnTheVolume(t *testing.T) {
	script := Render(PlanStep{Phase: Build, Name: "b", Owner: OwnerArchetype, Script: "true\n"})
	if !strings.Contains(script, "export GRADLE_USER_HOME=\"${"+RootEnv+"}/cache/gradle\"\n") ||
		!strings.Contains(script, " cache/gradle ") {
		t.Fatalf("the prologue does not put GRADLE_USER_HOME on the volume:\n%s", script)
	}
}

const kotlinAndroidRelease = "archetype: kotlin-android-library\n" +
	"artifacts:\n  - { type: maven, name: \"eu.wohlben.qits:qits-integrations-android\", path: ., sbom: .sbom/sbom.json }\n"

// qits-6157: release.yml's kotlin-android-library maven artifact is read into
// the facts without needing any extra top-level block.
func TestReadReleaseKotlinAndroidLibrary(t *testing.T) {
	f, err := ReadRelease([]byte(kotlinAndroidRelease))
	if err != nil {
		t.Fatal(err)
	}
	want := KotlinAndroidLibrary{Artifact: "qits-integrations-android", Dir: ".", Sbom: ".sbom/sbom.json"}
	if f.KotlinAndroidLibrary == nil || *f.KotlinAndroidLibrary != want {
		t.Fatalf("%+v", f.KotlinAndroidLibrary)
	}
	if f, err := ReadRelease([]byte("archetype: kotlin-android-library\n")); err != nil || f.KotlinAndroidLibrary != nil {
		t.Fatalf("%+v %v", f.KotlinAndroidLibrary, err)
	}
	if f, err := ReadRelease([]byte("archetype: kotlin-android-library\nartifacts: []\n")); err != nil || f.KotlinAndroidLibrary != nil {
		t.Fatalf("%+v %v", f.KotlinAndroidLibrary, err)
	}
	f, err = ReadRelease([]byte("archetype: kotlin-android-library\nartifacts:\n  - { type: maven, name: \"g:a\", path: lib }\n"))
	if err != nil || f.KotlinAndroidLibrary == nil || f.KotlinAndroidLibrary.Artifact != "a" || f.KotlinAndroidLibrary.Dir != "lib" || f.KotlinAndroidLibrary.Sbom != "" {
		t.Fatalf("%+v %v", f.KotlinAndroidLibrary, err)
	}
}

func TestReadReleaseKotlinAndroidLibraryRefusals(t *testing.T) {
	art := "artifacts:\n  - { type: maven, name: \"g:a\" }\n"
	for name, c := range map[string]struct{ yml, want string }{
		"no maven artifact":   {"archetype: kotlin-android-library\nartifacts:\n  - { type: docker, name: qits/x }\n", "declares 0"},
		"two maven":           {"archetype: kotlin-android-library\n" + art + "  - { type: maven, name: \"g:b\" }\n", "declares 2"},
		"artifact path":       {"archetype: kotlin-android-library\nartifacts:\n  - { type: maven, name: \"g:a\", path: ../x }\n", "no clean path"},
		"artifact name":       {"archetype: kotlin-android-library\nartifacts:\n  - { type: maven, name: \"g\" }\n", "no groupId:artifactId"},
		"artifact sbom":       {"archetype: kotlin-android-library\nartifacts:\n  - { type: maven, name: \"g:a\", sbom: .sbom/sbom.xml }\n", "no JSON file"},
		"android-library key": {"archetype: kotlin-android-library\nandroid-library: { package: ./t, javapkg: a.b, androidapi: 29 }\n" + art, "only the android-library archetype reads"},
	} {
		if _, err := ReadRelease([]byte(c.yml)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

// The kotlin-android-library values reach every build and publish step of the
// plan as exported variables, and nothing else.
func TestKotlinAndroidLibraryReachesTheBuildAndPublishSteps(t *testing.T) {
	f, err := ReadRelease([]byte(kotlinAndroidRelease))
	if err != nil {
		t.Fatal(err)
	}
	arch, err := ParseArchetype("a.yml", "kotlin-android-library", []byte("archetype: kotlin-android-library\n"+
		"dependencies:\n  - name: d\n    key: [settings.gradle.kts]\n    script: gradle dependencies\n"+
		"build:\n  - name: b\n    memory: 100\n    script: echo \"$QITS_KOTLIN_ANDROID_ARTIFACT $QITS_KOTLIN_ANDROID_DIR $QITS_KOTLIN_ANDROID_SBOM\"\n"+
		"publish:\n  - name: p\n    memory: 100\n    script: echo\n"))
	if err != nil {
		t.Fatal(err)
	}
	plan, err := Compose(&arch, nil, Inputs{KotlinAndroidLibrary: f.KotlinAndroidLibrary})
	if err != nil {
		t.Fatal(err)
	}
	for _, ph := range plan.Phases {
		for _, s := range ph.Steps {
			has := strings.Contains(s.Script, "export "+KotlinAndroidArtifactEnv+"=")
			if want := s.Owner == OwnerArchetype && ph.Phase.Leased(); has != want {
				t.Errorf("%s/%s carries the kotlin-android-library values: %v", ph.Phase, s.Name, has)
			}
		}
	}
	b := plan.Phases[2].Steps[2]
	out, err := exec.Command("bash", "-c", "set -eu\n"+b.Script).CombinedOutput()
	if err != nil || string(out) != "qits-integrations-android . .sbom/sbom.json\n" {
		t.Fatalf("%s/%s said %q (%v)", b.Phase, b.Name, out, err)
	}
}

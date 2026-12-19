package dsl

import (
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The global Maven settings send the platform's repository to its address
// and every other remote repository, Central first, to the Central cache.
// Neither carries a credential: the node mirror adds its own.
func TestTheMavenSettingsMirrorEverything(t *testing.T) {
	var s struct {
		Mirrors []struct {
			ID       string `xml:"id"`
			MirrorOf string `xml:"mirrorOf"`
			URL      string `xml:"url"`
		} `xml:"mirrors>mirror"`
		Servers []struct{} `xml:"servers>server"`
	}
	if err := xml.Unmarshal([]byte(platformScript("maven-settings.xml")), &s); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, m := range s.Mirrors {
		got[m.MirrorOf] = m.URL
	}
	if len(s.Mirrors) != 2 || got["qits-maven"] != "${env.QITS_MAVEN_REPOSITORY_URL}" ||
		got["external:*,!qits-maven"] != "${env.QITS_MAVEN_CENTRAL_URL}" || len(s.Servers) != 0 {
		t.Fatalf("%+v", s)
	}
}

// The prologue takes the runner's addresses (its node mirror), else the
// platform's public names, writes the settings and hands them to Maven.
func TestTheRegistryPrologue(t *testing.T) {
	file, init := filepath.Join(t.TempDir(), "settings.xml"), filepath.Join(t.TempDir(), "init.gradle.kts")
	script := strings.ReplaceAll(strings.ReplaceAll(registryPrologue, MavenSettings, file), GradleInit, init) +
		`printf '%s|%s|%s|%s|%s|%s' "$QITS_MAVEN_REPOSITORY_URL" "$QITS_MAVEN_GOOGLE_URL" "$QITS_MAVEN_CENTRAL_URL" "$npm_config_registry" "$MAVEN_ARGS" "$QITS_GRADLE_INIT"`
	run := func(env ...string) string {
		t.Helper()
		cmd := exec.Command("sh", "-c", "set -eu\n"+script)
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "QITS_DOMAIN=example.org"}, env...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v %s", err, out)
		}
		return string(out)
	}
	node := "http://10.0.0.1:47380/artifacts/"
	if got, want := run("QITS_MAVEN_REPOSITORY_URL="+node+"registry/artifacts/maven/maven", "QITS_MAVEN_GOOGLE_URL="+node+"mirror/mirror/maven/google",
		"QITS_MAVEN_CENTRAL_URL="+node+"mirror/mirror/maven/central", "QITS_NPM_PROXY_URL="+node+"mirror/npm/npmjs/", "MAVEN_ARGS=-X"),
		node+"registry/artifacts/maven/maven|"+node+"mirror/mirror/maven/google|"+node+"mirror/mirror/maven/central|"+node+"mirror/npm/npmjs/|-gs "+file+" -X|"+init; got != want {
		t.Errorf("node mirror:\n got %s\nwant %s", got, want)
	}
	if got, want := run("QITS_MAVEN_CENTRAL_URL=", "QITS_MAVEN_GOOGLE_URL="),
		"https://registry.qits.example.org/artifacts/maven/maven|https://registry.qits.example.org/artifacts/maven/google|https://registry.qits.example.org/artifacts/maven/central|https://registry.qits.example.org/artifacts/npm/npmjs/|-gs "+file+"|"+init; got != want {
		t.Errorf("defaults:\n got %s\nwant %s", got, want)
	}
	b, err := os.ReadFile(file)
	if err != nil || string(b) != platformScript("maven-settings.xml") {
		t.Fatalf("the settings file: %v\n%s", err, b)
	}
	if b, err := os.ReadFile(init); err != nil || string(b) != platformScript("gradle-init.gradle.kts") {
		t.Fatalf("the Gradle init script: %v\n%s", err, b)
	}
}

// The Gradle init script sets the settings' plugin and dependency
// repositories to the platform's, Google Maven between its own and
// Central, with the step's Maven credential when it has one, and fails a
// project that adds its own. It reads every address from the environment.
// (That it runs is checked with gradle -I in the tools image: the module's
// tests run no JVM.)
func TestTheGradleInitScriptReadsThroughThePlatform(t *testing.T) {
	script := platformScript("gradle-init.gradle.kts")
	order := []string{`"qits-maven" to "QITS_MAVEN_REPOSITORY_URL"`, `"qits-google" to "QITS_MAVEN_GOOGLE_URL"`, `"qits-central" to "QITS_MAVEN_CENTRAL_URL"`}
	at := -1
	for _, want := range order {
		i := strings.Index(script, want)
		if i <= at {
			t.Fatalf("the repositories are not %v in that order:\n%s", order, script)
		}
		at = i
	}
	for _, want := range []string{
		`System.getenv("QITS_MAVEN_AUTH_USR")`, `System.getenv("QITS_MAVEN_AUTH_PSW")`,
		"beforeSettings {", "pluginManagement.repositories.qits()", "dependencyResolutionManagement.repositories.qits()",
		"repositoriesMode.set(RepositoriesMode.FAIL_ON_PROJECT_REPOS)", "settingsEvaluated {",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("the init script lacks %q", want)
		}
	}
	// No repository of its own and no address: everything is the lease's.
	for _, never := range []string{"gradlePluginPortal()", "google()", "mavenCentral()", "https:", "QITS_TOKEN"} {
		if strings.Contains(codeOf(script), never) {
			t.Errorf("the init script names %q in its code", never)
		}
	}
	// The prologue writes it with a quoted heredoc: its terminator must not
	// be a line of it.
	if slices.Contains(strings.Split(script, "\n"), "QITS_GRADLE_INIT_SCRIPT") {
		t.Fatal("the init script holds its heredoc's terminator")
	}
	if !slices.Contains(StepEnv, "QITS_MAVEN_GOOGLE_URL") {
		t.Fatal("a step is not given QITS_MAVEN_GOOGLE_URL")
	}
}

// codeOf is a Kotlin script without its // comments (and without the
// rest of a line after an http:// in a string, which is enough here).
func codeOf(script string) string {
	var b strings.Builder
	for _, line := range strings.Split(script, "\n") {
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}

// Every script step of every archetype gets the prologue, so no Maven
// step needs a settings file of the repository's own.
func TestEveryStepGetsTheRegistries(t *testing.T) {
	p, err := Compose(mustArchetype(t, base), nil, Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	for _, ph := range p.Phases {
		for _, s := range ph.Steps {
			if r := Render(s); s.Builtin == "" && !strings.Contains(r, "export MAVEN_ARGS=\"-gs "+MavenSettings) {
				t.Errorf("%s/%s lacks the registry prologue", s.Phase, s.Name)
			}
		}
	}
}

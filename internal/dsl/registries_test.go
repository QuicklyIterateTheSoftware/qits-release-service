package dsl

import (
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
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
	file := filepath.Join(t.TempDir(), "settings.xml")
	script := strings.ReplaceAll(registryPrologue, MavenSettings, file) +
		`printf '%s|%s|%s|%s' "$QITS_MAVEN_REPOSITORY_URL" "$QITS_MAVEN_CENTRAL_URL" "$npm_config_registry" "$MAVEN_ARGS"`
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
	if got, want := run("QITS_MAVEN_REPOSITORY_URL="+node+"registry/artifacts/maven/maven", "QITS_MAVEN_CENTRAL_URL="+node+"mirror/mirror/maven/central",
		"QITS_NPM_PROXY_URL="+node+"mirror/npm/npmjs/", "MAVEN_ARGS=-X"),
		node+"registry/artifacts/maven/maven|"+node+"mirror/mirror/maven/central|"+node+"mirror/npm/npmjs/|-gs "+file+" -X"; got != want {
		t.Errorf("node mirror:\n got %s\nwant %s", got, want)
	}
	if got, want := run("QITS_MAVEN_CENTRAL_URL="),
		"https://registry.qits.example.org/artifacts/maven/maven|https://mirror.qits.example.org/mirror/maven/central|https://mirror.qits.example.org/npm/npmjs/|-gs "+file; got != want {
		t.Errorf("defaults:\n got %s\nwant %s", got, want)
	}
	b, err := os.ReadFile(file)
	if err != nil || string(b) != platformScript("maven-settings.xml") {
		t.Fatalf("the settings file: %v\n%s", err, b)
	}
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

package dsl

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

const minimal = `archetype: x
build:
  - name: b
    memory: 100
    script: make
`

func TestParseArchetypeMinimal(t *testing.T) {
	a, err := ParseArchetype("x.yml", "x", []byte(minimal))
	if err != nil {
		t.Fatal(err)
	}
	if a.Name != "x" || len(a.Steps[Build]) != 1 || a.Steps[Build][0].MemoryMB != 100 {
		t.Fatalf("got %+v", a)
	}
}

func TestParseArchetypeFull(t *testing.T) {
	src := `archetype: x
defaults:
  image: qits/build-images/maven-base:latest
  user: builder
  timeout: 600
checkout:
  - name: c
    script: git submodule update
dependencies:
  - name: d
    key: ["**/pom.xml", "package-lock.json", "src/*/go.sum"]
    timeout: 300
    script: mvn go-offline
build:
  - name: b
    image: qits/build-images/ci-slot@sha256:` + strings.Repeat("a", 64) + `
    user: other
    memory: 4000
    buildkit: true
    check-outputs: [entity-diagram, cli-tapes]
    script: |
      make
      make test
publish:
  - name: p
    memory: 1000
    buildkit: false
    script: make publish
`
	a, err := ParseArchetype("x.yml", "x", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	b := a.Steps[Build][0]
	if a.Defaults.Image != "qits/build-images/maven-base:latest" || a.Defaults.User != "builder" || a.Defaults.TimeoutSeconds != 600 {
		t.Errorf("defaults = %+v", a.Defaults)
	}
	if !b.Buildkit || len(b.CheckOutputs) != 2 || b.User != "other" || b.Script != "make\nmake test\n" {
		t.Errorf("build step = %+v", b)
	}
	if d := a.Steps[Dependencies][0]; len(d.Key) != 3 || d.TimeoutSeconds != 300 {
		t.Errorf("dependency step = %+v", d)
	}
	if a.Steps[Publish][0].Buildkit {
		t.Error("buildkit: false parsed as true")
	}
}

func TestParseArchetypeErrors(t *testing.T) {
	cases := map[string]struct{ src, want string }{
		"not yaml":             {"build: [", "not YAML"},
		"empty":                {"", "the file is empty"},
		"not a mapping":        {"- a\n", "the file is a mapping of keys"},
		"unknown key":          {"archetype: x\nrelease-request: []\n", `unknown key "release-request"`},
		"twice":                {"archetype: x\narchetype: x\n", "a key twice in one mapping"},
		"wrong name":           {"archetype: y\n", `archetype: is "y", and the file is "x"`},
		"no name":              {"build:\n  - name: b\n    memory: 1\n    script: s\n", "archetype: is missing"},
		"empty name":           {"archetype: \"\"\n", "archetype: is a text and cannot be empty"},
		"no build":             {"archetype: x\ncheckout:\n  - name: c\n    script: s\n", "at least one build step"},
		"empty phase":          {"archetype: x\nbuild: []\n", "build: is a list of steps"},
		"step not mapping":     {"archetype: x\nbuild:\n  - make\n", "a step is a mapping"},
		"no step name":         {"archetype: x\nbuild:\n  - memory: 1\n    script: s\n", "a step needs a name"},
		"slash in name":        {"archetype: x\nbuild:\n  - name: a/b\n    memory: 1\n    script: s\n", "has a /"},
		"no script":            {"archetype: x\nbuild:\n  - name: b\n    memory: 1\n", `build step "b" needs a script`},
		"blank script":         {"archetype: x\nbuild:\n  - name: b\n    memory: 1\n    script: \"  \"\n", "script: is a text"},
		"duplicate step":       {"archetype: x\nbuild:\n  - name: b\n    memory: 1\n    script: s\n  - name: b\n    memory: 1\n    script: s\n", `two steps are named "b"`},
		"build without memory": {"archetype: x\nbuild:\n  - name: b\n    script: s\n", `build step "b" needs memory: in MB`},
		"preparer":             {"archetype: x\ndependencies:\n  - name: d\n    key: [a]\n    preparer: true\n    script: s\n", `unknown key "preparer"`},
		"memory on checkout":   {"archetype: x\ncheckout:\n  - name: c\n    memory: 10\n    script: s\n", "memory: is for dependency, build and publish steps"},
		"memory zero":          {"archetype: x\nbuild:\n  - name: b\n    memory: 0\n    script: s\n", "0 MB is out of range"},
		"memory too big":       {"archetype: x\nbuild:\n  - name: b\n    memory: 64001\n    script: s\n", "out of range"},
		"memory text":          {"archetype: x\nbuild:\n  - name: b\n    memory: 4g\n    script: s\n", `memory in MB, a whole number (4 GB is 4000), got "4g"`},
		"deps without key":     {"archetype: x\ndependencies:\n  - name: d\n    script: s\n", "needs key:"},
		"key on build":         {"archetype: x\nbuild:\n  - name: b\n    memory: 1\n    key: [a]\n    script: s\n", "key: is for dependency steps only"},
		"key on checkout":      {"archetype: x\ncheckout:\n  - name: c\n    key: [a]\n    script: s\n", "key: is for dependency steps only"},
		"key empty":            {"archetype: x\ndependencies:\n  - name: d\n    key: []\n    script: s\n", "key: is a list of lockfile globs"},
		"key not text":         {"archetype: x\ndependencies:\n  - name: d\n    key: [[a]]\n    script: s\n", "each entry is a glob"},
		"key absolute":         {"archetype: x\ndependencies:\n  - name: d\n    key: [/etc/passwd]\n    script: s\n", "is not a relative path"},
		"key climbs":           {"archetype: x\ndependencies:\n  - name: d\n    key: [../a]\n    script: s\n", "empty, . or .. segment"},
		"key half star":        {"archetype: x\ndependencies:\n  - name: d\n    key: [a**/b]\n    script: s\n", "** is a whole segment"},
		"key bad pattern":      {"archetype: x\ndependencies:\n  - name: d\n    key: [\"a[\"]\n    script: s\n", "syntax error"},
		"buildkit on checkout": {"archetype: x\ncheckout:\n  - name: c\n    buildkit: true\n    script: s\n", "buildkit: is for build and publish steps"},
		"buildkit not bool":    {"archetype: x\nbuild:\n  - name: b\n    memory: 1\n    buildkit: yes please\n    script: s\n", "buildkit: is true or false"},
		"check on publish":     {"archetype: x\nbuild:\n  - name: b\n    memory: 1\n    script: s\npublish:\n  - name: p\n    memory: 1\n    check-outputs: [cli-tapes]\n    script: s\n", "check-outputs: is for build steps only"},
		"check unknown":        {"archetype: x\nbuild:\n  - name: b\n    memory: 1\n    check-outputs: [lint]\n    script: s\n", `"lint" is not a kind`},
		"check twice":          {"archetype: x\nbuild:\n  - name: b\n    memory: 1\n    check-outputs: [cli-tapes, cli-tapes]\n    script: s\n", "names \"cli-tapes\" twice"},
		"check not list":       {"archetype: x\nbuild:\n  - name: b\n    memory: 1\n    check-outputs: cli-tapes\n    script: s\n", "check-outputs: is a list"},
		"root user":            {"archetype: x\nbuild:\n  - name: b\n    memory: 1\n    user: root\n    script: s\n", "never runs as root"},
		"uid 0":                {"archetype: x\nbuild:\n  - name: b\n    memory: 1\n    user: \"0:0\"\n    script: s\n", "never runs as root"},
		"bad user":             {"archetype: x\nbuild:\n  - name: b\n    memory: 1\n    user: \"a b\"\n    script: s\n", "is not a user name"},
		"user not text":        {"archetype: x\ndefaults:\n  user: [a]\nbuild:\n  - name: b\n    memory: 1\n    script: s\n", "user: is a text"},
		"foreign image":        {"archetype: x\nbuild:\n  - name: b\n    memory: 1\n    image: docker:28-dind\n    script: s\n", "is not an image under qits/build-images/"},
		"untagged image":       {"archetype: x\ndefaults:\n  image: qits/build-images/ci-slot\nbuild:\n  - name: b\n    memory: 1\n    script: s\n", "with a tag or digest"},
		"image not text":       {"archetype: x\ndefaults:\n  image: [a]\nbuild:\n  - name: b\n    memory: 1\n    script: s\n", "image: is a text"},
		"timeout zero":         {"archetype: x\nbuild:\n  - name: b\n    memory: 1\n    timeout: 0\n    script: s\n", "0 seconds is out of range"},
		"timeout text":         {"archetype: x\ndefaults:\n  timeout: 1h\nbuild:\n  - name: b\n    memory: 1\n    script: s\n", "timeout: is in seconds"},
		"defaults not mapping": {"archetype: x\ndefaults: [a]\n", "defaults: is a mapping"},
		"defaults unknown":     {"archetype: x\ndefaults:\n  memory: 1\n", `unknown key "memory"`},
		"before in archetype":  {"archetype: x\nbuild:\n  - name: b\n    memory: 1\n    before: c\n    script: s\n", `unknown key "before"`},
		"step unknown key":     {"archetype: x\nbuild:\n  - name: b\n    memory: 1\n    docker: true\n    script: s\n", `unknown key "docker"`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseArchetype("x.yml", "x", []byte(c.src))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want one containing %q", err, c.want)
			}
			var de *Error
			if !errors.As(err, &de) || !strings.HasPrefix(err.Error(), "x.yml") {
				t.Fatalf("err %v does not name the file", err)
			}
		})
	}
}

func TestErrorNamesTheLine(t *testing.T) {
	_, err := ParseArchetype("x.yml", "x", []byte("archetype: x\nbuild:\n  - name: b\n    memory: 4g\n    script: s\n"))
	if err == nil || !strings.HasPrefix(err.Error(), "x.yml:4: ") {
		t.Fatalf("err = %v, want it at x.yml:4", err)
	}
	if got := (&Error{Source: "f", Msg: "m"}).Error(); got != "f: m" {
		t.Fatalf("Error() = %q", got)
	}
}

func TestParseOverrides(t *testing.T) {
	src := `memory:
  build/build and test: 8000
  publish/publish image: 2000
  dependencies/extra: 3000
build:
  - name: lint
    memory: 1000
    before: build and test
    script: make lint
  - name: build and test
    script: make test
dependencies:
  - name: extra
    key: [extra.lock]
    script: fetch
`
	o, err := ParseOverrides(OverridesPath, []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if o.Memory[StepRef{Build, "build and test"}] != 8000 || o.Memory[StepRef{Publish, "publish image"}] != 2000 ||
		o.Memory[StepRef{Dependencies, "extra"}] != 3000 {
		t.Errorf("memory = %v", o.Memory)
	}
	if len(o.Steps[Build]) != 2 || o.Steps[Build][0].Before != "build and test" || o.Steps[Build][1].MemoryMB != 0 {
		t.Errorf("build steps = %+v", o.Steps[Build])
	}
}

func TestParseOverridesErrors(t *testing.T) {
	cases := map[string]struct{ src, want string }{
		"unknown key":       {"archetype: x\n", `unknown key "archetype"`},
		"memory list":       {"memory: [1]\n", "memory: is a mapping"},
		"memory bad ref":    {"memory:\n  build and test: 1\n", "does not name a step"},
		"memory bad phase":  {"memory:\n  test/x: 1\n", "does not name a step"},
		"memory empty name": {"memory:\n  build/: 1\n", "does not name a step"},
		"memory checkout":   {"memory:\n  checkout/c: 1\n", "a checkout step leases no memory"},
		"memory bad value":  {"memory:\n  build/b: lots\n", "memory in MB"},
		"memory twice":      {"memory:\n  build/b: 1\n  build/b: 2\n", "a key twice in one mapping"},
		"both anchors":      {"build:\n  - name: b\n    before: x\n    after: y\n    script: s\n", "names both before: and after:"},
		"checkout step":     {"checkout:\n  - name: c\n    script: s\n", OverridesPath + `:2: checkout step "c": the checkout phase is the platform's; a repository's own steps belong in the dependencies phase`},
		"checkout in place": {"checkout:\n  - name: checkout\n    before: x\n    key: [a]\n    script: s\n", `checkout step "checkout": the checkout phase is the platform's`},
		"checkout empty":    {"checkout: []\n", "checkout: is a list of steps; omit the key for none"},
		"bad step":          {"build:\n  - name: b\n", "needs a script"},
		"the qits CLI":      {"build:\n  - name: b\n    memory: 1\n    qits-cli: true\n    script: s\n", `unknown key "qits-cli"`}, // qits-4717
		"preparer":          {"dependencies:\n  - name: d\n    key: [a]\n    preparer: true\n    script: s\n", `unknown key "preparer"`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseOverrides(OverridesPath, []byte(c.src))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want one containing %q", err, c.want)
			}
		})
	}
	if _, err := ParseOverrides(OverridesPath, []byte("")); err == nil {
		t.Error("an empty overrides file parsed")
	}
}

func TestReadRelease(t *testing.T) {
	f, err := ReadRelease([]byte("archetype: java-service\nartifacts:\n  - { type: docker, name: qits/x, sbom: .sbom/sbom.json }\ncontracts:\n  application: x\n  provider: qits-x-service\n  golden-masters: { from: gm/ }\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f, ReleaseFacts{Archetype: "java-service", Provider: "qits-x-service", GoldenMasters: true, GoldenMastersFrom: "gm/", ArtifactTypes: []string{"docker"}}) {
		t.Errorf("facts = %+v", f)
	}
	if f, _ := ReadRelease([]byte("archetype: oci\n")); f.GoldenMasters {
		t.Error("golden masters read where none are declared")
	}
	if _, err := ReadRelease([]byte("archetype: [")); err == nil {
		t.Error("a broken release.yml was read")
	}
	former := "archetype: go-service\ncontracts:\n  provider: qits-x-goservice\n  former-providers: [%s]\n"
	if f, err := ReadRelease([]byte(fmt.Sprintf(former, "qits-x-service"))); err != nil ||
		!reflect.DeepEqual(f.FormerProviders, []string{"qits-x-service"}) {
		t.Errorf("former providers = %v, %v", f.FormerProviders, err)
	}
	for _, bad := range []string{"../x", "qits-x-goservice", "'qits x'"} {
		if _, err := ReadRelease([]byte(fmt.Sprintf(former, bad))); err == nil || !strings.Contains(err.Error(), "former-providers") {
			t.Errorf("former provider %s: %v", bad, err)
		}
	}
}

// An anchor, an alias or a merge key is refused: what the file says is
// written out.
func TestParseRefusesAnchors(t *testing.T) {
	_, err := ParseOverrides(OverridesPath, []byte("build:\n  - &b {name: build, memory: 100, script: 'true'}\n  - *b\n"))
	if err == nil || !strings.Contains(err.Error(), "anchor") {
		t.Fatal(err)
	}
}

// submodules: is no key any more (owner ruling 2026-12-09).
func TestParseOverridesRefusesSubmodules(t *testing.T) {
	if _, err := ParseOverrides(OverridesPath, []byte("submodules:\n  service/webui: qits-x-frontend\n")); err == nil ||
		!strings.Contains(err.Error(), `unknown key "submodules"`) {
		t.Fatal(err)
	}
}

func TestReadReleaseRefusesUnrunSlots(t *testing.T) {
	cases := []struct {
		name, yml string
		want      []string // slots named in the refusal; nil: no refusal
		line      int
	}{
		{"release-request", "archetype: oci\nrelease-request:\n  - script: echo\n", []string{"release-request"}, 2},
		{"release", "release:\n  - script: echo\n", []string{"release"}, 1},
		{"build", "archetype: oci\nartifacts: []\nbuild:\n  - script: echo\n", []string{"build"}, 3},
		{"two", "release-request: []\nrelease: []\n", []string{"release-request", "release"}, 1},
		{"none", "archetype: oci\nartifacts: []\n", nil, 0},
		{"nested release key", "artifacts:\n  - type: docker\n    name: x\n    release:\n      a: b\ncontracts:\n  build: x\n", nil, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, err := ReadRelease([]byte(c.yml))
			if c.want == nil {
				if err != nil || len(f.Slots) != 0 {
					t.Fatalf("facts %+v, err %v; want no refusal", f, err)
				}
				return
			}
			var de *Error
			if !errors.As(err, &de) || de.Line != c.line || !reflect.DeepEqual(f.Slots, c.want) {
				t.Fatalf("err = %v, slots = %v; want slots %v at line %d", err, f.Slots, c.want, c.line)
			}
			if !strings.Contains(err.Error(), "declares "+strings.Join(c.want, ":, ")+": ") || !strings.Contains(err.Error(), "release-steps.yml") {
				t.Errorf("message = %q", err.Error())
			}
		})
	}
}

// qits-4007: an archetype's memory-probe: and release.yml's memory: {probe:}.
func TestTheMemoryProbeIsRead(t *testing.T) {
	a, err := ParseArchetype("x.yml", "x", []byte("memory-probe: true\n"+minimal))
	if err != nil || !a.MemoryProbe {
		t.Fatalf("memory-probe: true: %+v %v", a, err)
	}
	if a, err := ParseArchetype("x.yml", "x", []byte(minimal)); err != nil || a.MemoryProbe {
		t.Fatalf("no memory-probe: is off: %+v %v", a, err)
	}
	if _, err := ParseArchetype("x.yml", "x", []byte("memory-probe: yes please\n"+minimal)); err == nil || !strings.Contains(err.Error(), "memory-probe: is true or false") {
		t.Fatalf("a memory-probe: that is no boolean: %v", err)
	}
	if f, err := ReadRelease([]byte("archetype: go-service\n")); err != nil || f.MemoryProbe != nil {
		t.Fatalf("a release.yml without memory: leaves it to the archetype: %+v %v", f, err)
	}
	for yml, want := range map[string]bool{"memory: { probe: true }\n": true, "memory:\n  probe: false\n": false} {
		if f, err := ReadRelease([]byte(yml)); err != nil || f.MemoryProbe == nil || *f.MemoryProbe != want {
			t.Fatalf("%q: %+v %v", yml, f, err)
		}
	}
	for _, bad := range []string{"memory: 4000\n", "memory: { probe: maybe }\n", "memory: { probes: true }\n", "memory: { probe: true, probe: false }\n"} {
		if _, err := ReadRelease([]byte(bad)); err == nil || !strings.Contains(err.Error(), ReleasePath) {
			t.Errorf("%q is refused, naming release.yml: %v", bad, err)
		}
	}
}

// qits-4173: release.yml's requires: is read, and a value qits-system does
// not know, one named twice, or anything but a list of names is refused,
// naming release.yml and its line.
func TestRequiresIsRead(t *testing.T) {
	if f, err := ReadRelease([]byte("archetype: go-service\n")); err != nil || f.Requires != nil {
		t.Fatalf("no requires: asks for nothing: %+v %v", f, err)
	}
	for _, yml := range []string{"requires: [kvm]\n", "requires:\n  - kvm\n"} {
		if f, err := ReadRelease([]byte(yml)); err != nil || !reflect.DeepEqual(f.Requires, []string{"kvm"}) {
			t.Fatalf("%q: %+v %v", yml, f, err)
		}
	}
	if f, err := ReadRelease([]byte("requires: []\n")); err != nil || f.Requires != nil {
		t.Fatalf("an empty list asks for nothing: %+v %v", f, err)
	}
	for yml, want := range map[string]string{
		"archetype: x\nrequires: [gpu]\n": `release.yml:2: requires: unknown capability "gpu" (known: kvm)`,
		"requires: [kvm, kvm]\n":          `duplicate capability "kvm"`,
		"requires: kvm\n":                 "requires: is a list of capabilities",
		"requires: [{kvm: true}]\n":       "requires: holds capability names",
		"requires: [true]\n":              "requires: holds capability names",
	} {
		if _, err := ReadRelease([]byte(yml)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: want %q, got %v", yml, want, err)
		}
	}
}

// qits-4188: an archetype step's requires: names the capabilities
// release.yml must require for the step to be in the plan. A bad value is
// refused naming the file and the line; a repository's own file has no
// such key.
func TestAStepRequiresIsRead(t *testing.T) {
	src := minimal + "  - name: e\n    requires: [kvm]\n    memory: 100\n    script: make e\n"
	a, err := ParseArchetype("x.yml", "x", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if got := a.Steps[Build][1].Requires; !reflect.DeepEqual(got, []string{"kvm"}) || a.Steps[Build][0].Requires != nil {
		t.Fatalf("requires: %v, %v", got, a.Steps[Build][0].Requires)
	}
	for req, want := range map[string]string{
		"[gpu]":       `x.yml:7: requires: unknown capability "gpu" (known: kvm)`,
		"[kvm, kvm]":  `x.yml:7: requires: duplicate capability "kvm"`,
		"kvm":         "x.yml:7: requires: is a non-empty list of capabilities",
		"[]":          "x.yml:7: requires: is a non-empty list of capabilities",
		"[true]":      "x.yml:7: requires: holds capability names",
		"[{kvm: on}]": "x.yml:7: requires: holds capability names",
	} {
		src := minimal + "  - name: e\n    requires: " + req + "\n    memory: 100\n    script: make e\n"
		if _, err := ParseArchetype("x.yml", "x", []byte(src)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("requires: %s: want %q, got %v", req, want, err)
		}
	}
	over := "build:\n  - name: e\n    requires: [kvm]\n    memory: 100\n    script: make e\n"
	if _, err := ParseOverrides(OverridesPath, []byte(over)); err == nil || !strings.Contains(err.Error(), `release-steps.yml:3: unknown key "requires"`) {
		t.Errorf("an override's requires: = %v", err)
	}
}

// qits-5801: a recipe's publish step says what it makes of which type, and a
// repository's step which files it writes; each key is refused in the other
// file, in another phase, and with a value that names no file of the worktree.
func TestWhatAStepMakesIsRead(t *testing.T) {
	recipe := func(phase, keys string) (Step, error) {
		src := minimal
		if phase != "build" {
			src += phase + ":\n"
		}
		a, err := ParseArchetype("x.yml", "x", []byte(src+"  - name: e\n    memory: 100\n    "+keys+"\n    script: make e\n"))
		if err != nil {
			return Step{}, err
		}
		return a.Steps[Phase(phase)][len(a.Steps[Phase(phase)])-1], nil
	}
	s, err := recipe("publish", `only-when-declared: true
    makes: [{ type: maven, file: declared, sbom: "{path}/target/sbom.json" }, { type: go, sbom: declared }]`)
	if want := []Makes{{"maven", "declared", "{path}/target/sbom.json"}, {"go", "", "declared"}}; err != nil || !s.OnlyWhenDeclared || !reflect.DeepEqual(s.Makes, want) {
		t.Fatalf("%+v %v", s, err)
	}
	if got := s.Makes[0].SbomPath(".", "x.json") + " " + s.Makes[0].SbomPath("a", "x.json") + " " + s.Makes[1].SbomPath("a", "x.json") + (Makes{File: "f"}).SbomPath("a", "x.json"); got != "target/sbom.json a/target/sbom.json x.json" {
		t.Errorf("SBOM paths %q", got)
	}
	for _, r := range []struct{ phase, keys, want string }{
		{"build", "makes: [{ type: go, sbom: declared }]", "makes: is for publish steps only"},
		{"publish", "makes: declared", "makes: is a list"},
		{"publish", "makes: []", "makes: is a list"},
		{"publish", "makes: [go]", "makes: is a list"},
		{"publish", "makes: [{ type: docker, sbom: declared }]", `"docker" is no type`},
		{"publish", "makes: [{ type: go }]", "needs type: and file: or sbom:"},
		{"publish", "makes: [{ sbom: declared }]", "needs type: and file: or sbom:"},
		{"publish", "makes: [{ type: go, sbom: ../x.json }]", "clean path"},
		{"publish", `makes: [{ type: go, sbom: "{path}/../x.json" }]`, "clean path"},
		{"publish", "makes: [{ type: go, path: x }]", `unknown key "path"`},
		{"publish", "only-when-declared: true", "needs makes:"},
		{"publish", "only-when-declared: 1", "is true or false"},
		{"publish", "writes: [x.json]", `unknown key "writes"`},
	} {
		if _, err := recipe(r.phase, r.keys); err == nil || !strings.Contains(err.Error(), r.want) {
			t.Errorf("%s: want %q, got %v", r.keys, r.want, err)
		}
	}
	own := func(phase, keys string) (Step, error) {
		o, err := ParseOverrides(OverridesPath, []byte(phase+":\n  - name: e\n    memory: 100\n    "+keys+"\n    script: make e\n"))
		if err != nil {
			return Step{}, err
		}
		return o.Steps[Phase(phase)][0], nil
	}
	if s, err := own("publish", "writes: [golib/.sbom/sbom.json, dist/x/qits-x-<version>.tgz]"); err != nil || !reflect.DeepEqual(s.Writes, []string{"golib/.sbom/sbom.json", "dist/x/qits-x-<version>.tgz"}) {
		t.Fatalf("%+v %v", s, err)
	}
	for _, r := range []struct{ phase, keys, want string }{
		{"build", "writes: [x.json]", "writes: is for publish steps only"},
		{"publish", "writes: x.json", "writes: is a list"},
		{"publish", "writes: []", "writes: is a list"},
		{"publish", "writes: [/x.json]", "no clean path"},
		{"publish", "writes: [a/../x.json]", "no clean path"},
		{"publish", "writes: [.]", "no clean path"},
		{"publish", "writes: [x-<other>.json]", "no clean path"},
		{"publish", "writes: [x.json, x.json]", "twice"},
		{"publish", "makes: [{ type: go, sbom: declared }]", `unknown key "makes"`},
		{"publish", "only-when-declared: true", `unknown key "only-when-declared"`},
	} {
		if _, err := own(r.phase, r.keys); err == nil || !strings.Contains(err.Error(), r.want) {
			t.Errorf("%s: want %q, got %v", r.keys, r.want, err)
		}
	}
}

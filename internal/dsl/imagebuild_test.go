package dsl

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

// qits-3883: a docker artifact's build: map is read with every key it
// takes; one without a build: map reads nil, and other artifacts are not
// images.
func TestReadImagesReadsTheBuildMap(t *testing.T) {
	yml := `archetype: daemon
artifacts:
  - type: docker
    name: qits/qits-system-runner
    sbom: out/sbom.json
    build:
      dockerfile: docker/Dockerfile
      target: image
      check: [check, trust]
      args: { CI_SLOT_IMAGE: "${IMAGE:qits/build-images/ci-slot}", PLAIN: "x-${VERSION}@${QITS_DOMAIN}" }
      latest: true
      sbom-target: sbom
      central: direct
      memory-mb: 6000
      timeout-seconds: 5400
  - { type: docker, name: qits/build-images/ci-slot }
  - { type: maven, name: "eu.wohlben.qits:x", sbom: x/target/sbom.json }
`
	got, err := ReadImages([]byte(yml))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "qits/qits-system-runner" || got[1].Name != "qits/build-images/ci-slot" || got[1].Build != nil {
		t.Fatalf("%+v", got)
	}
	b := got[0].Build
	if b.Dockerfile != "docker/Dockerfile" || b.Target != "image" || !slices.Equal(b.Check, []string{"check", "trust"}) || !b.Latest ||
		b.SbomTarget != "sbom" || b.Central != CentralDirect || b.MemoryMB != 6000 || b.TimeoutSeconds != 5400 || got[0].SbomDir() != "out" {
		t.Fatalf("%+v", b)
	}
	if refs := b.ImageRefs(); !slices.Equal(refs, []string{"qits/build-images/ci-slot"}) {
		t.Fatal(refs)
	}
	args := b.BuildArgs("example.org", "2026.1214.1")
	want := map[string]string{
		"CI_SLOT_IMAGE":          "registry.qits.example.org/qits/build-images/ci-slot:2026.1214.1",
		"PLAIN":                  "x-2026.1214.1@example.org",
		"QITS_MAVEN_CENTRAL_URL": "",
	}
	if !maps.Equal(args, want) {
		t.Fatalf("%v, want %v", args, want)
	}
	// ReadRelease refuses what ReadImages refuses, and reads the rest.
	if _, err := ReadRelease([]byte(yml)); err != nil {
		t.Fatal(err)
	}
}

func TestSubstituteArgs(t *testing.T) {
	for in, want := range map[string]string{
		"":                            "",
		"plain":                       "plain",
		"${VERSION}":                  "7",
		"${QITS_DOMAIN}":              "d.org",
		"${IMAGE:qits/a}":             "registry.qits.d.org/qits/a:7",
		"a${IMAGE:qits/a}b${VERSION}": "aregistry.qits.d.org/qits/a:7b7",
		"$HOME and $":                 "$HOME and $",
	} {
		if got := SubstituteArgs(in, "d.org", "7"); got != want {
			t.Errorf("%q → %q, want %q", in, got, want)
		}
	}
}

// qits-3883: a build: map that is wrong refuses release.yml, saying what
// is wrong.
func TestReadImagesRefusesAWrongBuildMap(t *testing.T) {
	art := func(build string) string {
		return "artifacts:\n  - { type: docker, name: qits/a, sbom: out/sbom.json, build: " + build + " }\n  - { type: docker, name: qits/b }\n"
	}
	for _, c := range []struct{ yml, says string }{
		{art("{ dockerfle: Dockerfile }"), `has no key "dockerfle"`},
		{art("docker/Dockerfile"), "build: is not a map"},
		{art("{ dockerfile: /etc/Dockerfile }"), "absolute path"},
		{art("{ dockerfile: ../x/Dockerfile }"), "not a clean path"},
		{art("{ dockerfile: .git/Dockerfile }"), "inside .git"},
		{art("{ dockerfile: 'a b/Dockerfile' }"), "characters"},
		{art("{ target: 'a;b' }"), "no Dockerfile stage name"},
		{art("{ check: [ok, 'x y'] }"), "no Dockerfile stage name"},
		{art("{ check: [c, c] }"), "names c twice"},
		{art("{ check: check }"), "cannot be read"},
		{art("{ args: { 1X: y } }"), "no build arg name"},
		{art("{ args: { X: '${HOME}' } }"), "${HOME}"},
		{art("{ args: { X: '${IMAGE:qits/c}' } }"), "${IMAGE:qits/c}, which is no docker artifact"},
		{art("{ args: { X: '${IMAGE:qits/a}' } }"), "names itself"},
		{art("{ central: proxy }"), "central:"},
		{art("{ central: direct, args: { QITS_MAVEN_CENTRAL_URL: x } }"), "one or the other"},
		{art("{ memory-mb: -1 }"), "memory-mb"},
		{art("{ timeout-seconds: 999999 }"), "timeout-seconds"},
		{art("{ latest: maybe }"), "cannot be read"},
		{"artifacts:\n  - { type: docker, name: qits/a, build: { sbom-target: sbom } }\n", "needs the artifact's sbom:"},
		{"artifacts:\n  - { type: docker, name: qits/a, sbom: sbom.json, build: { sbom-target: sbom } }\n", "worktree's root"},
		{"artifacts:\n  - { type: docker, name: qits/a, sbom: out/sbom.txt, build: { sbom-target: sbom } }\n", "no JSON file"},
		{"artifacts:\n  - { type: docker, name: qits/a, sbom: ../sbom.json, build: { sbom-target: sbom } }\n", "not a clean path"},
		{"artifacts:\n  - { type: docker, name: Qits/A, build: {} }\n", "not an image name"},
		{"artifacts:\n  - { type: maven, name: 'g:a', build: {} }\n", "only a docker artifact"},
		{"artifacts:\n" +
			"  - { type: docker, name: qits/a, build: { args: { X: '${IMAGE:qits/b}' } } }\n" +
			"  - { type: docker, name: qits/b, build: { args: { Y: '${IMAGE:qits/c}' } } }\n" +
			"  - { type: docker, name: qits/c, build: { args: { Z: '${IMAGE:qits/a}' } } }\n", "cycle"},
	} {
		_, err := ReadImages([]byte(c.yml))
		if err == nil || !strings.Contains(err.Error(), c.says) || !strings.HasPrefix(err.Error(), ReleasePath) {
			t.Errorf("%s: %v, want it to say %q", c.yml, err, c.says)
		}
		if _, rerr := ReadRelease([]byte(c.yml)); rerr == nil {
			t.Errorf("ReadRelease took %s", c.yml)
		}
	}
}

func TestImageCycleNamesTheCycle(t *testing.T) {
	decl := func(name string, refs ...string) ImageDecl {
		args := map[string]string{}
		for i, r := range refs {
			args[string(rune('A'+i))] = "${IMAGE:" + r + "}"
		}
		return ImageDecl{Name: name, Build: &ImageBuildDecl{Args: args}}
	}
	if c := ImageCycle([]ImageDecl{decl("a", "b"), decl("b"), decl("c", "a", "b")}); c != nil {
		t.Fatal(c)
	}
	if c := ImageCycle([]ImageDecl{decl("x"), decl("a", "b"), decl("b", "a")}); !slices.Equal(c, []string{"a", "b", "a"}) {
		t.Fatal(c)
	}
}

// qits-5243: rewrite-timestamp: false keeps the layers' file times; true, and
// a build: map without the key, read as before.
func TestReadImagesReadsRewriteTimestamp(t *testing.T) {
	for build, keep := range map[string]bool{
		"{ latest: true }":                             false,
		"{ rewrite-timestamp: true, latest: true }":    false,
		"{ rewrite-timestamp: True, latest: true }":    false,
		"{ rewrite-timestamp: false, latest: true }":   true,
		"{ latest: true, 'rewrite-timestamp': False }": true,
	} {
		got, err := ReadImages([]byte("artifacts:\n  - { type: docker, name: qits/a, build: " + build + " }\n"))
		if err != nil || len(got) != 1 || !got[0].Build.Latest || got[0].Build.KeepTimestamps != keep {
			t.Errorf("%s: %+v %v, want KeepTimestamps %v", build, got, err, keep)
		}
	}
}

// qits-5243: a rewrite-timestamp: that is no boolean, or that stands where
// nothing reads it, refuses the file, naming its line.
func TestReadImagesRefusesAWrongRewriteTimestamp(t *testing.T) {
	const docker = "artifacts:\n  - type: docker\n    name: qits/a\n    build:\n      latest: true\n"
	const notBool = ".config/qits/release.yml:6: the docker artifact qits/a: build: rewrite-timestamp: is true or false"
	for yml, says := range map[string]string{
		docker + "      rewrite-timestamp: no\n":                                               notBool,
		docker + "      rewrite-timestamp: \"false\"\n":                                        notBool,
		docker + "      rewrite-timestamp: 0\n":                                                notBool,
		docker + "      rewrite-timestamp:\n":                                                  notBool,
		docker + "      rewrite-timestamp: ~\n":                                                notBool,
		docker + "      rewrite-timestamp: [false]\n":                                          "is true or false",
		docker + "      rewrite-timestamps: false\n":                                           `:6: the docker artifact qits/a: build: has no key "rewrite-timestamps"; it takes dockerfile, `,
		docker + "    rewrite-timestamp: false\n":                                              ":6: the docker artifact qits/a declares rewrite-timestamp: itself; only the build: map of a docker artifact takes it",
		"artifacts:\n  - type: daemon\n    name: d\n    rewrite-timestamp: false\n":            ":4: the daemon artifact d declares rewrite-timestamp: itself; only",
		"artifacts:\n  - type: daemon\n    name: d\n    build: { rewrite-timestamp: false }\n": "build:, which only a docker artifact takes",
	} {
		_, err := ReadImages([]byte(yml))
		if err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: %v, want it to say %q", yml, err, says)
		}
		if _, rerr := ReadRelease([]byte(yml)); rerr == nil {
			t.Errorf("ReadRelease took %s", yml)
		}
	}
}

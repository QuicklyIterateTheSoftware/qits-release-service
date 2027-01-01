package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/publish"

	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// filesGithost answers File from a map; a path it does not hold is
// githost.ErrNotFound, and down answers every read with an error.
type filesGithost struct {
	Githost
	files map[string]string
	down  bool
}

func (g filesGithost) File(_ context.Context, _, _, p string) (string, error) {
	if g.down {
		return "", errors.New("connection refused")
	}
	c, ok := g.files[p]
	if !ok {
		return "", githost.ErrNotFound
	}
	return c, nil
}

// qits-3934: each image a release builds gets the SBOM of the Dockerfile
// its build lease builds, with the build args that build gets, named as
// release.yml (and qits-maintenance) names the image. An image whose SBOM
// cannot be made is left out, not refused; a githost that does not answer
// is an error, so the step waits rather than lose the SBOM.
func TestImageSbomsAreTheBuiltDockerfiles(t *testing.T) {
	gh := filesGithost{files: map[string]string{
		".config/qits/release.yml": "artifacts:\n" +
			"  - { type: docker, name: qits/project-agent, build: { dockerfile: docker/Dockerfile.projects, args: { DAEMON_IMAGE: '${IMAGE:qits/projects-daemon}' } } }\n" +
			"  - { type: docker, name: qits/projects-daemon }\n",
		"docker/Dockerfile":          "FROM golang:1.25 AS build\nFROM alpine:3.20\nCOPY --from=build /x /x\n",
		"docker/Dockerfile.projects": "ARG BASE=registry.qits.${QITS_DOMAIN}/qits/workspace-base:7\nFROM ${BASE}\nFROM ${DAEMON_IMAGE} AS daemon\n",
	}}
	s := &Service{Githost: gh, Platform: Platform{Domain: "example.org"}}
	const version = "2026.1214.1"
	got, err := s.imageSbomsOf(context.Background(), "repo", "sha", version,
		[]string{"qits/project-agent", "qits/projects-daemon"}, "docker", true, false)
	if err != nil || len(got) != 2 || got[0].Name != "qits/projects-daemon" || got[1].Name != "qits/project-agent" {
		t.Fatalf("%+v %v", got, err)
	}
	purls := func(doc []byte) []string {
		var d struct {
			Metadata   struct{ Component struct{ Purl string } }
			Components []struct{ Purl string }
		}
		if err := json.Unmarshal(doc, &d); err != nil {
			t.Fatal(err)
		}
		out := []string{d.Metadata.Component.Purl}
		for _, c := range d.Components {
			out = append(out, c.Purl)
		}
		return out
	}
	if p := strings.Join(purls(got[0].Sbom), " "); p != "pkg:docker/qits/projects-daemon@"+version+" pkg:docker/golang@1.25 pkg:docker/alpine@3.20" {
		t.Fatal(p)
	}
	if p := strings.Join(purls(got[1].Sbom), " "); p != "pkg:docker/qits/project-agent@"+version+
		" pkg:docker/registry.qits.example.org/qits/workspace-base@7 pkg:docker/registry.qits.example.org/qits/projects-daemon@"+version {
		t.Fatal(p)
	}
	// No Dockerfile, or one naming no upstream: no SBOM, and no error.
	gh.files = map[string]string{"Dockerfile": "FROM scratch\n"}
	s.Githost = gh
	if got, err := s.imageSbomsOf(context.Background(), "repo", "sha", version, []string{"qits/x", "qits/build-images/y"}, "", true, false); err != nil || len(got) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
	gh.down = true
	s.Githost = gh
	if _, err := s.imageSbomsOf(context.Background(), "repo", "sha", version, []string{"qits/x"}, "", true, false); !errors.Is(err, errUnreachable) {
		t.Fatalf("an unreachable githost: %v", err)
	}
}

// qits-3883: an image that exports its SBOM (sbom-target) tells the publish
// step the file's path in the release worktree, beside the Dockerfile's
// document it falls back to; the Dockerfile is the one its build: names.
func TestAnExportedImageSbomNamesItsPath(t *testing.T) {
	gh := filesGithost{files: map[string]string{
		".config/qits/release.yml": "artifacts:\n" +
			"  - { type: docker, name: qits/x, sbom: out/sbom.json, build: { dockerfile: build/x.Dockerfile, sbom-target: sbom } }\n" +
			"  - { type: docker, name: qits/y, sbom: y.json }\n",
		"build/x.Dockerfile": "FROM alpine:3.20 AS image\nFROM scratch AS sbom\n",
		"Dockerfile":         "FROM golang:1.25\n",
	}}
	s := &Service{Githost: gh, Platform: Platform{Domain: "example.org"}}
	got, err := s.imageSbomsOf(context.Background(), "repo", "sha", "2026.1214.1", []string{"qits/x", "qits/y"}, "", true, false)
	if err != nil || len(got) != 2 {
		t.Fatalf("%+v %v", got, err)
	}
	if got[0].Name != "qits/x" || got[0].Path != "out/sbom.json" || !strings.Contains(string(got[0].Sbom), "pkg:docker/alpine@3.20") {
		t.Fatalf("%+v", got[0])
	}
	if got[1].Name != "qits/y" || got[1].Path != "" || !strings.Contains(string(got[1].Sbom), "pkg:docker/golang@1.25") {
		t.Fatalf("an image with no sbom-target submits its Dockerfile's: %+v", got[1])
	}
}

// qits-3883: an image without a build: map is built plain, whatever its
// name; there is no fallback keyed on it.
func TestAnImageWithoutABuildMapIsBuiltPlain(t *testing.T) {
	s := &Service{Platform: Platform{Domain: "example.org"}}
	const v = "2026.1214.1"
	for _, name := range []string{"qits/qits-platform-access-mcp-service", "qits/qits-system-runner", "qits/qits-mirror-node",
		"qits/build-images/release-tools", "qits/build-images/ci-slot", "qits/project-agent", "qits/x"} {
		plans, why := s.imagePlans([]string{name}, nil, v, "docker", false)
		if why != "" || len(plans) != 1 {
			t.Fatalf("%s: %q", name, why)
		}
		p := plans[0]
		want := ImageBuild{Version: v, Name: name, DockerfileDir: "docker", Dockerfile: "Dockerfile", TimeoutSeconds: 3600}
		if !reflect.DeepEqual(p.ib, want) || p.latest || len(p.checks) != 0 || p.sbomTarget != "" || len(p.deps) != 0 {
			t.Errorf("%s: %+v", name, p)
		}
	}
	// A declared image orders by its ${IMAGE:…}, with no dependency guessed.
	decls := map[string]dsl.ImageDecl{"qits/project-agent": {Name: "qits/project-agent", Build: &dsl.ImageBuildDecl{
		Dockerfile: "docker/Dockerfile.projects", Latest: true, Args: map[string]string{"DAEMON_IMAGE": "${IMAGE:qits/projects-daemon}"}}}}
	plans, why := s.imagePlans([]string{"qits/project-agent", "qits/projects-daemon", "qits/other"}, decls, v, "docker", false)
	if why != "" || plans[0].ib.Name != "qits/projects-daemon" || plans[1].ib.Name != "qits/project-agent" || plans[2].ib.Name != "qits/other" || !plans[1].latest {
		t.Fatalf("%+v %q", plans, why)
	}
}

// qits-3883: the SBOM of a version released before build: maps is made
// from the spec its image was built with then, keyed on the image's name
// (legacyImageSpec); a build: map at that version still wins.
func TestAnEarlierVersionWithoutABuildMapUsesTheLegacySpec(t *testing.T) {
	s := &Service{Platform: Platform{Domain: "example.org"}}
	const v = "2026.1214.1"
	musl := map[string]string{"BUILDER_IMAGE": "registry.qits.example.org/qits/graalvmce-musl-builder:jdk-25"}
	for _, c := range []struct {
		name, dir, file, target string
		args                    map[string]string
		mb, timeout             int
		latest                  bool
	}{
		{"qits/qits-platform-access-mcp-service", "docker", "Dockerfile", "service", musl, NativeImageBuildMB, 5400, false},
		{"qits/qits-system-runner", "docker", "Dockerfile", "", musl, NativeImageBuildMB, 5400, false},
		{"qits/qits-mirror-node", "docker", "Dockerfile", "", musl, NativeImageBuildMB, 5400, false},
		{"qits/build-images/release-tools", ".", "release-tools.Dockerfile", "",
			map[string]string{"CI_SLOT_IMAGE": "registry.qits.example.org/qits/build-images/ci-slot:" + v}, 0, 3600, true},
		{"qits/build-images/ci-slot", "ci-slot", "Dockerfile", "ci-slot", nil, 0, 3600, true},
		{"qits/build-images/node-base", "node-base", "Dockerfile", "", nil, 0, 3600, true},
		{"qits/x", "docker", "Dockerfile", "", nil, 0, 3600, false},
	} {
		plans, why := s.imagePlans([]string{c.name}, nil, v, "docker", true)
		if why != "" || len(plans) != 1 {
			t.Fatalf("%s: %q", c.name, why)
		}
		p := plans[0]
		ib := p.ib
		if ib.Name != c.name || ib.DockerfileDir != c.dir || ib.Dockerfile != c.file || ib.Target != c.target || !maps.Equal(ib.BuildArgs, c.args) ||
			ib.MemoryMB != c.mb || ib.TimeoutSeconds != c.timeout || p.latest != c.latest || len(p.checks) != 0 || p.sbomTarget != "" {
			t.Errorf("%s: %+v %+v", c.name, ib, p)
		}
	}
	// qits/project-agent layered the one other image, built before it.
	plans, why := s.imagePlans([]string{"qits/project-agent", "qits/projects-daemon"}, nil, v, "docker", true)
	if why != "" || len(plans) != 2 || plans[0].ib.Name != "qits/projects-daemon" || plans[1].ib.Name != "qits/project-agent" {
		t.Fatalf("%+v %q", plans, why)
	}
	agent := plans[1].ib
	if agent.DockerfileDir != "docker" || agent.Dockerfile != "Dockerfile.projects" || agent.TimeoutSeconds != 5400 ||
		!maps.Equal(agent.BuildArgs, map[string]string{"DAEMON_IMAGE": "registry.qits.example.org/qits/projects-daemon:" + v}) {
		t.Fatalf("%+v", agent)
	}
	if _, why := s.imagePlans([]string{"qits/project-agent"}, nil, v, "docker", true); !strings.Contains(why, "declares 0 other docker artifact(s)") {
		t.Fatal(why)
	}
	// release-tools layered the ci-slot of its release, so it was built after it.
	plans, _ = s.imagePlans([]string{"qits/build-images/release-tools", "qits/build-images/ci-slot"}, nil, v, "", true)
	if plans[0].ib.Name != "qits/build-images/ci-slot" {
		t.Fatalf("%+v", plans)
	}
	// A build: map at that version is what its build read.
	decls := map[string]dsl.ImageDecl{"qits/qits-system-runner": {Name: "qits/qits-system-runner", Build: &dsl.ImageBuildDecl{Dockerfile: "docker/Dockerfile"}}}
	plans, _ = s.imagePlans([]string{"qits/qits-system-runner"}, decls, v, "docker", true)
	if plans[0].ib.TimeoutSeconds != 3600 || plans[0].ib.BuildArgs != nil {
		t.Fatalf("%+v", plans[0].ib)
	}
}

// qits-3883: images are built after the images they name, otherwise in
// their declared order; a name the release does not build, or a cycle, is
// refused with the reason.
func TestOrderImages(t *testing.T) {
	got, why := orderImages([]string{"a", "b", "c", "d"}, map[string][]string{"a": {"c"}, "b": {"a", "d"}})
	if why != "" || !slices.Equal(got, []string{"c", "a", "d", "b"}) {
		t.Fatalf("%v %q", got, why)
	}
	if _, why := orderImages([]string{"a"}, map[string][]string{"a": {"z"}}); !strings.Contains(why, "${IMAGE:z}, which this release does not build") {
		t.Fatal(why)
	}
	if _, why := orderImages([]string{"a", "b", "c"}, map[string][]string{"a": {"b"}, "b": {"a"}}); !strings.Contains(why, "the images a, b are built from each other in a cycle") {
		t.Fatal(why)
	}
}

// shaGithost answers File by commit: files[sha][path]; a sha in down
// answers every read with an error.
type shaGithost struct {
	Githost
	files map[string]map[string]string
	down  map[string]bool
	reads int
}

func (g *shaGithost) File(_ context.Context, _, sha, p string) (string, error) {
	g.reads++
	if g.down[sha] {
		return "", errors.New("connection refused")
	}
	c, ok := g.files[sha][p]
	if !ok {
		return "", githost.ErrNotFound
	}
	return c, nil
}

// qits-3949: the SBOMs of a release's images at the repository's earlier
// versions are each made from the Dockerfile at that version's commit,
// with the build args that version's build got (release-tools layers the
// ci-slot of its own version); an image whose Dockerfile is not at an
// earlier commit is left out, and a githost that stops answering ends the
// backfill with what is made, failing nothing.
func TestEarlierImageSbomsAreTheTaggedDockerfiles(t *testing.T) {
	gh := &shaGithost{files: map[string]map[string]string{
		"sha2": {
			"release-tools.Dockerfile": "ARG CI_SLOT_IMAGE\nFROM ${CI_SLOT_IMAGE}\n",
			"ci-slot/Dockerfile":       "FROM debian:13 AS ci-slot\n",
		},
		"sha1": {
			"release-tools.Dockerfile": "ARG CI_SLOT_IMAGE\nFROM golang:1.24 AS tools\nFROM ${CI_SLOT_IMAGE}\n",
		},
	}, down: map[string]bool{"sha0": true}}
	s := &Service{Githost: gh, Platform: Platform{Domain: "example.org"}}
	names := []string{"qits/build-images/release-tools", "qits/build-images/ci-slot"}
	got := s.earlierImageSbomsOf(context.Background(), "repo", []earlierRelease{
		{"2026.1214.2", "sha2"}, {"2026.1214.1", "sha1"}, {"2026.1213.9", "sha0"}, {"2026.1213.8", "sha2"},
	}, names, "")
	var made []string
	for _, e := range got {
		made = append(made, e.Name+"@"+e.Version)
	}
	want := []string{"qits/build-images/ci-slot@2026.1214.2", "qits/build-images/release-tools@2026.1214.2", "qits/build-images/release-tools@2026.1214.1"}
	if !slices.Equal(made, want) {
		t.Fatalf("made %v, want %v", made, want)
	}
	for _, c := range []struct {
		i     int
		purls []string
	}{
		{1, []string{"pkg:docker/qits/build-images/release-tools@2026.1214.2", "pkg:docker/registry.qits.example.org/qits/build-images/ci-slot@2026.1214.2"}},
		{2, []string{"pkg:docker/qits/build-images/release-tools@2026.1214.1", "pkg:docker/golang@1.24", "pkg:docker/registry.qits.example.org/qits/build-images/ci-slot@2026.1214.1"}},
	} {
		for _, p := range c.purls {
			if !strings.Contains(string(got[c.i].Sbom), `"purl":"`+p+`"`) {
				t.Errorf("%s lacks %s: %s", made[c.i], p, got[c.i].Sbom)
			}
		}
	}

	// The bound: at most publish.ImageBackfillVersions earlier versions are read.
	gh = &shaGithost{files: map[string]map[string]string{}}
	s.Githost = gh
	var many []earlierRelease
	for i := range publish.ImageBackfillVersions + 10 {
		many = append(many, earlierRelease{fmt.Sprintf("2026.1201.%d", 1000-i), "sha"})
	}
	s.earlierImageSbomsOf(context.Background(), "repo", many, []string{"qits/x"}, "")
	if gh.reads != 2*publish.ImageBackfillVersions { // release.yml and the Dockerfile per version
		t.Fatalf("%d reads, want %d", gh.reads, 2*publish.ImageBackfillVersions)
	}
}

// Every GONOSUMDB is qits.<domain>; with another module prefix (qits-4823)
// it names both, and no address moves.
func TestGoNoSumDBOfAModulePrefix(t *testing.T) {
	for prefix, want := range map[string]string{
		"":                   "qits.other.example",
		"qits.other.example": "qits.other.example",
		"qits.example.org":   "qits.example.org,qits.other.example",
	} {
		s := &Service{Platform: NewPlatform("other.example")}
		before := s.Platform.Registries()
		s.Platform.GoModulePrefix = prefix
		registries := s.Platform.Registries()
		if registries["GONOSUMDB"] != want {
			t.Errorf("prefix %q: the registries' GONOSUMDB is %q, want %q", prefix, registries["GONOSUMDB"], want)
		}
		before["GONOSUMDB"] = want
		if !maps.Equal(before, registries) {
			t.Errorf("prefix %q: %v", prefix, registries)
		}
		wantArgs := map[string]string{"QITS_DOMAIN": "other.example", "GONOSUMDB": want}
		if got := imageBuildArgs(s.Platform, nil); !maps.Equal(got, wantArgs) {
			t.Errorf("prefix %q: a release image's build args %v", prefix, got)
		}
		ib, ok := s.imageBuildOf("qits-x", store.ReleaseWorktree{Path: dsl.VolumeRoot + "/fold"},
			dsl.PlanStep{Buildkit: true, Phase: dsl.Build, Name: "build image"})
		if !ok || !maps.Equal(ib.BuildArgs, wantArgs) {
			t.Errorf("prefix %q: a fold image's build args %+v", prefix, ib)
		}
	}
}

type treeReleases struct {
	ReleaseReads
	tree []string
}

func (g treeReleases) Tree(context.Context, string, string) ([]string, error) { return g.tree, nil }

// A release's module is named after the module prefix (qits-4823).
func TestADeclaredModuleTakesTheModulePrefix(t *testing.T) {
	gh := filesGithost{files: map[string]string{dsl.ReleasePath: "artifacts:\n  - { type: go, name: qits-x-golib, path: ., sbom: .sbom/sbom.json }\n"}}
	sha, goVersion := strings.Repeat("a", 40), "v0.20261214.1"
	for prefix, want := range map[string]string{"": "qits.other.example/qits-x-golib", "qits.example.org": "qits.example.org/qits-x-golib"} {
		s := &Service{Githost: gh, Releases: treeReleases{tree: []string{"go.mod"}}, Platform: Platform{Domain: "other.example", GoModulePrefix: prefix}}
		m, blocked, _, err := s.declared(context.Background(), store.ReleaseRequest{RepoID: "r"}, store.ReleaseRelease{ReleaseSha: &sha, Version: "2026.1214.1", GoVersion: &goVersion})
		if err != nil || len(blocked) != 0 || len(m.Artifacts) != 1 || m.Artifacts[0].Module != want {
			t.Errorf("prefix %q: %+v %v %v, want %s", prefix, m.Artifacts, blocked, err, want)
		}
	}
}

// qits-5522, qits-3026: an app without build.dockerfile gets the SBOM of the
// platform's Dockerfile (ignoring any stray docker/Dockerfile on disk); one
// that declares build.dockerfile gets its own; a legacy backfill of an earlier
// version that had docker/Dockerfile gets that one's.
func TestAnAppsImageSbomIsOfTheDockerfileItWasBuiltFrom(t *testing.T) {
	const yml = "archetype: app\nartifacts:\n  - { type: docker, name: qits/x }\n"
	const ownYml = "archetype: app\nartifacts:\n  - { type: docker, name: qits/x, build: { dockerfile: docker/Dockerfile } }\n"
	for _, c := range []struct {
		name, want string
		legacy     bool
		files      map[string]string
	}{
		{"the platform's", "pkg:docker/node@24-alpine", false, map[string]string{".config/qits/release.yml": yml}},
		{"the platform's even with stray disk file", "pkg:docker/node@24-alpine", false, map[string]string{".config/qits/release.yml": yml, "docker/Dockerfile": "FROM alpine:3.20\n"}},
		{"declared own dockerfile", "pkg:docker/alpine@3.20", false, map[string]string{".config/qits/release.yml": ownYml, "docker/Dockerfile": "FROM alpine:3.20\n"}},
		{"legacy backfill with disk file", "pkg:docker/alpine@3.20", true, map[string]string{".config/qits/release.yml": yml, "docker/Dockerfile": "FROM alpine:3.20\n"}},
		{"another archetype's", "", false, map[string]string{".config/qits/release.yml": strings.Replace(yml, "app", "oci", 1)}},
	} {
		s := &Service{Githost: filesGithost{files: c.files}, Platform: Platform{Domain: "example.org"}}
		got, err := s.imageSbomsOf(context.Background(), "repo", "sha", "2026.1214.1", []string{"qits/x"}, "", true, c.legacy)
		if err != nil || (len(got) == 1) != (c.want != "") || len(got) == 1 && !strings.Contains(string(got[0].Sbom), c.want) {
			t.Errorf("%s: %s %v", c.name, got, err)
		}
	}
}

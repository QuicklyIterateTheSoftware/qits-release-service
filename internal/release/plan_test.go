package release_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/release"
)

// fakeGithost serves one fold's files, the tags and the changes since the
// newest; each fail* makes one read fail.
type fakeGithost struct {
	files                                  files
	tags                                   []string
	changes                                githost.Changes
	failTree, failFile, failTags, failDiff bool
	base                                   string
}

var errDown = errors.New("down")

func (f *fakeGithost) Tree(context.Context, string, string) ([]string, error) {
	if f.failTree {
		return nil, errDown
	}
	return f.files.paths(), nil
}

func (f *fakeGithost) File(_ context.Context, _, _, p string) (string, error) {
	if f.failFile && p == ".config/qits/release.yml" {
		return "", errDown
	}
	c, err := f.files.read(p)
	return string(c), err
}

func (f *fakeGithost) Tags(context.Context, string) ([]string, error) {
	if f.failTags {
		return nil, errDown
	}
	return f.tags, nil
}

func (f *fakeGithost) Changes(_ context.Context, _, _, base string) (githost.Changes, error) {
	f.base = base
	if f.failDiff {
		return githost.Changes{}, errDown
	}
	return f.changes, nil
}

var in = release.Input{RepoID: "r1", QualifiedID: "qrels-rr-3", FoldSha: "f", At: time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC)}

const releaseYml = `archetype: maven-library
artifacts:
  - { type: docker, name: qits/a }
  - { type: maven, name: eu.wohlben.qits:lib, path: lib, publish: if-changed }
  - { type: npm, name: "@qits/ui", path: ui, publish: if-changed }
  - { type: maven, name: eu.wohlben.qits:always }
`

// A plan names the version, its tag and Go version, the message, the
// edits with their size and digest, and which artifact would publish:
// an image always, an if-changed package only when its path changed since
// the newest release tag.
func TestPlan(t *testing.T) {
	old := "lib/Old.java"
	gh := &fakeGithost{
		files:   files{"pom.xml": `<project><artifactId>r</artifactId><version>1</version></project>`, ".config/qits/release.yml": releaseYml},
		tags:    []string{"2026.1201.10000", "2026.1130.235959", "not-a-version"},
		changes: githost.Changes{Files: []githost.FileChange{{Path: "lib/New.java", OldPath: &old}, {Path: "README.md"}}},
	}
	p, err := release.Make(context.Background(), gh, in)
	if err != nil {
		t.Fatal(err)
	}
	if p.Version != "2026.1208.150000" || p.Tag != p.Version || p.GoVersion != "v0.20261208.150000" ||
		p.Message != "release(2026.1208.150000): release request qrels-rr-3" || p.LastRelease != "2026.1201.10000" || gh.base != "refs/tags/2026.1201.10000" {
		t.Fatalf("%+v", p)
	}
	if len(p.Edits) != 1 || p.Edits[0].Path != "pom.xml" || p.Edits[0].Bytes != len(p.Content()["pom.xml"]) || len(p.Edits[0].SHA256) != 64 {
		t.Fatalf("edits %+v", p.Edits)
	}
	want := []bool{true, true, false, true}
	for i, a := range p.Artifacts {
		if a.WouldPublish != want[i] || a.Why == "" {
			t.Errorf("artifact %d: %+v", i, a)
		}
	}
	if p.Artifacts[1].Why != "2 changed file(s) under lib since 2026.1201.10000" || p.Artifacts[3].Path != "." || p.Artifacts[3].Publish != "always" {
		t.Fatalf("%+v", p.Artifacts)
	}

	// No release yet, or too many changes to list: every package publishes.
	gh.tags = nil
	if p, err = release.Make(context.Background(), gh, in); err != nil || !p.Artifacts[2].WouldPublish || p.Artifacts[2].Why != "the repository has no release yet" {
		t.Fatalf("%+v %v", p.Artifacts, err)
	}
	gh.tags, gh.changes.Truncated = []string{"2026.1201.10000"}, true
	if p, err = release.Make(context.Background(), gh, in); err != nil || !p.Artifacts[2].WouldPublish {
		t.Fatalf("%+v %v", p.Artifacts, err)
	}
	if p.Contracts {
		t.Fatal("contracts found where none are declared")
	}
	// Contracts and no artifact, as qits-bootstrap-cli declares: said, so the
	// publish phase is asked (qits-4840).
	gh.files[".config/qits/release.yml"] = "archetype: cli\ncontracts:\n  application: qits-x\n  pacts:\n    qits-y: { packages: [maven] }\n"
	if p, err = release.Make(context.Background(), gh, in); err != nil || len(p.Artifacts) != 0 || !p.Contracts {
		t.Fatalf("%+v %v", p, err)
	}
	// No release.yml: no artifact.
	delete(gh.files, ".config/qits/release.yml")
	if p, err = release.Make(context.Background(), gh, in); err != nil || len(p.Artifacts) != 0 {
		t.Fatalf("%+v %v", p.Artifacts, err)
	}
}

// A read the githost does not answer is ErrRead; a release.yml that is no
// YAML refuses like a manifest.
func TestPlanFailures(t *testing.T) {
	base := func() *fakeGithost {
		return &fakeGithost{files: files{"package.json": `{"version":"0"}`, ".config/qits/release.yml": releaseYml}, tags: []string{"2026.1201.1"}}
	}
	for name, f := range map[string]func(*fakeGithost){
		"tree":        func(g *fakeGithost) { g.failTree = true },
		"release.yml": func(g *fakeGithost) { g.failFile = true },
		"tags":        func(g *fakeGithost) { g.failTags = true },
		"changes":     func(g *fakeGithost) { g.failDiff = true },
	} {
		g := base()
		f(g)
		if _, err := release.Make(context.Background(), g, in); !errors.Is(err, release.ErrRead) {
			t.Errorf("%s: %v", name, err)
		}
	}
	g := base()
	g.files[".config/qits/release.yml"] = "artifacts: [\n"
	if _, err := release.Make(context.Background(), g, in); !errors.Is(err, release.ErrManifest) {
		t.Errorf("bad yaml: %v", err)
	}
	g = base()
	g.files["package.json"] = `{}`
	if _, err := release.Make(context.Background(), g, in); !errors.Is(err, release.ErrManifest) {
		t.Errorf("bad manifest: %v", err)
	}
	g = base()
	delete(g.files, "package.json")
	g.files["pom.xml"] = "<project><artifactId>a</artifactId><version>1</version></project>"
	gh := &unreadable{g}
	if _, err := release.Make(context.Background(), gh, in); !errors.Is(err, release.ErrRead) {
		t.Errorf("unreadable pom: %v", err)
	}
}

// unreadable answers the tree and fails every file read.
type unreadable struct{ *fakeGithost }

func (unreadable) File(context.Context, string, string, string) (string, error) { return "", errDown }

// A daemon sbom: the export can write plans; one it cannot write is
// refused at plan time, before a tag is cut, naming the repository and
// the path (qits-3879).
func TestPlanDaemonSbom(t *testing.T) {
	daemon := func(sbom string) *fakeGithost {
		return &fakeGithost{files: files{"package.json": `{"version":"0"}`,
			".config/qits/release.yml": "artifacts:\n  - { type: daemon, name: qits-workspace-daemon, sbom: \"" + sbom + "\" }\n"}}
	}
	named := in
	named.RepoName = "qits-workspace-daemon"
	for _, sbom := range []string{".sbom/sbom.json", "out/sbom.json"} {
		if _, err := release.Make(context.Background(), daemon(sbom), named); err != nil {
			t.Errorf("%s: %v", sbom, err)
		}
	}
	for _, sbom := range []string{"/tmp/sbom.json", "../sbom.json", ".sbom/bom.json"} {
		_, err := release.Make(context.Background(), daemon(sbom), named)
		if !errors.Is(err, release.ErrManifest) || !strings.Contains(err.Error(), "repository qits-workspace-daemon") || !strings.Contains(err.Error(), sbom) {
			t.Errorf("%s: %v", sbom, err)
		}
	}
	if _, err := release.Make(context.Background(), daemon("/tmp/sbom.json"), in); err == nil || !strings.Contains(err.Error(), "repository r1") {
		t.Errorf("no name: %v", err)
	}
}

package checkout

import (
	"errors"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/archetypes"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
)

// stagingOf is the check of a repository with files, as a release service with
// image builds makes it.
func stagingOf(files map[string]string) (string, error) {
	var over []byte
	if o, ok := files[dsl.OverridesPath]; ok {
		over = []byte(o)
	}
	release := []byte(files[dsl.ReleasePath])
	plan, err := archetypes.Plan(release, over, false)
	if err != nil {
		return "", err
	}
	if ok, _ := dsl.AppImageProvided(release); ok {
		plan = dsl.WithAppImage(plan)
	}
	var tree []string
	for p := range files {
		tree = append(tree, p)
	}
	s := &Service{Builds: NoImageBuilds{}}
	return stagingProblem(plan, s.runsAtRelease, release, tree, "qits-x", "qits.example.org", func(p string) ([]byte, error) {
		if c, ok := files[p]; ok {
			return []byte(c), nil
		}
		return nil, nil
	})
}

// qits-5801: each file a release stages is in the tree or made by a step that
// runs; what is missing is named with its artifact, the reason and what to add.
func TestAReleasesFilesAreThereOrMade(t *testing.T) {
	const (
		goArtifact = "  - { type: go, name: x-golib, path: golib, sbom: golib/.sbom/sbom.json }\n"
		goMod      = "module qits.example.org/x-golib\n"
		image      = "  - { type: docker, name: qits/x, sbom: .sbom/sbom.json }\n"
		npm        = "  - { type: npm, name: \"@qits/x\", path: dist/x, sbom: sbom.json }\n"
		tarball    = "dist/x/qits-x-<version>.tgz"
		maven      = "  - { type: maven, name: \"eu.x:lib\", path: lib, sbom: lib/target/sbom.json }\n"
		android    = "android-library: { package: ./mobile, javapkg: eu.x, androidapi: 26 }\n"
		build      = "build:\n  - name: b\n    memory: 100\n    script: make\n"
		noStep     = "the release would get its version and then fail at \"stage artifacts\". "
	)
	own := func(name, keys string) string {
		return "publish:\n  - name: " + name + "\n    memory: 100\n    " + keys + "\n    script: make\n"
	}
	for name, c := range map[string]struct {
		release, steps string
		files          map[string]string
		want           []string // none: the release has every file
	}{
		"nothing declared":                    {release: "archetype: go-service\n"},
		"only an image":                       {release: "archetype: go-service\nartifacts:\n" + image},
		"go of a service":                     {release: "archetype: go-service\nartifacts:\n" + image + goArtifact, files: map[string]string{"golib/go.mod": goMod}},
		"go of a library":                     {release: "archetype: go-library\nartifacts:\n" + goArtifact, files: map[string]string{"golib/go.mod": goMod}},
		"go beside an own step":               {release: "archetype: go-service\nartifacts:\n" + goArtifact, steps: own("SBOM of the Go module", "timeout: 60"), files: map[string]string{"golib/go.mod": goMod}},
		"maven of a library":                  {release: "archetype: maven-library\nartifacts:\n" + maven},
		"maven of a java service":             {release: "archetype: java-service\nartifacts:\n" + maven},
		"maven of a daemon":                   {release: "archetype: daemon\nartifacts:\n" + maven},
		"maven of an oci":                     {release: "archetype: oci\nartifacts:\n" + maven},
		"an .aar":                             {release: "archetype: android-library\n" + android + "artifacts:\n  - { type: maven, name: \"eu.x:lib\", path: ., sbom: any/sbom.json }\n"},
		"a kotlin android .aar":               {release: "archetype: kotlin-android-library\nartifacts:\n  - { type: maven, name: \"eu.x:lib\", path: ., sbom: .sbom/sbom.json }\n"},
		"an apk":                              {release: "archetype: android-app\nartifacts:\n  - { type: apk, name: x, path: app/x.apk }\n"},
		"npm and its storybook":               {release: "archetype: npm-library\nartifacts:\n" + npm + "  - { type: docs, name: \"@storybook/x\" }\n"},
		"a daemon":                            {release: "archetype: daemon\nartifacts:\n  - { type: daemon, name: x, sbom: other/sbom.json }\n"},
		"daemons side by side":                {release: "archetype: go-service\nartifacts:\n  - { type: daemon, name: x-amd64, path: out/amd64 }\n  - { type: daemon, name: x-arm64, path: out/arm64 }\n"},
		"an own step that writes a directory": {release: "archetype: go-service\nartifacts:\n" + npm, steps: own("pack", "writes: [dist, sbom.json]")},
		"source maps":                         {release: "archetype: oci\nartifacts:\n  - { type: docs, name: \"@sourcemaps/x\" }\n"},
		"source maps of an app":               {release: "archetype: app\nartifacts:\n  - { type: docker, name: qits/x }\n  - { type: docs, name: \"@sourcemaps/x\" }\n"},
		"docs in the tree": {release: "archetype: go-service\nartifacts:\n  - { type: docs, name: \"@apidocs/x\" }\n  - { type: docs, name: \"@guides/x\", path: docs/g }\n",
			files: map[string]string{"docs/openapi.yml": "x", "docs/g/a/b.md": "x"}},
		"an SBOM in the tree":           {release: "archetype: oci\nartifacts:\n" + goArtifact, files: map[string]string{"golib/go.mod": goMod, "golib/.sbom/sbom.json": "{}"}},
		"routes held as references":     {release: "archetype: app\ncontracts:\n  application: qits-x\n  routes: { from: golden-masters/routes }\n", files: map[string]string{".baselines/golden-masters/routes/a.html.ref": "x"}},
		"docs in a submodule":           {release: "archetype: go-service\nartifacts:\n  - { type: docs, name: \"@guides/x\", path: ui/docs }\n", files: map[string]string{".gitmodules": "[submodule \"ui\"]\n\tpath = ui\n\turl = ../ui.git\n"}},
		"an own step that says it":      {release: "archetype: go-service\nartifacts:\n" + npm, steps: own("pack", "writes: ["+tarball+", sbom.json]")},
		"an own step below a directory": {release: "artifacts:\n  - { type: docs, name: \"@guides/x\", path: site }\n", steps: build + own("site", "writes: [site/index.html]")},

		"no step for the type": {release: "archetype: go-service\nartifacts:\n" + npm,
			want: []string{"release.yml's npm artifact @qits/x needs " + tarball + ", and no step of the release makes that file: " + noStep +
				"The go-service recipe has no step for npm artifacts. Write it in a publish step of .config/qits/release-steps.yml and say so there: writes: [" + tarball + "].",
				" Missing too: sbom.json of the npm artifact @qits/x."}},
		"no recipe": {release: "artifacts:\n" + goArtifact, steps: build, files: map[string]string{"golib/go.mod": goMod}, want: []string{"release.yml names no archetype:"}},
		"a replaced step": {release: "archetype: go-library\nartifacts:\n" + goArtifact, steps: own("publish modules", "timeout: 60"), files: map[string]string{"golib/go.mod": goMod},
			want: []string{"release.yml's go artifact x-golib declares sbom: golib/.sbom/sbom.json, and no step of the release writes that file: " + noStep +
				"The step \"publish modules\" of .config/qits/release-steps.yml replaces the recipe's step of that name, which writes it. " +
				"Write it in a publish step of .config/qits/release-steps.yml and say so there: writes: [golib/.sbom/sbom.json]."}},
		"a replaced kotlin android aar": {release: "archetype: kotlin-android-library\nartifacts:\n  - { type: maven, name: \"eu.x:lib\", path: ., sbom: .sbom/sbom.json }\n",
			steps: own("assemble aar", "timeout: 60"),
			want:  []string{"needs target/lib-<version>.aar", "Missing too: target/lib-<version>.pom of the maven artifact eu.x:lib, .sbom/sbom.json of the maven artifact eu.x:lib."}},
		"a buildkit step": {release: "archetype: oci\nartifacts:\n" + goArtifact, steps: own("mine", "buildkit: true\n    writes: [golib/.sbom/sbom.json]"), files: map[string]string{"golib/go.mod": goMod},
			want: []string{"The step \"mine\" writes it, but it has buildkit: true, and a release does not run such a step"}},
		"an SBOM elsewhere": {release: "archetype: maven-library\nartifacts:\n  - { type: maven, name: \"eu.x:lib\", path: lib, sbom: lib/sbom.json }\n",
			want: []string{"declares sbom: lib/sbom.json", "The step \"publish jars\" writes lib/target/sbom.json instead."}},
		"a daemon elsewhere": {release: "archetype: daemon\nartifacts:\n  - { type: daemon, name: x, path: sub, sbom: sub/out/sbom.json }\n",
			want: []string{"needs sub/out,", "The step \"export daemon\" writes out instead."}},
		"docs that are not there": {release: "archetype: go-service\nartifacts:\n  - { type: docs, name: \"@guides/x\", path: docs/g }\n",
			want: []string{"release.yml's docs artifact @guides/x needs docs/g,", "no step for docs artifacts"}},
		"a go.mod of another name": {release: "archetype: go-library\nartifacts:\n" + goArtifact, files: map[string]string{"golib/go.mod": "module example.org/other\n"},
			want: []string{"x-golib is published as qits.example.org/x-golib, and golib/go.mod names the module \"example.org/other\""}},
		"no go.mod":       {release: "archetype: go-library\nartifacts:\n" + goArtifact, want: []string{"The release would get its version and then fail: ", "holds no go.mod"}},
		"an unknown type": {release: "archetype: go-library\nartifacts:\n  - { type: gem, name: x }\n", want: []string{"release.yml's gem artifact x: qits-release does not publish"}},
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string]string{dsl.ReleasePath: c.release}
			if c.steps != "" {
				files[dsl.OverridesPath] = c.steps
			}
			for p, content := range c.files {
				files[p] = content
			}
			got, err := stagingOf(files)
			if err != nil || (got == "") != (c.want == nil) {
				t.Fatalf("%q %v", got, err)
			}
			for _, w := range c.want {
				if !strings.Contains(got, w) {
					t.Errorf("want %q in\n%s", w, got)
				}
			}
			if clip(got) != got {
				t.Errorf("the detail is cut off: %d bytes", len(got))
			}
		})
	}
}

// A go.mod that cannot be read is no verdict.
func TestAReleasesFilesThatCannotBeReadAreNoVerdict(t *testing.T) {
	release := []byte("archetype: go-library\nartifacts:\n  - { type: go, name: x, path: ., sbom: s.json }\n")
	plan, err := archetypes.Plan(release, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	down := errors.New("down")
	if got, err := stagingProblem(plan, (&Service{}).runsAtRelease, release, []string{"go.mod"}, "x", "qits.example.org",
		func(string) ([]byte, error) { return nil, down }); got != "" || !errors.Is(err, down) {
		t.Fatalf("%q %v", got, err)
	}
}

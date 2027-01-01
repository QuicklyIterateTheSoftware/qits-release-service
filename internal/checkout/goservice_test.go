package checkout_test

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// qits-3026: a go-service repository without docker/Dockerfile builds its QA
// image via OwnBuildScript from the embedded GoServiceDockerfile written into
// $run/dockerfile (leaving the worktree untouched and preserving .dockerignore)
// with the declared runtime-packages, runtime-dirs, and version-var build args.
func TestGoServiceEmbeddedDockerfileRunsThroughOwnBuildScript(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	dir := fakeBuilder(t, tgt, false, 0)
	// Wrap fake buildctl to also capture the decoded Dockerfile passed via --local dockerfile=...,
	// and shim fetch-deployed-pacts so the go-service fold does not dial example.org.
	for _, kv := range tgt.Env {
		if strings.HasPrefix(kv, "PATH=") {
			bin := strings.SplitN(strings.TrimPrefix(kv, "PATH="), ":", 2)[0]
			orig, err := os.ReadFile(filepath.Join(bin, "buildctl"))
			if err != nil {
				t.Fatal(err)
			}
			capture := `for a in "$@"; do case "$a" in dockerfile=*) cp "${a#dockerfile=}/Dockerfile" "$FAKE_BUILDS/dockerfile.$$" ;; esac; done` + "\n"
			updated := strings.Replace(string(orig), "printf '%s\\n' \"$@\" > \"$FAKE_BUILDS/args.$id\"\n",
				"printf '%s\\n' \"$@\" > \"$FAKE_BUILDS/args.$id\"\n"+capture, 1)
			if err := os.WriteFile(filepath.Join(bin, "buildctl"), []byte(updated), 0o755); err != nil {
				t.Fatal(err)
			}
			shim := "#!/bin/sh\nif [ \"$1\" = fetch-deployed-pacts ]; then\n  for p in $QITS_DEPLOYED_PACTS_PROVIDERS; do mkdir -p \"$QITS_DEPLOYED_PACTS_OUT/$p\"; done\n  exit 0\nfi\nexec " + filepath.Join(binDir(t), "qits-release-service") + " \"$@\"\n"
			if err := os.WriteFile(filepath.Join(bin, "qits-release-service"), []byte(shim), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	f.repo.Commit("main", ".config/qits/release.yml", `archetype: go-service
artifacts:
  - type: docker
    name: qits/qits-githost
    sbom: .sbom/sbom.json
    build:
      runtime-packages: [git-core]
      runtime-dirs: [/data:0770]
      version-var: qits.wohlben.eu/qits-githost-goservice/internal/buildinfo.Version
`)
	f.repo.Commit("main", ".config/qits/release-steps.yml", `dependencies:
  - name: frontend packages
    key: ["package-lock.json"]
    script: "true"
  - name: go modules
    key: ["go.mod"]
    script: "true"
build:
  - name: build webui
    script: "true"
  - name: build and test
    script: "true"
`)
	f.repo.Commit("main", ".dockerignore", ".git\n*.log\n")
	f.repo.Commit("main", "go.mod", "module qits.example.org/qits-githost-goservice\n\ngo 1.27\n")
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))

	argsList := builds(t, dir, "args")
	if len(argsList) != 1 {
		t.Fatalf("got %d buildctl runs, want 1", len(argsList))
	}
	args := argsList[0]
	for _, want := range []string{
		"context=.",
		"qits-buildkit.",
		"/dockerfile",
		"filename=Dockerfile",
		"build-arg:QITS_RUNTIME_PACKAGES=git-core",
		"build-arg:QITS_RUNTIME_DIRS=/data:0770",
		"build-arg:QITS_VERSION_VAR=qits.wohlben.eu/qits-githost-goservice/internal/buildinfo.Version",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("buildctl args lack %q:\n%s", want, args)
		}
	}
	dfs := builds(t, dir, "dockerfile")
	if len(dfs) != 1 || dfs[0] != string(dsl.GoServiceDockerfile) {
		t.Fatalf("decoded Dockerfile did not match dsl.GoServiceDockerfile (got %d files)", len(dfs))
	}
	// Worktree must have no Dockerfile written into it, and root .dockerignore stays intact.
	vol := tgt.Volume(f.view(r.ID).Volume.WorkKey)
	for _, p := range []string{"Dockerfile", "docker/Dockerfile"} {
		if _, err := os.Stat(filepath.Join(vol, "fold", p)); !os.IsNotExist(err) {
			t.Errorf("worktree should not have %s (err=%v)", p, err)
		}
	}
	if di, err := os.ReadFile(filepath.Join(vol, "fold", ".dockerignore")); err != nil || string(di) != ".git\n*.log\n" {
		t.Errorf(".dockerignore = %q %v", di, err)
	}
}

// qits-3026: Publish always wires dsl.GoServiceDockerfile and resolved build
// args (including automatic QITS_VERSION when version-var is set) for
// go-service repositories without build.dockerfile — ignoring any stray
// docker/Dockerfile on disk — and respects explicit build.dockerfile.
func TestGoServicePublishImageSelection(t *testing.T) {
	for name, c := range map[string]struct {
		yml       string
		withDisk  bool
		wantEmbed bool
		wantDir   string
		wantFile  string
		wantArgs  map[string]string
	}{
		"migrated without options": {
			yml:       "archetype: go-service\nartifacts:\n  - { type: docker, name: qits/x, sbom: .sbom/sbom.json }\n",
			withDisk:  false,
			wantEmbed: true,
			wantFile:  "Dockerfile",
		},
		"migrated with options and version-var": {
			yml: `archetype: go-service
artifacts:
  - type: docker
    name: qits/x
    sbom: .sbom/sbom.json
    build:
      runtime-packages: [git-core]
      runtime-dirs: [/data:0770]
      version-var: main.Version
`,
			withDisk:  true, // stray disk file is ignored when build.dockerfile is unset
			wantEmbed: true,
			wantFile:  "Dockerfile",
			wantArgs: map[string]string{
				dsl.GoServiceRuntimePackagesArg: "git-core",
				dsl.GoServiceRuntimeDirsArg:     "/data:0770",
				dsl.GoServiceVersionVarArg:      "main.Version",
				dsl.GoServiceVersionArg:         relVersion,
			},
		},
		"stray disk Dockerfile ignored without build.dockerfile": {
			yml:       "archetype: go-service\nartifacts:\n  - { type: docker, name: qits/x, sbom: .sbom/sbom.json }\n",
			withDisk:  true,
			wantEmbed: true,
			wantDir:   "",
			wantFile:  "Dockerfile",
		},
		"custom build.dockerfile": {
			yml:       "archetype: go-service\nartifacts:\n  - { type: docker, name: qits/x, sbom: .sbom/sbom.json, build: { dockerfile: docker/Dockerfile.custom } }\n",
			withDisk:  true,
			wantEmbed: false,
			wantDir:   "docker",
			wantFile:  "Dockerfile.custom",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.s.Releases = tagReads{gitGithost: f.gh}
			r := f.open(requests.Pending)
			f.repo.Commit(r.FoldBranch, ".config/qits/release.yml", c.yml)
			files := map[string]string{"go.mod": "module qits.example.org/x\n\ngo 1.27\n"}
			if c.withDisk {
				files["docker/Dockerfile"] = "FROM scratch\n"
			}
			sha := f.fold(r, requests.Released, files)
			rel := f.released(r, sha, true)
			b := &routedImages{}
			f.s.Builds = b
			out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
			if err != nil || out.State != requests.PhasePassed || len(b.builds) != 1 {
				t.Fatalf("out=%+v err=%v builds=%+v", out, err, b.builds)
			}
			ib := b.builds[0]
			if gotEmbed := string(ib.DockerfileContent) == string(dsl.GoServiceDockerfile); gotEmbed != c.wantEmbed {
				t.Errorf("embedded = %v, want %v", gotEmbed, c.wantEmbed)
			}
			if ib.DockerfileDir != c.wantDir || ib.Dockerfile != c.wantFile {
				t.Errorf("dir=%q file=%q, want %q %q", ib.DockerfileDir, ib.Dockerfile, c.wantDir, c.wantFile)
			}
			if !maps.Equal(ib.BuildArgs, c.wantArgs) {
				t.Errorf("args = %v, want %v", ib.BuildArgs, c.wantArgs)
			}
		})
	}
}

// qits-3026: a go-service repository without build.dockerfile ignores a stray
// docker/Dockerfile on disk and always builds with dsl.GoServiceDockerfile
// (matching TestAnAppWithoutBuildDockerfileIgnoresDiskDockerfile).
func TestAGoServiceWithoutBuildDockerfileIgnoresDiskDockerfile(t *testing.T) {
	f := newFixture(t)
	r, rel := f.declaredRelease("archetype: go-service\nartifacts:\n  - { type: docker, name: qits/x, sbom: .sbom/sbom.json }\n")
	b := &routedImages{states: map[string]checkout.ImageState{"qits/x": {State: checkout.ImageBuilding, Detail: "lease 7"}}}
	f.s.Builds = b
	if _, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
		t.Fatal(err)
	}
	if len(b.builds) != 1 || b.builds[0].DockerfileDir != "" || b.builds[0].Dockerfile != "Dockerfile" ||
		string(b.builds[0].DockerfileContent) != string(dsl.GoServiceDockerfile) {
		t.Fatalf("%+v, want embedded GoServiceDockerfile with empty DockerfileDir", b.builds)
	}
}

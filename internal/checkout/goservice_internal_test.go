package checkout

import (
	"context"
	"encoding/base64"
	"maps"
	"os/exec"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// qits-3026: OwnBuildScript is valid bash and ownBuildLease carries a
// platform-supplied Dockerfile via base64 env without setting ownDockerDir or
// carrying any credential.
func TestOwnBuildLeaseWithEmbeddedDockerfile(t *testing.T) {
	cmd := exec.Command("bash", "-n")
	cmd.Stdin = strings.NewReader(OwnBuildScript)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("OwnBuildScript bash -n: %v\n%s", err, out)
	}
	l := ownLease()
	l.ImageBuild.DockerfileDir = ""
	l.ImageBuild.Dockerfile = "Dockerfile"
	l.ImageBuild.DockerfileContent = dsl.GoServiceDockerfile
	e, err := ownBuildLease(l)
	if err != nil {
		t.Fatal(err)
	}
	if _, hasDir := e.Env[ownDockerDir]; hasDir {
		t.Fatalf("ownDockerDir was set alongside embedded Dockerfile: %q", e.Env[ownDockerDir])
	}
	if e.Env[ownDockerfile] != "Dockerfile" {
		t.Fatalf("ownDockerfile = %q", e.Env[ownDockerfile])
	}
	got, err := base64.StdEncoding.DecodeString(e.Env[ownDockerfileContent])
	if err != nil || string(got) != string(dsl.GoServiceDockerfile) {
		t.Fatalf("decoded Dockerfile mismatch: %v", err)
	}
	if err := credentialInContainer(e); err != nil {
		t.Fatalf("credentialInContainer: %v", err)
	}
}

// qits-3026: resolveQAImageBuild supplies dsl.GoServiceDockerfile and build
// args for go-service repositories without build.dockerfile (ignoring any stray
// docker/Dockerfile on disk) and respects explicit build.dockerfile.
func TestResolveQAImageBuildForGoService(t *testing.T) {
	repoName := "qits-githost-goservice"
	r := store.ReleaseRequest{RepoID: "repo", RepoName: &repoName}

	for name, c := range map[string]struct {
		files      map[string]string
		wantEmbed  bool
		wantDir    string
		wantFile   string
		wantTarget string
		wantArgs   map[string]string
	}{
		"migrated without options": {
			files: map[string]string{
				dsl.ReleasePath: "archetype: go-service\nartifacts:\n  - { type: docker, name: qits/qits-events, sbom: .sbom/sbom.json }\n",
			},
			wantEmbed: true,
			wantFile:  "Dockerfile",
			wantArgs:  map[string]string{"QITS_DOMAIN": "example.org", "GONOSUMDB": "qits.example.org"},
		},
		"migrated with options": {
			files: map[string]string{
				dsl.ReleasePath: "archetype: go-service\nartifacts:\n  - type: docker\n    name: qits/qits-githost\n    sbom: .sbom/sbom.json\n    build:\n      runtime-packages: [git-core]\n      runtime-dirs: [/data:0770]\n      version-var: main.Version\n",
				// Stray docker/Dockerfile on disk is ignored when build.dockerfile is unset.
				"docker/Dockerfile": "FROM scratch\n",
			},
			wantEmbed: true,
			wantFile:  "Dockerfile",
			wantArgs: map[string]string{
				"QITS_DOMAIN":                   "example.org",
				"GONOSUMDB":                     "qits.example.org",
				dsl.GoServiceRuntimePackagesArg: "git-core",
				dsl.GoServiceRuntimeDirsArg:     "/data:0770",
				dsl.GoServiceVersionVarArg:      "main.Version",
			},
		},
		"stray disk Dockerfile ignored without build.dockerfile": {
			files: map[string]string{
				dsl.ReleasePath:     "archetype: go-service\nartifacts:\n  - { type: docker, name: qits/qits-events, sbom: .sbom/sbom.json }\n",
				"docker/Dockerfile": "FROM scratch\n",
			},
			wantEmbed: true,
			wantDir:   "",
			wantFile:  "Dockerfile",
			wantArgs:  map[string]string{"QITS_DOMAIN": "example.org", "GONOSUMDB": "qits.example.org"},
		},
		"custom build.dockerfile": {
			files: map[string]string{
				dsl.ReleasePath: "archetype: go-service\nartifacts:\n  - type: docker\n    name: qits/qits-idp\n    build:\n      dockerfile: docker/Dockerfile.custom\n      target: runtime\n      args: { FOO: '${QITS_DOMAIN}' }\n",
			},
			wantEmbed:  false,
			wantDir:    "docker",
			wantFile:   "Dockerfile.custom",
			wantTarget: "runtime",
			wantArgs:   map[string]string{"QITS_DOMAIN": "example.org", "GONOSUMDB": "qits.example.org", "FOO": "example.org"},
		},
		"non-go-service untouched": {
			files: map[string]string{
				dsl.ReleasePath: "archetype: java-service\nartifacts:\n  - { type: docker, name: qits/qits-x }\n",
			},
			wantEmbed: false,
			wantDir:   "",
			wantFile:  "Dockerfile",
			wantArgs:  map[string]string{"QITS_DOMAIN": "example.org", "GONOSUMDB": "qits.example.org"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Service{Githost: filesGithost{files: c.files}, Platform: Platform{Domain: "example.org"}}
			ib := &system.ImageBuild{
				Worktree:   "fold",
				Context:    ".",
				Dockerfile: "Dockerfile",
				BuildArgs:  map[string]string{"QITS_DOMAIN": "example.org", "GONOSUMDB": "qits.example.org"},
			}
			if err := s.resolveQAImageBuild(context.Background(), r, "sha", ib); err != nil {
				t.Fatal(err)
			}
			if gotEmbed := string(ib.DockerfileContent) == string(dsl.GoServiceDockerfile); gotEmbed != c.wantEmbed {
				t.Errorf("embedded = %v, want %v", gotEmbed, c.wantEmbed)
			}
			if ib.DockerfileDir != c.wantDir || ib.Dockerfile != c.wantFile || ib.Target != c.wantTarget {
				t.Errorf("dir=%q file=%q target=%q, want %q %q %q", ib.DockerfileDir, ib.Dockerfile, ib.Target, c.wantDir, c.wantFile, c.wantTarget)
			}
			if !maps.Equal(ib.BuildArgs, c.wantArgs) {
				t.Errorf("args = %v, want %v", ib.BuildArgs, c.wantArgs)
			}
		})
	}
}

// qits-3026: go-service SBOMs come from the shared embedded Dockerfile whenever
// build.dockerfile is unset (ignoring any stray docker/Dockerfile on disk),
// from docker/Dockerfile during historical backfill (legacy == true) of
// pre-migration commits, and from custom build.dockerfile when declared.
func TestGoServiceImageSboms(t *testing.T) {
	const plain = "archetype: go-service\nartifacts:\n  - { type: docker, name: qits/qits-events, sbom: .sbom/sbom.json }\n"
	const withOpts = "archetype: go-service\nartifacts:\n  - { type: docker, name: qits/qits-githost, sbom: .sbom/sbom.json, build: { runtime-packages: [git-core], runtime-dirs: [/data:0770] } }\n"
	const custom = "archetype: go-service\nartifacts:\n  - { type: docker, name: qits/qits-orch, sbom: .sbom/sbom.json, build: { dockerfile: docker/Dockerfile } }\n"

	for _, c := range []struct {
		name      string
		image     string
		dfDir     string
		legacy    bool
		files     map[string]string
		wantPurls []string
	}{
		{
			name:  "migrated plain uses embedded Dockerfile",
			image: "qits/qits-events",
			files: map[string]string{dsl.ReleasePath: plain},
			wantPurls: []string{
				"pkg:docker/registry.qits.example.org/hub/library/golang@1.27",
				"pkg:docker/registry.qits.example.org/redhat/ubi9/ubi-minimal@9.6",
			},
		},
		{
			name:  "migrated with options uses embedded Dockerfile",
			image: "qits/qits-githost",
			files: map[string]string{dsl.ReleasePath: withOpts, "docker/Dockerfile": "FROM alpine:3.20\n"},
			wantPurls: []string{
				"pkg:docker/registry.qits.example.org/hub/library/golang@1.27",
				"pkg:docker/registry.qits.example.org/redhat/ubi9/ubi-minimal@9.6",
			},
		},
		{
			name:  "stray disk Dockerfile ignored for current release",
			image: "qits/qits-events",
			dfDir: "docker",
			files: map[string]string{dsl.ReleasePath: plain, "docker/Dockerfile": "FROM alpine:3.20\n"},
			wantPurls: []string{
				"pkg:docker/registry.qits.example.org/hub/library/golang@1.27",
				"pkg:docker/registry.qits.example.org/redhat/ubi9/ubi-minimal@9.6",
			},
		},
		{
			name:      "legacy backfill finds docker/Dockerfile at older commit",
			image:     "qits/qits-events",
			dfDir:     "",
			legacy:    true,
			files:     map[string]string{dsl.ReleasePath: plain, "docker/Dockerfile": "FROM alpine:3.19\n"},
			wantPurls: []string{"pkg:docker/alpine@3.19"},
		},
		{
			name:   "legacy backfill uses embedded Dockerfile for migrated older commit",
			image:  "qits/qits-events",
			dfDir:  "",
			legacy: true,
			files:  map[string]string{dsl.ReleasePath: plain},
			wantPurls: []string{
				"pkg:docker/registry.qits.example.org/hub/library/golang@1.27",
				"pkg:docker/registry.qits.example.org/redhat/ubi9/ubi-minimal@9.6",
			},
		},
		{
			name:   "legacy backfill with options uses embedded Dockerfile",
			image:  "qits/qits-githost",
			dfDir:  "",
			legacy: true,
			files:  map[string]string{dsl.ReleasePath: withOpts, "docker/Dockerfile": "FROM alpine:3.19\n"},
			wantPurls: []string{
				"pkg:docker/registry.qits.example.org/hub/library/golang@1.27",
				"pkg:docker/registry.qits.example.org/redhat/ubi9/ubi-minimal@9.6",
			},
		},
		{
			name:      "custom build.dockerfile uses disk file",
			image:     "qits/qits-orch",
			dfDir:     "docker",
			files:     map[string]string{dsl.ReleasePath: custom, "docker/Dockerfile": "FROM debian:12\n"},
			wantPurls: []string{"pkg:docker/debian@12"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := &Service{Githost: filesGithost{files: c.files}, Platform: Platform{Domain: "example.org"}}
			got, err := s.imageSbomsOf(context.Background(), "repo", "sha", "2026.1231.1", []string{c.image}, c.dfDir, true, c.legacy)
			if err != nil || len(got) != 1 {
				t.Fatalf("%+v %v", got, err)
			}
			for _, p := range c.wantPurls {
				if !strings.Contains(string(got[0].Sbom), `"purl":"`+p+`"`) {
					t.Errorf("missing %s in %s", p, got[0].Sbom)
				}
			}
		})
	}
}

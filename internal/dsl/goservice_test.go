package dsl

import (
	"maps"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// qits-3026: the shared go-service Dockerfile follows the fleet conventions
// and supports SeedLocalGo (GOPROXY=off go build in the download RUN) as well
// as QITS_RUNTIME_PACKAGES, QITS_RUNTIME_DIRS, QITS_VERSION_VAR, QITS_VERSION.
func TestGoServiceDockerfileConventions(t *testing.T) {
	df := string(GoServiceDockerfile)
	for _, want := range []string{
		"ARG QITS_DOMAIN=wohlben.eu",
		"FROM registry.qits.${QITS_DOMAIN}/hub/library/golang:1.27 AS build",
		"ARG QITS_VERSION_VAR=\"\"",
		"ARG QITS_VERSION=dev",
		"ENV CGO_ENABLED=0 GOTOOLCHAIN=local",
		"go mod download || status=$?",
		`GOPROXY=off go build -trimpath -ldflags "-s -w${QITS_VERSION_VAR:+ -X ${QITS_VERSION_VAR}=${QITS_VERSION:-dev}}" -o /out/service .`,
		"FROM registry.qits.${QITS_DOMAIN}/redhat/ubi9/ubi-minimal:9.6",
		"ARG QITS_RUNTIME_PACKAGES=\"\"",
		"ARG QITS_RUNTIME_DIRS=\"\"",
		"microdnf install -y --nodocs --setopt=install_weak_deps=0 $QITS_RUNTIME_PACKAGES",
		"microdnf clean all",
		"curl --version >/dev/null",
		"COPY --from=build --chown=1001:root /out/service /work/service",
		"ENV HOME=/tmp",
		"EXPOSE 8080 443",
		"USER 1001",
		`ENTRYPOINT ["/work/service"]`,
	} {
		if !strings.Contains(df, want) {
			t.Errorf("GoServiceDockerfile lacks %q", want)
		}
	}
	// Verify the POSIX sh ldflags expansion under sh -eu.
	for _, c := range []struct {
		vvar, ver, want string
	}{
		{"", "", "-s -w"},
		{"", "2026.1231.1", "-s -w"},
		{"main.Version", "", "-s -w -X main.Version=dev"},
		{"qits.wohlben.eu/qits-release-service/internal/buildinfo.Version", "2026.1231.1", "-s -w -X qits.wohlben.eu/qits-release-service/internal/buildinfo.Version=2026.1231.1"},
	} {
		cmd := exec.Command("/bin/sh", "-eu", "-c", `printf '%s' "-s -w${QITS_VERSION_VAR:+ -X ${QITS_VERSION_VAR}=${QITS_VERSION:-dev}}"`)
		cmd.Env = []string{"QITS_VERSION_VAR=" + c.vvar, "QITS_VERSION=" + c.ver}
		out, err := cmd.CombinedOutput()
		if err != nil || string(out) != c.want {
			t.Errorf("ldflags(%q, %q) = %q (%v), want %q", c.vvar, c.ver, out, err, c.want)
		}
	}
}

// qits-3026: go-service build options are parsed, validated, and translated
// into build args (including automatic QITS_VERSION when version-var is set).
func TestReadImagesReadsGoServiceBuildOptions(t *testing.T) {
	yml := `archetype: go-service
artifacts:
  - type: docker
    name: qits/qits-githost
    sbom: .sbom/sbom.json
    build:
      runtime-packages: [git-core, ca-certificates]
      runtime-dirs: [/data:0770, /work/ca:0700]
      version-var: qits.wohlben.eu/qits-githost-goservice/internal/buildinfo.Version
`
	got, err := ReadImages([]byte(yml))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Build == nil {
		t.Fatalf("%+v", got)
	}
	b := got[0].Build
	if !b.HasGoServiceOptions() ||
		!slices.Equal(b.RuntimePackages, []string{"git-core", "ca-certificates"}) ||
		!slices.Equal(b.RuntimeDirs, []string{"/data:0770", "/work/ca:0700"}) ||
		b.VersionVar != "qits.wohlben.eu/qits-githost-goservice/internal/buildinfo.Version" {
		t.Fatalf("%+v", b)
	}
	// Publish (with version): QITS_VERSION is added automatically.
	wantPub := map[string]string{
		GoServiceRuntimePackagesArg: "git-core ca-certificates",
		GoServiceRuntimeDirsArg:     "/data:0770 /work/ca:0700",
		GoServiceVersionVarArg:      "qits.wohlben.eu/qits-githost-goservice/internal/buildinfo.Version",
		GoServiceVersionArg:         "2026.1231.1",
	}
	if args := b.BuildArgs("example.org", "2026.1231.1"); !maps.Equal(args, wantPub) {
		t.Fatalf("publish args = %v, want %v", args, wantPub)
	}
	// QA (empty version): QITS_VERSION is omitted so Dockerfile defaults to dev.
	wantQA := map[string]string{
		GoServiceRuntimePackagesArg: "git-core ca-certificates",
		GoServiceRuntimeDirsArg:     "/data:0770 /work/ca:0700",
		GoServiceVersionVarArg:      "qits.wohlben.eu/qits-githost-goservice/internal/buildinfo.Version",
	}
	if args := b.BuildArgs("example.org", ""); !maps.Equal(args, wantQA) {
		t.Fatalf("QA args = %v, want %v", args, wantQA)
	}
	// Explicit args.QITS_VERSION is respected alongside version-var.
	withExplicit := `archetype: go-service
artifacts:
  - type: docker
    name: qits/qits-release
    build:
      version-var: main.Version
      args: { QITS_VERSION: "v${VERSION}" }
`
	got2, err := ReadImages([]byte(withExplicit))
	if err != nil {
		t.Fatal(err)
	}
	wantExplicit := map[string]string{
		GoServiceVersionVarArg: "main.Version",
		GoServiceVersionArg:    "v2026.1231.1",
	}
	if args := got2[0].Build.BuildArgs("example.org", "2026.1231.1"); !maps.Equal(args, wantExplicit) {
		t.Fatalf("explicit args = %v, want %v", args, wantExplicit)
	}
	if _, err := ReadRelease([]byte(yml)); err != nil {
		t.Fatal(err)
	}
}

// qits-3026: invalid go-service build options, combining them with dockerfile:,
// or using them on any other archetype refuses release.yml.
func TestReadImagesRefusesWrongGoServiceBuildOptions(t *testing.T) {
	goSvc := func(build string) string {
		return "archetype: go-service\nartifacts:\n  - { type: docker, name: qits/a, build: " + build + " }\n"
	}
	for _, c := range []struct{ yml, says string }{
		// Mutually exclusive with dockerfile:
		{goSvc("{ dockerfile: docker/Dockerfile, runtime-packages: [git-core] }"), "cannot combine dockerfile:"},
		{goSvc("{ dockerfile: docker/Dockerfile, runtime-dirs: [/data:0770] }"), "cannot combine dockerfile:"},
		{goSvc("{ dockerfile: docker/Dockerfile, version-var: main.Version }"), "cannot combine dockerfile:"},
		// Non-go-service archetypes refused
		{"archetype: oci\nartifacts:\n  - { type: docker, name: qits/a, build: { runtime-packages: [git-core] } }\n", "only for archetype: go-service"},
		{"archetype: app\nartifacts:\n  - { type: docker, name: qits/a, build: { runtime-dirs: [/data:0770] } }\n", "only for archetype: go-service"},
		{"archetype: java-service\nartifacts:\n  - { type: docker, name: qits/a, build: { version-var: main.Version } }\n", "only for archetype: go-service"},
		{"artifacts:\n  - { type: docker, name: qits/a, build: { version-var: main.Version } }\n", "only for archetype: go-service"},
		// runtime-packages validation
		{goSvc("{ runtime-packages: ['git core'] }"), "no RPM package name"},
		{goSvc("{ runtime-packages: ['git-core;id'] }"), "no RPM package name"},
		{goSvc("{ runtime-packages: ['--installroot=/tmp'] }"), "no RPM package name"},
		{goSvc("{ runtime-packages: [''] }"), "no RPM package name"},
		{goSvc("{ runtime-packages: [git-core, git-core] }"), "names git-core twice"},
		{goSvc("{ runtime-packages: git-core }"), "cannot be read"},
		{goSvc("{ runtime-packages: [git-core], args: { QITS_RUNTIME_PACKAGES: git-core } }"), "one or the other"},
		// runtime-dirs validation
		{goSvc("{ runtime-dirs: ['data:0770'] }"), "<abs-path>:<4-digit-octal-mode>"},
		{goSvc("{ runtime-dirs: ['/:0770'] }"), "<abs-path>:<4-digit-octal-mode>"},
		{goSvc("{ runtime-dirs: ['/data/:0770'] }"), "<abs-path>:<4-digit-octal-mode>"},
		{goSvc("{ runtime-dirs: ['/data/../etc:0770'] }"), "<abs-path>:<4-digit-octal-mode>"},
		{goSvc("{ runtime-dirs: ['/data:770'] }"), "<abs-path>:<4-digit-octal-mode>"},
		{goSvc("{ runtime-dirs: ['/data:0888'] }"), "<abs-path>:<4-digit-octal-mode>"},
		{goSvc("{ runtime-dirs: ['/data'] }"), "<abs-path>:<4-digit-octal-mode>"},
		{goSvc("{ runtime-dirs: ['/data:0770:extra'] }"), "<abs-path>:<4-digit-octal-mode>"},
		{goSvc("{ runtime-dirs: ['/data;id:0770'] }"), "<abs-path>:<4-digit-octal-mode>"},
		{goSvc("{ runtime-dirs: ['/data:0770', '/data:0700'] }"), "names /data twice"},
		{goSvc("{ runtime-dirs: ['/data:0770'], args: { QITS_RUNTIME_DIRS: '/data:0770' } }"), "one or the other"},
		// version-var validation
		{goSvc("{ version-var: 'NoDot' }"), "no Go -ldflags -X symbol path"},
		{goSvc("{ version-var: '-X.Version' }"), "no Go -ldflags -X symbol path"},
		{goSvc("{ version-var: 'main.Version -s' }"), "no Go -ldflags -X symbol path"},
		{goSvc("{ version-var: 'main.Version=1' }"), "no Go -ldflags -X symbol path"},
		{goSvc("{ version-var: 'pkg/../main.Version' }"), "no Go -ldflags -X symbol path"},
		{goSvc("{ version-var: 'pkg//main.Version' }"), "no Go -ldflags -X symbol path"},
		{goSvc("{ version-var: 'main.Version', args: { QITS_VERSION_VAR: 'main.Version' } }"), "one or the other"},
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

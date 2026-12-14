package publish

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

const imageDockerfile = `# syntax=docker/dockerfile:1
ARG BUILDER_IMAGE=golang:1.25
ARG BASE=registry.qits.${QITS_DOMAIN}/qits/base
FROM --platform=$BUILDPLATFORM ${BUILDER_IMAGE} AS build
FROM build AS test
FROM scratch AS empty
FROM ${BASE}:3.20
FROM alpine@sha256:abc
FROM host:5000/tools
FROM golang:1.25
`

// The image's SBOM is the qits CLI's from-dockerfile document: CycloneDX
// 1.6, the image as metadata.component, one container component per
// distinct upstream its FROM lines name (no stage alias, no scratch), ARG
// defaults and build args resolved; and it passes the check's own
// CycloneDX reading.
func TestDockerfileSbomIsTheFromDockerfileDocument(t *testing.T) {
	doc, err := DockerfileSbom("qits/qits-release", version, []byte(imageDockerfile), map[string]string{"QITS_DOMAIN": domain})
	if err != nil {
		t.Fatal(err)
	}
	if err := checkSbom(doc); err != nil {
		t.Fatal(err)
	}
	var got struct {
		BomFormat, SpecVersion string
		Metadata               struct{ Component map[string]string }
		Components             []map[string]string
		Dependencies           []struct {
			Ref       string
			DependsOn []string
		}
	}
	if err := json.Unmarshal(doc, &got); err != nil {
		t.Fatal(err)
	}
	root := "pkg:docker/qits/qits-release@" + version
	if got.BomFormat != "CycloneDX" || got.SpecVersion != "1.6" || got.Metadata.Component["bom-ref"] != root ||
		got.Metadata.Component["name"] != "qits/qits-release" || got.Metadata.Component["type"] != "container" {
		t.Fatalf("%s", doc)
	}
	want := []string{"pkg:docker/golang@1.25", "pkg:docker/registry.qits." + domain + "/qits/base@3.20",
		"pkg:docker/alpine@sha256:abc", "pkg:docker/host:5000/tools@latest"}
	if len(got.Components) != len(want) || len(got.Dependencies) != 1 || got.Dependencies[0].Ref != root {
		t.Fatalf("%s", doc)
	}
	for i, p := range want {
		if got.Components[i]["purl"] != p || got.Components[i]["bom-ref"] != p || got.Dependencies[0].DependsOn[i] != p {
			t.Fatalf("component %d: %v, want %s", i, got.Components[i], p)
		}
	}
	// A build arg wins over the ARG default.
	doc, _ = DockerfileSbom("qits/x", version, []byte(imageDockerfile), map[string]string{"QITS_DOMAIN": domain, "BUILDER_IMAGE": "golang:1.26"})
	if !strings.Contains(string(doc), `"purl":"pkg:docker/golang@1.26"`) {
		t.Fatalf("%s", doc)
	}
	for name, file := range map[string]string{
		"no upstream":       "FROM scratch\n",
		"an unresolved ARG": "FROM ${NOBODY}\n",
		"a bad reference":   "FROM a;b\n",
	} {
		if _, err := DockerfileSbom("qits/x", version, []byte(file), nil); err == nil {
			t.Fatalf("%s was taken", name)
		}
	}
}

// imageFixture is the fixture's release with one image SBOM in its
// manifest; packages, when false, leaves it image-only.
func imageFixture(t *testing.T, packages bool) (*fixture, []byte) {
	t.Helper()
	f := newFixture(t)
	doc, err := DockerfileSbom("qits/x", version, []byte("FROM alpine:3.20\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	f.m.Images = []ImageSbom{{Name: "qits/x", Sbom: doc}}
	if !packages {
		f.m.Artifacts = []Artifact{}
	}
	raw, _ := json.Marshal(f.m)
	f.env[EnvManifest] = string(raw)
	return f, doc
}

const imageSbomPath = "/artifacts/sboms/docker/qits/x/-/" + version

// A built image's SBOM is submitted under docker/<image>/-/<version>, as
// qits-maintenance reads it, as CycloneDX JSON, with the step's token,
// also when the release publishes no package; the packages beside it are
// published as before and the image is not one of the summary's.
func TestAnImageSbomIsSubmittedAsMaintenanceReadsIt(t *testing.T) {
	for _, packages := range []bool{false, true} {
		s, _ := newStore(t)
		f, doc := imageFixture(t, packages)
		f.stage(t)
		code, out, errs := f.publishNow(t)
		if code != 0 {
			t.Fatal(errs)
		}
		if string(s.sboms[imageSbomPath]) != string(doc) || s.sbomTypes[imageSbomPath] != "application/vnd.cyclonedx+json" {
			t.Fatalf("%v %v", keys(s.sboms), s.sbomTypes)
		}
		sum, ok := ParseSummary(out)
		if !ok || len(sum.Artifacts) != len(f.m.Artifacts) {
			t.Fatalf("%s", out)
		}
		if packages {
			if _, ok := s.sboms["/artifacts/sboms/go/qits-x-golib/-/"+version]; !ok || len(s.puts) == 0 {
				t.Fatal("the packages were not published as before")
			}
		}
		for _, a := range s.auth {
			if a != "Bearer step-token" {
				t.Fatalf("%q", a)
			}
		}
	}
}

// A failed submit is logged and fails nothing; an SBOM the store already
// holds is kept, never overwritten.
func TestAnImageSbomThatFailsOrIsHeldFailsNothing(t *testing.T) {
	for _, status := range []int{403, 503} {
		s, _ := newStore(t)
		f, _ := imageFixture(t, true)
		s.sbomStatus = status
		f.stage(t)
		code, out, errs := f.publishNow(t)
		if sum, ok := ParseSummary(out); code != 0 || !ok || len(sum.Artifacts) != 3 || !strings.Contains(errs, "the SBOM of the image qits/x "+version+" is not submitted") {
			t.Fatalf("%d: %d %s %s", status, code, out, errs)
		}
	}
	s, _ := newStore(t)
	f, _ := imageFixture(t, false)
	s.sboms[imageSbomPath] = []byte("held")
	f.stage(t)
	code, _, errs := f.publishNow(t)
	if code != 0 || string(s.sboms[imageSbomPath]) != "held" || !strings.Contains(errs, "already holds an SBOM for the image qits/x") {
		t.Fatalf("%d %s %q", code, errs, s.sboms[imageSbomPath])
	}
}

// A manifest naming an image no registry name, or no SBOM, is refused.
func TestParseManifestRefusesABadImageSbom(t *testing.T) {
	for _, img := range []ImageSbom{{Name: "Qits/X", Sbom: []byte("{}")}, {Name: "qits/x"}, {Name: "../x", Sbom: []byte("{}")}} {
		m := Manifest{Version: version, GoVersion: goVersion, Artifacts: []Artifact{}, Images: []ImageSbom{img}}
		raw, _ := json.Marshal(m)
		if _, err := ParseManifest(string(raw)); err == nil {
			t.Fatalf("%+v was taken", img)
		}
	}
}

// qits-3883: an image whose build exported its SBOM names the file in the
// release worktree; the publish step submits that file. A file that is not
// there, or is no CycloneDX document, gives way to the Dockerfile's.
func TestAnExportedImageSbomIsSubmittedInPlaceOfTheDockerfiles(t *testing.T) {
	exported := `{"bomFormat":"CycloneDX","specVersion":"1.6","version":1,"components":[{"type":"library","name":"x"}]}` + "\n"
	for _, c := range []struct {
		name, file   string
		wantExported bool
		says         string
	}{
		{"exported", exported, true, "(the exported out/sbom.json)"},
		{"missing", "", false, "is not used"},
		{"not CycloneDX", `{"spdxVersion":"SPDX-2.3"}`, false, "no CycloneDX JSON document"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _ := newStore(t)
			f, doc := imageFixture(t, false)
			f.m.Images[0].Path = "out/sbom.json"
			raw, _ := json.Marshal(f.m)
			f.env[EnvManifest] = string(raw)
			if c.file != "" {
				write(t, filepath.Join(f.wt, "out/sbom.json"), c.file)
			}
			f.stage(t)
			code, _, errs := f.publishNow(t)
			if code != 0 || !strings.Contains(errs, c.says) {
				t.Fatalf("%d %s", code, errs)
			}
			want := string(doc)
			if c.wantExported {
				want = exported
			}
			if got := string(s.sboms[imageSbomPath]); got != want {
				t.Fatalf("submitted %s, want %s", got, want)
			}
		})
	}
}

// qits-3883: a manifest's image SBOM path is a clean JSON path inside the
// worktree, or none.
func TestParseManifestHoldsAnImageSbomPath(t *testing.T) {
	for p, ok := range map[string]bool{"": true, "out/sbom.json": true, "../sbom.json": false, "/etc/sbom.json": false, "out/sbom.txt": false, ".": false} {
		m := Manifest{Version: version, GoVersion: goVersion, Artifacts: []Artifact{}, Images: []ImageSbom{{Name: "qits/x", Sbom: []byte("{}"), Path: p}}}
		raw, _ := json.Marshal(m)
		if _, err := ParseManifest(string(raw)); (err == nil) != ok {
			t.Errorf("%q: %v", p, err)
		}
	}
}

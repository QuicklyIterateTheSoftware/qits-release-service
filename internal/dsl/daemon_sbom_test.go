package dsl

import (
	"strings"
	"testing"
)

// The daemon SBOM export writes where release.yml's daemon sbom: says,
// the directory of the declared path (qits-3879); out/sbom.json keeps out.
func TestDaemonSbomExportsIntoTheDeclaredDirectory(t *testing.T) {
	for sbom, dir := range map[string]string{
		"out/sbom.json":           "out",
		".sbom/sbom.json":         ".sbom",
		"daemon/target/sbom.json": "daemon/target",
		"sbom.json":               ".",
	} {
		f, err := ReadRelease([]byte("archetype: daemon\nartifacts:\n  - { type: daemon, name: qits-x-daemon, sbom: " + sbom + " }\n"))
		if err != nil {
			t.Fatalf("%s: %v", sbom, err)
		}
		if !f.HasDaemon || !f.HasDaemonSbom || f.DaemonSbomDir != dir {
			t.Fatalf("%s: %+v", sbom, f)
		}
		plan, err := Compose(mustArchetype(t, base), nil, Inputs{HasDaemon: true, HasDaemonSbom: true, DaemonSbomDir: f.DaemonSbomDir})
		if err != nil {
			t.Fatal(err)
		}
		var found *PlanStep
		for _, ph := range plan.Phases {
			for i := range ph.Steps {
				if ph.Steps[i].Name == ExportDaemonSbomStep {
					found = &ph.Steps[i]
				}
			}
		}
		if found == nil || found.OutputDir != dir || !strings.Contains(plan.Text(), "output: "+dir+"\n") {
			t.Fatalf("%s: the export step is %+v", sbom, found)
		}
	}
}

// A daemon sbom: the export cannot write is refused when the plan is
// composed, naming the artifact and the path.
func TestDaemonSbomTheExportCannotWriteIsRefused(t *testing.T) {
	for _, sbom := range []string{
		"/abs/sbom.json", "../sbom.json", "out/../sbom.json", "./out/sbom.json", "out//sbom.json",
		".sbom/bom.json", "out/sbom.cdx.json", ".git/sbom.json", "out dir/sbom.json",
	} {
		_, err := ReadRelease([]byte("artifacts:\n  - { type: daemon, name: qits-x-daemon, sbom: \"" + sbom + "\" }\n"))
		if err == nil || !strings.Contains(err.Error(), "qits-x-daemon") || !strings.Contains(err.Error(), sbom) {
			t.Fatalf("%q: %v", sbom, err)
		}
	}
	_, err := ReadRelease([]byte("artifacts:\n  - { type: daemon, name: a, sbom: out/sbom.json }\n  - { type: daemon, name: b, sbom: .sbom/sbom.json }\n"))
	if err == nil || !strings.Contains(err.Error(), "one sbom.json") {
		t.Fatalf("two directories: %v", err)
	}
	// Another kind's sbom: is staging's to read, not the export's to write.
	if _, err := ReadRelease([]byte("artifacts:\n  - { type: maven, name: g:a, sbom: target/bom.json }\n")); err != nil {
		t.Fatal(err)
	}
}

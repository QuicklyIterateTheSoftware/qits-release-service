// Package archetypes holds the release archetypes qits-release ships: the
// qits-ci archetypes, rewritten in the release DSL (package dsl) with
// phases and memory (feature qits-3373).
package archetypes

import (
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
)

//go:embed files/*.yml
var files embed.FS

// openapigenLeftOut names the repositories whose API openapigen check does not
// hold to their document, each with a reason (qits-4859). A repository
// leaves it with its conversion.
//
//go:embed openapigen-left-out.yml
var openapigenLeftOut string

// leftOutMark is the line of go-service's script the list stands in for.
const leftOutMark = "@openapigen-left-out@\n"

// countGoTests is the shell function that prints how many tests go test ran so
// far (qits-5228), for every script that runs gotestsum.
//
//go:embed count-go-tests.sh
var countGoTests string

// countMark is the line of a script the function stands in for.
const countMark = "@count-go-tests@\n"

// printGoErrors is the shell function that prints the failed assertions of go
// test (qits-5594), for every script that runs gotestsum.
//
//go:embed print-go-errors.sh
var printGoErrors string

// errorsMark is the line of a script the function stands in for.
const errorsMark = "@print-go-errors@\n"

// mergeGoCover is the shell function that keeps each line of a cover profile
// once (qits-5474), for every script that runs go test with coverage.
//
//go:embed merge-go-cover.sh
var mergeGoCover string

// mergeMark is the line of a script the function stands in for.
const mergeMark = "@merge-go-cover@\n"

// goModulesDeclared reads the go artifacts of release.yml: flow are their lines,
// count how many there are.
//
//go:embed go-modules-declared.sh
var goModulesDeclared string

// declaredMark is the line of a script it stands in for.
const declaredMark = "@go-modules-declared@\n"

// goModuleSboms writes the SBOM of each go artifact goModulesDeclared read, and
// builds each module first (qits-5801).
//
//go:embed go-module-sboms.sh
var goModuleSboms string

// builtSbomsMark is the line of a script goModuleSboms stands in for, and
// sbomsMark the line it stands in for without goBuildLine: cyclonedx-gomod reads
// the module's files and the module cache, and needs no build.
const (
	builtSbomsMark = "@go-module-sboms-built@\n"
	sbomsMark      = "@go-module-sboms@\n"
	goBuildLine    = "  (cd \"$path\" && go build ./...)\n"
)

// Names lists the archetypes, sorted.
func Names() []string {
	entries, err := fs.ReadDir(files, "files")
	if err != nil {
		panic("archetypes: the embedded files cannot be listed: " + err.Error())
	}
	var names []string
	for _, e := range entries {
		names = append(names, strings.TrimSuffix(e.Name(), ".yml"))
	}
	sort.Strings(names)
	return names
}

// Source is where an archetype is shipped, for messages.
func Source(name string) string {
	return "qits-release-service/internal/archetypes/files/" + name + ".yml"
}

// Load parses one archetype. An unknown name is an error that lists the
// known ones.
func Load(name string) (dsl.Archetype, error) {
	b, err := files.ReadFile("files/" + name + ".yml")
	if err != nil || strings.ContainsAny(name, "/.") {
		return dsl.Archetype{}, fmt.Errorf("no archetype %q; the archetypes are %s", name, strings.Join(Names(), ", "))
	}
	a, err := dsl.ParseArchetype(Source(name), name, b)
	parts := strings.NewReplacer(leftOutMark, openapigenLeftOut, countMark, countGoTests, errorsMark, printGoErrors, mergeMark, mergeGoCover,
		declaredMark, goModulesDeclared, builtSbomsMark, goModuleSboms, sbomsMark, strings.Replace(goModuleSboms, goBuildLine, "", 1))
	for _, phase := range []dsl.Phase{dsl.Build, dsl.Publish} {
		for i, s := range a.Steps[phase] {
			a.Steps[phase][i].Script = parts.Replace(s.Script)
		}
	}
	return a, err
}

// Plan composes a repository's plan from its release.yml and its
// release-steps.yml (nil when it has none). coverageGate says whether the
// golden-master coverage check fails the build or only reports.
func Plan(release, overrides []byte, coverageGate bool) (dsl.Plan, error) {
	facts, err := dsl.ReadRelease(release)
	if err != nil {
		return dsl.Plan{}, err
	}
	var arch *dsl.Archetype
	if facts.Archetype != "" {
		a, err := Load(facts.Archetype)
		if err != nil {
			return dsl.Plan{}, err
		}
		arch = &a
	}
	var over *dsl.Overrides
	if overrides != nil {
		o, err := dsl.ParseOverrides(dsl.OverridesPath, overrides)
		if err != nil {
			return dsl.Plan{}, err
		}
		over = &o
	}
	return dsl.Compose(arch, over, dsl.Inputs{
		GoldenMasters: facts.GoldenMasters, GoldenMastersFrom: facts.GoldenMastersFrom, CoverageGate: coverageGate,
		HasSourcemaps: facts.HasSourcemaps, HasDaemon: facts.HasDaemon, HasDaemonSbom: facts.HasDaemonSbom,
		DaemonSbomDir: facts.DaemonSbomDir, HasOciMaven: facts.HasOciMaven, MemoryProbe: facts.MemoryProbe,
		Requires: facts.Requires, AndroidLibrary: facts.AndroidLibrary, KotlinAndroidLibrary: facts.KotlinAndroidLibrary, ArtifactTypes: facts.ArtifactTypes,
	})
}

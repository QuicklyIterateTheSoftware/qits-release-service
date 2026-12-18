package dsl

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
	"qits.wohlben.eu/qits-system-golib/leases"
)

// ReleasePath is the release file qits-release reads.
const ReleasePath = ".config/qits/release.yml"

// refusedSlots are the top-level keys of release.yml that belonged to the
// Java flow (qits-ci, retired by qits-3382). Nothing runs them any more, so
// a release.yml that still declares one is refused rather than left to
// look as if it did something.
var refusedSlots = []string{"release-request", "release", "build"}

// ReleaseFacts is what qits-release reads from a repository's release.yml:
// the archetype, whether contracts: declares golden masters or routes, and
// whether artifacts: declares sourcemaps or a daemon binary. The Java-flow
// slots (release-request:, release:, build:) are refused by ReadRelease,
// because nothing runs them; Slots lists the ones found, in document order.
type ReleaseFacts struct {
	Archetype string
	Provider  string
	// FormerProviders are contracts.former-providers: names the consumers'
	// pacts may still give this provider (a Go service that replaced a Java
	// one). The fold fetches and verifies their deployed pacts too.
	FormerProviders   []string
	GoldenMasters     bool
	GoldenMastersFrom string
	RoutesFrom        string
	HasSourcemaps     bool
	HasDaemon         bool
	HasDaemonSbom     bool
	// DaemonSbomDir is where the daemon SBOM export writes sbom.json: the
	// directory of the daemon artifact's declared sbom: path.
	DaemonSbomDir string
	// HasOciMaven is true when an oci repository also declares a Maven
	// artifact (e.g. qits-workspace-editor-oci's version coordinate jar).
	HasOciMaven bool
	// MemoryProbe is memory: {probe: true|false} (qits-4007): whether the
	// repository's steps probe downward for their memory; nil when the file
	// says nothing, and the archetype decides.
	MemoryProbe *bool
	// Requires is requires: (qits-4173): the capabilities a target must
	// report to run this repository's requests, each one of
	// leases.Capabilities (e.g. kvm). It is per request, not per step: one
	// volume pins every step of a request to one target.
	Requires []string
	// Slots are the refused top-level keys the file declares, in document
	// order. ReadRelease returns them together with its refusal.
	Slots []string
}

// ReadRelease reads the facts of a release.yml.
func ReadRelease(content []byte) (ReleaseFacts, error) {
	var doc struct {
		Archetype string `yaml:"archetype"`
		Artifacts []struct {
			Type string `yaml:"type"`
			Name string `yaml:"name"`
			Sbom string `yaml:"sbom"`
		} `yaml:"artifacts"`
		Contracts struct {
			Provider        string   `yaml:"provider"`
			FormerProviders []string `yaml:"former-providers"`
			GoldenMasters   *struct {
				From string `yaml:"from"`
			} `yaml:"golden-masters"`
			Routes *struct {
				From string `yaml:"from"`
			} `yaml:"routes"`
		} `yaml:"contracts"`
	}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return ReleaseFacts{}, &Error{Source: ReleasePath, Msg: "not YAML: " + err.Error()}
	}
	var top yaml.Node
	if err := yaml.Unmarshal(content, &top); err != nil {
		return ReleaseFacts{}, &Error{Source: ReleasePath, Msg: "not YAML: " + err.Error()}
	}
	var slots []string
	var probe *bool
	var requires []string
	firstLine := 0
	if len(top.Content) == 1 && top.Content[0].Kind == yaml.MappingNode {
		m := top.Content[0].Content
		for i := 0; i+1 < len(m); i += 2 {
			if m[i].Value == "memory" {
				p, err := memoryProbe(m[i+1])
				if err != nil {
					return ReleaseFacts{}, err
				}
				probe = p
			}
			if m[i].Value == "requires" {
				r, err := readRequires(m[i+1])
				if err != nil {
					return ReleaseFacts{}, err
				}
				requires = r
			}
			if slices.Contains(refusedSlots, m[i].Value) {
				if firstLine == 0 {
					firstLine = m[i].Line
				}
				slots = append(slots, m[i].Value)
			}
		}
	}
	if len(slots) > 0 {
		return ReleaseFacts{Slots: slots}, &Error{Source: ReleasePath, Line: firstLine, Msg: fmt.Sprintf(
			"declares %s: \u2014 qits-release never runs these qits-ci slots (qits-ci is retired); move each step into %s (docs/release-dsl.md) or delete it",
			strings.Join(slots, ":, ")+"", OverridesPath)}
	}
	// A docker artifact's build: map (qits-3883) is refused here when it is
	// wrong, so the fold's plan says so before any release is cut.
	if _, err := ReadImages(content); err != nil {
		return ReleaseFacts{}, err
	}
	for _, name := range doc.Contracts.FormerProviders {
		if !providerName.MatchString(name) || name == doc.Contracts.Provider {
			return ReleaseFacts{}, &Error{Source: ReleasePath, Msg: fmt.Sprintf(
				"contracts.former-providers names %q, which is no repository name other than contracts.provider", name)}
		}
	}
	f := ReleaseFacts{Archetype: doc.Archetype, Provider: doc.Contracts.Provider, FormerProviders: doc.Contracts.FormerProviders, MemoryProbe: probe, Requires: requires}
	if gm := doc.Contracts.GoldenMasters; gm != nil {
		f.GoldenMasters, f.GoldenMastersFrom = true, gm.From
	}
	if rt := doc.Contracts.Routes; rt != nil {
		f.RoutesFrom = strings.TrimRight(strings.TrimSpace(rt.From), "/")
	}
	for _, a := range doc.Artifacts {
		switch strings.TrimSpace(a.Type) {
		case "docs":
			if strings.HasPrefix(strings.TrimSpace(a.Name), "@sourcemaps/") {
				f.HasSourcemaps = true
			}
		case "maven":
			if strings.TrimSpace(doc.Archetype) == "oci" {
				f.HasOciMaven = true
			}
		case "daemon":
			f.HasDaemon = true
			if sbom := strings.TrimSpace(a.Sbom); sbom != "" {
				dir, err := DaemonSbomDir(sbom)
				if err != nil {
					return ReleaseFacts{}, &Error{Source: ReleasePath, Msg: fmt.Sprintf("the daemon artifact %s declares sbom: %q, %v", strings.TrimSpace(a.Name), sbom, err)}
				}
				if f.HasDaemonSbom && dir != f.DaemonSbomDir {
					return ReleaseFacts{}, &Error{Source: ReleasePath, Msg: fmt.Sprintf("the daemon artifacts declare SBOMs in %s and %s; the daemon SBOM export writes one sbom.json", f.DaemonSbomDir, dir)}
				}
				f.HasDaemonSbom, f.DaemonSbomDir = true, dir
			}
		}
	}
	return f, nil
}

// memoryProbe reads release.yml's memory: (qits-4007), a mapping whose one
// key is probe: true or false. Anything else there is refused, so a typo
// never reads as the archetype's default.
func memoryProbe(v *yaml.Node) (*bool, error) {
	if v.Kind != yaml.MappingNode {
		return nil, errAt(ReleasePath, v, "memory: is a mapping, for example memory: { probe: false }")
	}
	var probe *bool
	err := eachKey(ReleasePath, v, []string{"probe"}, func(_ string, _, v *yaml.Node) error {
		p, err := boolean(ReleasePath, v, "memory: probe")
		probe = &p
		return err
	})
	return probe, err
}

// readRequires reads release.yml's requires: (qits-4173), a list of
// capabilities a target must report. A value qits-system does not know, one
// named twice or anything but a list of names is refused, so a typo never
// reads as "runs anywhere".
func readRequires(v *yaml.Node) ([]string, error) {
	if v.Kind != yaml.SequenceNode {
		return nil, errAt(ReleasePath, v, "requires: is a list of capabilities, for example requires: [kvm] (known: %s)", strings.Join(leases.Capabilities, ", "))
	}
	out := make([]string, 0, len(v.Content))
	for _, c := range v.Content {
		if c.Kind != yaml.ScalarNode || c.Tag != "!!str" {
			return nil, errAt(ReleasePath, c, "requires: holds capability names, for example requires: [kvm] (known: %s)", strings.Join(leases.Capabilities, ", "))
		}
		out = append(out, c.Value)
		if err := leases.ValidateRequires(out); err != nil {
			return nil, errAt(ReleasePath, c, "requires: %v", err)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// DaemonSbomFile is the one file the daemon SBOM export writes: the
// Dockerfile's sbom target holds /sbom.json, exported as it is.
const DaemonSbomFile = "sbom.json"

// sbomDirRule is the system runner's rule for an IMAGE_BUILD output
// directory (qits-system-runner-daemon ImageBuild.normalizePath).
// providerName is a repository name, as a pact names its provider.
var providerName = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

var sbomDirRule = regexp.MustCompile(`^[A-Za-z0-9._/@+-]+$`)

// DaemonSbomDir is the directory the "export daemon sbom" step exports
// into for a daemon artifact's declared sbom: path, relative to the
// release's worktree, as staging reads that path (qits-3879). The export
// writes exactly <dir>/sbom.json, so the declaration must name a file
// sbom.json in a directory of the worktree the system runner takes as an
// output directory; anything else is an error saying why.
func DaemonSbomDir(sbom string) (string, error) {
	parts := strings.Split(sbom, "/")
	switch {
	case path.IsAbs(sbom):
		return "", fmt.Errorf("an absolute path; the export writes inside the release's worktree")
	case path.Clean(sbom) != sbom || slices.Contains(parts, "..") || slices.Contains(parts, ".") || strings.Contains(sbom, ".."):
		return "", fmt.Errorf("not a clean path inside the release's worktree")
	case !sbomDirRule.MatchString(sbom):
		return "", fmt.Errorf("a path with characters the export's output directory does not take")
	case parts[0] == ".git":
		return "", fmt.Errorf("a path inside .git")
	case path.Base(sbom) != DaemonSbomFile:
		return "", fmt.Errorf("the export writes %s, so the declared file must be named %s", DaemonSbomFile, DaemonSbomFile)
	}
	return path.Dir(sbom), nil
}

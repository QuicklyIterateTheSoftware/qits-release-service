package dsl

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// ReleasePath is the release file qits-ci and qits-release both read.
const ReleasePath = ".config/qits/release.yml"

// ReleaseFacts is what qits-release reads from a repository's release.yml:
// the archetype, whether contracts: declares golden masters or routes, and
// whether artifacts: declares sourcemaps or a daemon binary. Every other
// key there is qits-ci's (and, later, the publish builtins'); none is
// refused here, so the one file serves both flows.
type ReleaseFacts struct {
	Archetype         string
	Provider          string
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
			Provider      string `yaml:"provider"`
			GoldenMasters *struct {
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
	// A docker artifact's build: map (qits-3883) is refused here when it is
	// wrong, so the fold's plan says so before any release is cut.
	if _, err := ReadImages(content); err != nil {
		return ReleaseFacts{}, err
	}
	f := ReleaseFacts{Archetype: doc.Archetype, Provider: doc.Contracts.Provider}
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

// DaemonSbomFile is the one file the daemon SBOM export writes: the
// Dockerfile's sbom target holds /sbom.json, exported as it is.
const DaemonSbomFile = "sbom.json"

// sbomDirRule is the system runner's rule for an IMAGE_BUILD output
// directory (qits-system-runner-daemon ImageBuild.normalizePath).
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

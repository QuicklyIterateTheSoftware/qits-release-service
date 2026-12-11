package dsl

import (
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
		case "daemon":
			f.HasDaemon = true
			if strings.TrimSpace(a.Sbom) != "" {
				f.HasDaemonSbom = true
			}
		}
	}
	return f, nil
}

package dsl

import (
	"gopkg.in/yaml.v3"
)

// ReleasePath is the release file qits-ci and qits-release both read.
const ReleasePath = ".config/qits/release.yml"

// ReleaseFacts is what qits-release reads from a repository's release.yml:
// the archetype and whether contracts: declares golden masters. Every other
// key there is qits-ci's (and, later, the publish builtins'); none is
// refused here, so the one file serves both flows.
type ReleaseFacts struct {
	Archetype         string
	Provider          string
	GoldenMasters     bool
	GoldenMastersFrom string
}

// ReadRelease reads the facts of a release.yml.
func ReadRelease(content []byte) (ReleaseFacts, error) {
	var doc struct {
		Archetype string `yaml:"archetype"`
		Contracts struct {
			Provider      string `yaml:"provider"`
			GoldenMasters *struct {
				From string `yaml:"from"`
			} `yaml:"golden-masters"`
		} `yaml:"contracts"`
	}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return ReleaseFacts{}, &Error{Source: ReleasePath, Msg: "not YAML: " + err.Error()}
	}
	f := ReleaseFacts{Archetype: doc.Archetype, Provider: doc.Contracts.Provider}
	if gm := doc.Contracts.GoldenMasters; gm != nil {
		f.GoldenMasters, f.GoldenMastersFrom = true, gm.From
	}
	return f, nil
}

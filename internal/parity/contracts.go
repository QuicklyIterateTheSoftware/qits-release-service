package parity

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// ReleasePath is the file whose contracts: the check reads.
const ReleasePath = ".config/qits/release.yml"

// The names qits-ci's CiContracts allows.
var (
	// providerRule is a provider's repository name, ending in its role.
	providerRule = regexp.MustCompile(`^[a-z][a-z0-9-]*-(service|frontend|app|daemon|oci|cli|javalib|jslib|goservice|godaemon|gocli|golib)$`)
	// mirrorRule is a counterpart consumer's repository name; a consumer
	// may be a monorepo, which no provider is.
	mirrorRule = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
)

// Contracts is what the check reads of a release.yml's contracts:.
type Contracts struct {
	// Pacts are the providers under contracts.pacts, in declared order.
	Pacts []string
	// Mirror is contracts.mirror, nil when not declared.
	Mirror *Mirror
}

// Mirror is the contracts.mirror declaration (qits-2465).
type Mirror struct {
	// Repository is the counterpart consumer's repository name.
	Repository string `json:"repository"`
	// Framework is the pact framework this repository records with, ""
	// when none is declared.
	Framework string `json:"framework,omitempty"`
	// Excluded are the counterpart's operations this repository does not
	// make, by provider.
	Excluded map[string]Exclusion `json:"excluded,omitempty"`
}

// Exclusion excludes a whole provider (Reason set) or named operations
// (Operations, each with its reason).
type Exclusion struct {
	Reason     string            `json:"reason,omitempty"`
	Operations map[string]string `json:"operations,omitempty"`
}

// excludes says whether the declaration excuses operation of provider.
func (m Mirror) excludes(provider, operation string) bool {
	e, ok := m.Excluded[provider]
	if !ok {
		return false
	}
	_, named := e.Operations[operation]
	return e.Reason != "" || named
}

// PactPath is the path of one consumer's pact with one provider.
func PactPath(consumer, provider string) string {
	return "pacts/" + consumer + "_" + provider + ".json"
}

// PactPaths are every pact file c declares for repository, in declared
// order; none for nil.
func PactPaths(repository string, c *Contracts) []string {
	if c == nil {
		return nil
	}
	var paths []string
	for _, p := range c.Pacts {
		paths = append(paths, PactPath(repository, p))
	}
	return paths
}

// ReadContracts reads the contracts: of a release.yml, as qits-ci's
// CiContracts reads what the check needs: the providers of pacts: and
// mirror:. It answers nil when the file declares no contracts:, and an
// error naming the file and the key for what qits-ci refuses.
func ReadContracts(content []byte) (*Contracts, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return nil, fmt.Errorf("%s does not parse: %v", ReleasePath, err)
	}
	if len(doc.Content) == 0 {
		return nil, nil
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s: expected a mapping at the document root", ReleasePath)
	}
	section := value(root, "contracts")
	if section == nil {
		return nil, nil
	}
	if section.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s: contracts must be a mapping", ReleasePath)
	}
	c := &Contracts{}
	if pacts := value(section, "pacts"); pacts != nil {
		if pacts.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("%s: contracts.pacts must be a mapping keyed by provider repository", ReleasePath)
		}
		for i := 0; i < len(pacts.Content); i += 2 {
			p := pacts.Content[i].Value
			if !providerRule.MatchString(p) {
				return nil, fmt.Errorf("%s: contracts.pacts names provider '%s' — a provider is the provider's REPOSITORY name, ending in its role", ReleasePath, p)
			}
			c.Pacts = append(c.Pacts, p)
		}
	}
	if raw := value(section, "mirror"); raw != nil {
		m, err := mirror(raw)
		if err != nil {
			return nil, err
		}
		c.Mirror = m
	}
	return c, nil
}

// ReadMirror reads only the contracts.mirror of a release.yml, as
// ReadContracts reads it, and answers nil when none is declared. The
// release's contract docs (qits-3877) publish its exclusions without
// holding the rest of contracts: to the check's rules.
func ReadMirror(content []byte) (*Mirror, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return nil, fmt.Errorf("%s does not parse: %v", ReleasePath, err)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, nil
	}
	section := value(doc.Content[0], "contracts")
	if section == nil || section.Kind != yaml.MappingNode {
		return nil, nil
	}
	raw := value(section, "mirror")
	if raw == nil {
		return nil, nil
	}
	return mirror(raw)
}

// ExclusionRow is one exclusion of a Mirror, flattened: Operation is "*"
// when the whole provider is excluded.
type ExclusionRow struct {
	Provider  string `json:"provider"`
	Operation string `json:"operation"`
	Reason    string `json:"reason"`
}

// WholeProvider is an ExclusionRow's Operation when the provider is
// excluded whole.
const WholeProvider = "*"

// Rows are m's exclusions, sorted by provider and then operation.
func (m Mirror) Rows() []ExclusionRow {
	var rows []ExclusionRow
	for _, provider := range slices.Sorted(maps.Keys(m.Excluded)) {
		e := m.Excluded[provider]
		if e.Reason != "" {
			rows = append(rows, ExclusionRow{Provider: provider, Operation: WholeProvider, Reason: e.Reason})
		}
		for _, op := range slices.Sorted(maps.Keys(e.Operations)) {
			rows = append(rows, ExclusionRow{Provider: provider, Operation: op, Reason: e.Operations[op]})
		}
	}
	return rows
}

// mirror reads contracts.mirror, as CiContracts.mirror does.
func mirror(raw *yaml.Node) (*Mirror, error) {
	where := ReleasePath + ": contracts.mirror"
	if raw.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s must be a mapping of { repository, framework, excluded }", where)
	}
	for i := 0; i < len(raw.Content); i += 2 {
		switch k := raw.Content[i].Value; k {
		case "repository", "framework", "excluded":
		default:
			return nil, fmt.Errorf("%s has an unknown key '%s'; it takes 'repository', 'framework' and 'excluded'", where, k)
		}
	}
	m := &Mirror{}
	repo := value(raw, "repository")
	if repo == nil || repo.Kind != yaml.ScalarNode || !mirrorRule.MatchString(repo.Value) {
		got := "missing"
		if repo != nil {
			got = "'" + repo.Value + "'"
		}
		return nil, fmt.Errorf("%s.repository is %s — it is the counterpart consumer's repository name, [a-z][a-z0-9-]*", where, got)
	}
	m.Repository = repo.Value
	if fw := value(raw, "framework"); fw != nil {
		if fw.Kind != yaml.ScalarNode || strings.TrimSpace(fw.Value) == "" {
			return nil, fmt.Errorf("%s.framework must be the name of this repository's pact framework, e.g. pact-js", where)
		}
		m.Framework = strings.TrimSpace(fw.Value)
	}
	ex := value(raw, "excluded")
	if ex == nil {
		return m, nil
	}
	if ex.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s.excluded must be a mapping keyed by provider repository", where)
	}
	m.Excluded = map[string]Exclusion{}
	for i := 0; i < len(ex.Content); i += 2 {
		provider, v := ex.Content[i].Value, ex.Content[i+1]
		if !providerRule.MatchString(provider) {
			return nil, fmt.Errorf("%s.excluded names provider '%s' — a provider is the provider's REPOSITORY name, ending in its role", where, provider)
		}
		at := where + ".excluded." + provider
		if v.Kind != yaml.MappingNode {
			reason, err := reasonOf(v, at)
			if err != nil {
				return nil, err
			}
			m.Excluded[provider] = Exclusion{Reason: reason}
			continue
		}
		if len(v.Content) == 0 {
			return nil, fmt.Errorf("%s excludes no operation — give the provider a reason, or name operations", at)
		}
		ops := map[string]string{}
		for j := 0; j < len(v.Content); j += 2 {
			op := v.Content[j].Value
			if strings.TrimSpace(op) == "" {
				return nil, fmt.Errorf("%s names operation '%s' — an operation is its operationId", at, op)
			}
			reason, err := reasonOf(v.Content[j+1], at+"."+op)
			if err != nil {
				return nil, err
			}
			ops[op] = reason
		}
		m.Excluded[provider] = Exclusion{Operations: ops}
	}
	return m, nil
}

// reasonOf is an exclusion's reason: a non-blank string.
func reasonOf(n *yaml.Node, where string) (string, error) {
	if n.Kind != yaml.ScalarNode || n.Tag != "!!str" || strings.TrimSpace(n.Value) == "" {
		return "", fmt.Errorf("%s must be the reason it is excluded, a non-blank string", where)
	}
	return strings.TrimSpace(n.Value), nil
}

// value is the value of key in a mapping node, nil when absent.
func value(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

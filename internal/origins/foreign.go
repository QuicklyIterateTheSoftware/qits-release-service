package origins

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"golang.org/x/mod/modfile"
	"gopkg.in/yaml.v3"
)

// Package is one go or npm artifact that a repository of another project
// releases (qits-5177), as QITS_FOREIGN_PACKAGES carries it.
type Package struct {
	// Ecosystem is "go" or "npm".
	Ecosystem string `json:"ecosystem"`
	// Name is the module path or the package name.
	Name string `json:"name"`
	// Repository is the repository that releases it, and Project its
	// project's slug.
	Repository string `json:"repository"`
	Project    string `json:"project"`
}

// Ecosystems are the kinds of artifact the foreign set holds.
const (
	EcosystemGo  = "go"
	EcosystemNpm = "npm"
)

// Manifests are the files only the foreign-name check reads: no origin is
// in them. The lockfiles (Read) are read for names too.
var Manifests = []string{"go.mod", "go.work", "go.sum", "package.json"}

// EncodePackages is the value of QITS_FOREIGN_PACKAGES: the packages as a
// JSON array, sorted and without duplicates, "[]" when there are none.
func EncodePackages(packages []Package) (string, error) {
	sorted := append([]Package{}, packages...)
	sort.Slice(sorted, func(i, j int) bool {
		a, b := sorted[i], sorted[j]
		if a.Ecosystem != b.Ecosystem {
			return a.Ecosystem < b.Ecosystem
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		if a.Repository != b.Repository {
			return a.Repository < b.Repository
		}
		return a.Project < b.Project
	})
	out := make([]Package, 0, len(sorted))
	for i, p := range sorted {
		if i == 0 || p != sorted[i-1] {
			out = append(out, p)
		}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// ParsePackages reads the value of QITS_FOREIGN_PACKAGES: a JSON array
// whose every element is a go or npm package with a name, a repository and
// a project. Anything else is an error: the environment is wrong.
func ParsePackages(value string) ([]Package, error) {
	var packages []Package
	d := json.NewDecoder(strings.NewReader(value))
	d.DisallowUnknownFields()
	if err := d.Decode(&packages); err != nil {
		return nil, fmt.Errorf("no JSON array of packages: %w", err)
	}
	if _, err := d.Token(); err == nil {
		return nil, errors.New("no JSON array of packages: more after the first value")
	}
	if packages == nil {
		return nil, errors.New("no JSON array of packages: null")
	}
	for i, p := range packages {
		if p.Ecosystem != EcosystemGo && p.Ecosystem != EcosystemNpm {
			return nil, fmt.Errorf("package %d: the ecosystem %q is not go or npm", i, p.Ecosystem)
		}
		if strings.TrimSpace(p.Name) == "" || strings.TrimSpace(p.Repository) == "" || strings.TrimSpace(p.Project) == "" {
			return nil, fmt.Errorf("package %d: no name, repository or project", i)
		}
	}
	return packages, nil
}

// foreignNames are the foreign set by what a file would name.
type foreignNames struct {
	// prefixes are the platform's module prefixes, each with its slash:
	// qits.<domain>/ and QITS_GO_MODULE_PREFIX/ (qits-4823).
	prefixes []string
	gomod    map[string]Package // by goKey
	npm      map[string]Package // by name
	// hit are the file and name pairs refused already.
	hit map[[2]string]bool
}

func newForeignNames(packages []Package, domain, goModulePrefix string) *foreignNames {
	n := &foreignNames{prefixes: []string{"qits." + domain + "/"}, gomod: map[string]Package{}, npm: map[string]Package{},
		hit: map[[2]string]bool{}}
	if goModulePrefix != "" && goModulePrefix != "qits."+domain {
		n.prefixes = append(n.prefixes, goModulePrefix+"/")
	}
	for _, p := range packages {
		switch p.Ecosystem {
		case EcosystemGo:
			n.gomod[n.goKey(p.Name)] = p
		case EcosystemNpm:
			n.npm[p.Name] = p
		}
	}
	return n
}

// goKey is a module path with a platform prefix taken off and marked, so
// that the same module matches under either prefix; any other path is
// itself.
func (n *foreignNames) goKey(module string) string {
	for _, prefix := range n.prefixes {
		if rest, ok := strings.CutPrefix(module, prefix); ok && rest != "" {
			return "\x00" + rest
		}
	}
	return module
}

// foreignHit records that the file at p names name, which pkg is.
func (c *checker) foreignHit(p, name string, pkg Package) {
	if c.names.hit[[2]string{p, name}] {
		return
	}
	c.names.hit[[2]string{p, name}] = true
	c.problems = append(c.problems, Problem{Path: p, Message: fmt.Sprintf(
		"%s names %s, which %s of the project %s releases; a repository of the project qits names no module of another project. "+
			"Write the pact from a committed copy of its golden masters (qits-integrations-golib README, contracts, \"A provider of another project\").",
		p, name, pkg.Repository, pkg.Project)})
}

func (c *checker) goModule(p, module string) {
	if pkg, ok := c.names.gomod[c.names.goKey(module)]; ok {
		c.foreignHit(p, module, pkg)
	}
}

func (c *checker) npmPackage(p, name string) {
	if pkg, ok := c.names.npm[name]; ok {
		c.foreignHit(p, name, pkg)
	}
}

// manifest reads the names of a go.mod, go.work, go.sum or package.json.
// A file that cannot be read is a refusal, as for a lockfile. One that does
// not parse names nothing a tool would fetch, as neither go nor npm uses it:
// it is passed, so a template or a test's fixture is never refused.
func (c *checker) manifest(p, name string) {
	data, err := c.readFile(p)
	if err != nil {
		c.refuse(p, "the file cannot be read, so the modules it names are unchecked: "+err.Error())
		return
	}
	c.manifests++
	switch name {
	case "go.mod":
		// Strictly first, for the replaces; laxly when that fails (a
		// directive newer than this parser), for the requires.
		f, err := modfile.Parse(p, data, nil)
		if err != nil {
			if f, err = modfile.ParseLax(p, data, nil); err != nil {
				return
			}
		}
		for _, r := range f.Require {
			c.goModule(p, r.Mod.Path)
		}
		for _, r := range f.Replace {
			c.goModule(p, r.Old.Path)
			c.goModule(p, r.New.Path)
		}
	case "go.work":
		f, err := modfile.ParseWork(p, data, nil)
		if err != nil {
			return
		}
		for _, r := range f.Replace {
			c.goModule(p, r.Old.Path)
			c.goModule(p, r.New.Path)
		}
	case "go.sum":
		s := bufio.NewScanner(bytes.NewReader(data))
		s.Buffer(nil, maxLockfile)
		for s.Scan() {
			fields := strings.Fields(s.Text())
			if len(fields) == 0 {
				continue
			}
			// The first field is the module; "/go.mod" belongs to the
			// version, but a module written with it is the same module.
			c.goModule(p, strings.TrimSuffix(fields[0], "/go.mod"))
		}
	case "package.json":
		var doc map[string]any
		if strictJSON(data, &doc) != nil {
			return
		}
		c.npmDependencyMaps(p, doc)
	}
}

// dependencyFields are the fields of a package.json, or of a lockfile
// entry, that name packages by their keys.
var dependencyFields = []string{"dependencies", "devDependencies", "optionalDependencies", "peerDependencies"}

// npmDependencyMaps reads the names in the dependency maps of a package.json
// or a lockfile entry: each key, and the target of an npm: alias.
func (c *checker) npmDependencyMaps(p string, doc map[string]any) {
	for _, field := range dependencyFields {
		deps, _ := doc[field].(map[string]any)
		for name, spec := range deps {
			c.npmPackage(p, name)
			if s, ok := spec.(string); ok {
				c.npmAlias(p, s)
			}
		}
	}
}

// npmAlias reads the target of an alias spec, npm:<name>[@<range>].
func (c *checker) npmAlias(p, spec string) {
	target, ok := strings.CutPrefix(strings.TrimSpace(spec), "npm:")
	if !ok {
		return
	}
	c.npmPackage(p, npmName(target))
}

// npmName is the name of a spec <name>[@<version>], scoped or not.
func npmName(spec string) string {
	start := 0
	if strings.HasPrefix(spec, "@") {
		start = 1
	}
	if i := strings.Index(spec[start:], "@"); i >= 0 {
		return spec[:start+i]
	}
	return spec
}

// lockfileNames reads the package names of a lockfile the origin check has
// read already, so it parses.
func (c *checker) lockfileNames(p, name string, data []byte) {
	c.manifests++
	if name == "pnpm-lock.yaml" {
		c.pnpmNames(p, data)
		return
	}
	var doc map[string]any
	if strictJSON(data, &doc) != nil {
		return
	}
	if pkgs, ok := doc["packages"].(map[string]any); ok {
		for key, entry := range pkgs {
			if i := strings.LastIndex(key, "node_modules/"); i >= 0 {
				c.npmPackage(p, key[i+len("node_modules/"):])
			}
			if e, ok := entry.(map[string]any); ok {
				c.npmLockEntry(p, e, strings.Contains(key, "node_modules/"))
			}
		}
	}
	c.npmLockDependencies(p, doc["dependencies"])
}

// npmLockEntry reads one entry: the name of an aliased one (only an
// installed entry's name is another package's), an npm: version, and its
// dependency maps.
func (c *checker) npmLockEntry(p string, e map[string]any, installed bool) {
	if n, ok := e["name"].(string); ok && installed {
		c.npmPackage(p, n)
	}
	if v, ok := e["version"].(string); ok {
		c.npmAlias(p, v)
	}
	c.npmDependencyMaps(p, e)
}

// npmLockDependencies reads lockfileVersion 1's nested dependencies.
func (c *checker) npmLockDependencies(p string, deps any) {
	m, _ := deps.(map[string]any)
	for name, entry := range m {
		c.npmPackage(p, name)
		e, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if v, ok := e["version"].(string); ok {
			c.npmAlias(p, v)
		}
		if r, ok := e["requires"].(map[string]any); ok {
			for dep, spec := range r {
				c.npmPackage(p, dep)
				if s, ok := spec.(string); ok {
					c.npmAlias(p, s)
				}
			}
		}
		c.npmLockDependencies(p, e["dependencies"])
	}
}

// pnpmSections are the top-level mappings of a pnpm-lock.yaml whose keys
// name packages, or importers whose dependency maps do. Lockfile 5's
// single project has its maps at the top.
var pnpmSections = []string{"packages", "snapshots"}

// pnpmNames reads the package names of a pnpm-lock.yaml: the keys of every
// importer's dependency maps and the target of an npm: alias specifier, and
// the package of every key of packages and snapshots.
func (c *checker) pnpmNames(p string, data []byte) {
	d := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var n yaml.Node
		if d.Decode(&n) != nil {
			return
		}
		if len(n.Content) != 1 || n.Content[0].Kind != yaml.MappingNode {
			continue
		}
		top := n.Content[0]
		c.pnpmDependencyMaps(p, top)
		if importers := mapping(top, "importers"); importers != nil {
			for i := 1; i < len(importers.Content); i += 2 {
				c.pnpmDependencyMaps(p, importers.Content[i])
			}
		}
		for _, section := range pnpmSections {
			if m := mapping(top, section); m != nil {
				for i := 0; i < len(m.Content); i += 2 {
					c.npmPackage(p, pnpmKeyName(m.Content[i].Value))
				}
			}
		}
	}
}

// pnpmDependencyMaps reads an importer's dependency maps: each key, and an
// npm: alias in its specifier (or, lockfile 5, its value).
func (c *checker) pnpmDependencyMaps(p string, importer *yaml.Node) {
	for _, field := range dependencyFields {
		deps := mapping(importer, field)
		if deps == nil {
			continue
		}
		for i := 0; i+1 < len(deps.Content); i += 2 {
			k, v := deps.Content[i], deps.Content[i+1]
			c.npmPackage(p, k.Value)
			switch v.Kind {
			case yaml.ScalarNode:
				c.npmAlias(p, v.Value)
			case yaml.MappingNode:
				c.npmAlias(p, scalar(v, "specifier"))
			}
		}
	}
	if specs := mapping(importer, "specifiers"); specs != nil {
		for i := 0; i+1 < len(specs.Content); i += 2 {
			c.npmAlias(p, specs.Content[i+1].Value)
		}
	}
}

// pnpmKeyName is the package of a packages or snapshots key: name@version
// (lockfile 6 and 9, perhaps with a leading slash and a peer suffix) or
// /name/version (lockfile 5).
func pnpmKeyName(key string) string {
	k := strings.TrimPrefix(key, "/")
	start := 0
	if strings.HasPrefix(k, "@") {
		i := strings.Index(k, "/")
		if i < 0 {
			return k
		}
		start = i + 1
	}
	if j := strings.IndexAny(k[start:], "@/("); j >= 0 {
		return k[:start+j]
	}
	return k
}

// mapping is the mapping under key in the mapping n, or nil.
func mapping(n *yaml.Node, key string) *yaml.Node {
	if v := value(n, key); v != nil && v.Kind == yaml.MappingNode {
		return v
	}
	return nil
}

// scalar is the scalar under key in the mapping n, or "".
func scalar(n *yaml.Node, key string) string {
	if v := value(n, key); v != nil && v.Kind == yaml.ScalarNode {
		return v.Value
	}
	return ""
}

func value(n *yaml.Node, key string) *yaml.Node {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

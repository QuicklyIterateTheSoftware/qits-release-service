package publish

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
)

type rawPom struct {
	XMLName      xml.Name           `xml:"project"`
	Parent       *rawPomParent      `xml:"parent"`
	GroupID      string             `xml:"groupId"`
	ArtifactID   string             `xml:"artifactId"`
	Version      string             `xml:"version"`
	Packaging    string             `xml:"packaging"`
	Name         string             `xml:"name"`
	Description  string             `xml:"description"`
	URL          string             `xml:"url"`
	Properties   rawPomProperties   `xml:"properties"`
	DepMgmt      *rawPomDepMgmt     `xml:"dependencyManagement"`
	Dependencies []rawPomDependency `xml:"dependencies>dependency"`
}

type rawPomParent struct {
	GroupID      string  `xml:"groupId"`
	ArtifactID   string  `xml:"artifactId"`
	Version      string  `xml:"version"`
	RelativePath *string `xml:"relativePath"`
}

type rawPomProperties struct {
	Entries []rawPomProp
}

type rawPomProp struct {
	Key   string
	Value string
}

func (p *rawPomProperties) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	for {
		tok, err := d.Token()
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			var val string
			if err := d.DecodeElement(&val, &t); err != nil {
				return err
			}
			p.Entries = append(p.Entries, rawPomProp{Key: t.Name.Local, Value: strings.TrimSpace(val)})
		case xml.EndElement:
			return nil
		}
	}
}

type rawPomDepMgmt struct {
	Dependencies []rawPomDependency `xml:"dependencies>dependency"`
}

type rawPomDependency struct {
	GroupID    string            `xml:"groupId"`
	ArtifactID string            `xml:"artifactId"`
	Version    string            `xml:"version"`
	Type       string            `xml:"type"`
	Classifier string            `xml:"classifier"`
	Scope      string            `xml:"scope"`
	Optional   string            `xml:"optional"`
	Exclusions []rawPomExclusion `xml:"exclusions>exclusion"`
}

type rawPomExclusion struct {
	GroupID    string `xml:"groupId"`
	ArtifactID string `xml:"artifactId"`
}

type flatPom struct {
	XMLName      xml.Name     `xml:"project"`
	Xmlns        string       `xml:"xmlns,attr"`
	XmlnsXsi     string       `xml:"xmlns:xsi,attr"`
	SchemaLoc    string       `xml:"xsi:schemaLocation,attr"`
	ModelVersion string       `xml:"modelVersion"`
	GroupID      string       `xml:"groupId"`
	ArtifactID   string       `xml:"artifactId"`
	Version      string       `xml:"version"`
	Packaging    string       `xml:"packaging,omitempty"`
	Name         string       `xml:"name,omitempty"`
	Description  string       `xml:"description,omitempty"`
	URL          string       `xml:"url,omitempty"`
	Dependencies *flatPomDeps `xml:"dependencies,omitempty"`
}

type flatPomDeps struct {
	Items []flatPomDep `xml:"dependency"`
}

type flatPomDep struct {
	GroupID    string             `xml:"groupId"`
	ArtifactID string             `xml:"artifactId"`
	Version    string             `xml:"version,omitempty"`
	Type       string             `xml:"type,omitempty"`
	Classifier string             `xml:"classifier,omitempty"`
	Scope      string             `xml:"scope,omitempty"`
	Optional   string             `xml:"optional,omitempty"`
	Exclusions *flatPomExclusions `xml:"exclusions,omitempty"`
}

type flatPomExclusions struct {
	Items []flatPomExclusion `xml:"exclusion"`
}

type flatPomExclusion struct {
	GroupID    string `xml:"groupId"`
	ArtifactID string `xml:"artifactId"`
}

func parseRawPom(data []byte) (rawPom, error) {
	var p rawPom
	d := xml.NewDecoder(bytes.NewReader(data))
	d.Strict = true
	if err := d.Decode(&p); err != nil {
		return rawPom{}, err
	}
	return p, nil
}

// PomSource reads a released pom by its coordinates from the platform's
// Maven repositories (the hosted one, then Central through the mirror):
// nil, nil when no repository holds it. The service's Bind reads the BOMs a
// module's dependencyManagement imports through it (qits-3888).
type PomSource func(group, artifact, version string) ([]byte, error)

// maxImportDepth bounds a BOM importing BOMs importing BOMs.
const maxImportDepth = 8

// managedDep is one dependencyManagement entry, as it applies to a
// dependency that names no version (or no scope, or no exclusions).
type managedDep struct {
	version    string
	scope      string
	exclusions []rawPomExclusion
}

// depKey is Maven's management key: groupId:artifactId:type:classifier.
func depKey(group, artifact, typ, classifier string) string {
	if typ == "" {
		typ = "jar"
	}
	return group + ":" + artifact + ":" + typ + ":" + classifier
}

// pomModel is a pom's chain (the pom first, then its parents) with its
// properties merged and its dependencyManagement resolved, imports and all.
type pomModel struct {
	groupID, artifactID, version, url string
	resolve                           func(string) string
	managed                           map[string]managedDep
}

// boms resolves imported BOMs through a PomSource, each once.
type boms struct {
	source PomSource
	cache  map[string]map[string]managedDep
	// skipImports resolves what the chain states and no import.
	skipImports bool
}

// hasImports says p's own dependencyManagement imports a BOM.
func hasImports(p rawPom) bool {
	if p.DepMgmt == nil {
		return false
	}
	for _, d := range p.DepMgmt.Dependencies {
		if strings.TrimSpace(d.Scope) == "import" {
			return true
		}
	}
	return false
}

// model merges chain's properties outermost-first, so a child overrides
// its parent, and resolves its dependencyManagement: the entries the chain
// states (a child's over its parent's), then each imported BOM's entries
// that are not there yet, in Maven's order (the pom's imports, then its
// parent's; the first import that names a key wins).
func (b *boms) model(chain []rawPom, depth int) (pomModel, error) {
	props := map[string]string{}
	var m pomModel
	for i := len(chain) - 1; i >= 0; i-- {
		p := chain[i]
		if g := strings.TrimSpace(p.GroupID); g != "" {
			m.groupID = g
		} else if p.Parent != nil && strings.TrimSpace(p.Parent.GroupID) != "" && m.groupID == "" {
			m.groupID = strings.TrimSpace(p.Parent.GroupID)
		}
		if v := strings.TrimSpace(p.Version); v != "" {
			m.version = v
		} else if p.Parent != nil && strings.TrimSpace(p.Parent.Version) != "" && m.version == "" {
			m.version = strings.TrimSpace(p.Parent.Version)
		}
		if u := strings.TrimSpace(p.URL); u != "" {
			m.url = u
		}
		for _, e := range p.Properties.Entries {
			props[e.Key] = e.Value
		}
	}
	child := chain[0]
	m.artifactID = strings.TrimSpace(child.ArtifactID)
	props["project.groupId"] = m.groupID
	props["project.artifactId"] = m.artifactID
	props["project.version"] = m.version
	props["pom.groupId"] = m.groupID
	props["pom.artifactId"] = m.artifactID
	props["pom.version"] = m.version
	if child.Parent != nil {
		if pg := strings.TrimSpace(child.Parent.GroupID); pg != "" {
			props["project.parent.groupId"] = pg
		}
		if pa := strings.TrimSpace(child.Parent.ArtifactID); pa != "" {
			props["project.parent.artifactId"] = pa
		}
		if pv := strings.TrimSpace(child.Parent.Version); pv != "" {
			props["project.parent.version"] = pv
		}
	}
	m.resolve = func(s string) string {
		s = strings.TrimSpace(s)
		for range 16 {
			next := interpolatePomProps(s, props)
			if next == s {
				break
			}
			s = next
		}
		return s
	}
	m.groupID, m.artifactID, m.version, m.url = m.resolve(m.groupID), m.resolve(m.artifactID), m.resolve(m.version), m.resolve(m.url)

	m.managed = map[string]managedDep{}
	var imports [][3]string
	for i := len(chain) - 1; i >= 0; i-- {
		dm := chain[i].DepMgmt
		if dm == nil {
			continue
		}
		for _, d := range dm.Dependencies {
			dg, da, dv := m.resolve(d.GroupID), m.resolve(d.ArtifactID), m.resolve(d.Version)
			if m.resolve(d.Scope) == "import" {
				continue
			}
			var ex []rawPomExclusion
			for _, e := range d.Exclusions {
				ex = append(ex, rawPomExclusion{GroupID: m.resolve(e.GroupID), ArtifactID: m.resolve(e.ArtifactID)})
			}
			m.managed[depKey(dg, da, m.resolve(d.Type), m.resolve(d.Classifier))] = managedDep{version: dv, scope: m.resolve(d.Scope), exclusions: ex}
		}
	}
	for i := 0; i < len(chain) && !b.skipImports; i++ {
		dm := chain[i].DepMgmt
		if dm == nil {
			continue
		}
		for _, d := range dm.Dependencies {
			if m.resolve(d.Scope) == "import" {
				imports = append(imports, [3]string{m.resolve(d.GroupID), m.resolve(d.ArtifactID), m.resolve(d.Version)})
			}
		}
	}
	for _, imp := range imports {
		got, err := b.bom(imp[0], imp[1], imp[2], depth+1)
		if err != nil {
			return m, err
		}
		for k, v := range got {
			if _, ok := m.managed[k]; !ok {
				m.managed[k] = v
			}
		}
	}
	return m, nil
}

// bom is the dependencyManagement of the released BOM g:a:v, with its own
// parents' and imports'.
func (b *boms) bom(g, a, v string, depth int) (map[string]managedDep, error) {
	coords := g + ":" + a + ":" + v
	if got, ok := b.cache[coords]; ok {
		return got, nil
	}
	if depth > maxImportDepth {
		return nil, fmt.Errorf("the BOM %s imports BOMs more than %d deep", coords, maxImportDepth)
	}
	if b.source == nil {
		return nil, fmt.Errorf("the BOM %s is imported, and nothing here reads a Maven repository to resolve it", coords)
	}
	if g == "" || a == "" || v == "" || strings.Contains(coords, "${") {
		return nil, fmt.Errorf("an imported BOM names no coordinates it can be read by (%s)", coords)
	}
	chain, err := b.remoteChain(g, a, v, nil)
	if err != nil {
		return nil, fmt.Errorf("the BOM %s: %v", coords, err)
	}
	m, err := b.model(chain, depth)
	if err != nil {
		return nil, err
	}
	if b.cache == nil {
		b.cache = map[string]map[string]managedDep{}
	}
	b.cache[coords] = m.managed
	return m.managed, nil
}

// remoteChain appends the released pom g:a:v and its parents to chain.
func (b *boms) remoteChain(g, a, v string, chain []rawPom) ([]rawPom, error) {
	cur := [3]string{g, a, v}
	for n := 0; n < 16; n++ {
		raw, err := b.source(cur[0], cur[1], cur[2])
		if err != nil {
			return nil, err
		}
		if raw == nil {
			return nil, fmt.Errorf("no Maven repository holds %s:%s:%s", cur[0], cur[1], cur[2])
		}
		p, err := parseRawPom(raw)
		if err != nil {
			return nil, fmt.Errorf("the pom of %s:%s:%s: %v", cur[0], cur[1], cur[2], err)
		}
		chain = append(chain, p)
		if p.Parent == nil {
			return chain, nil
		}
		cur = [3]string{strings.TrimSpace(p.Parent.GroupID), strings.TrimSpace(p.Parent.ArtifactID), strings.TrimSpace(p.Parent.Version)}
	}
	return chain, nil
}

// flattenMavenPom produces the published POM bytes for a Maven module at
// modPath. When the module has no local <parent> inside the repository, it
// returns the raw pom.xml bytes unchanged. When it inherits from a local
// reactor parent, it merges properties and dependencyManagement along the
// local parent chain — and the BOMs it imports, read through boms
// (qits-3888) — drops test/system/import dependencies, resolves
// placeholders, and emits a standalone POM with no <parent> so consumers
// resolve the artifact without requiring the unpublished reactor parent.
//
// Either way it refuses a pom that would leave a published dependency with
// no version: Maven rejects such a pom and drops every transitive
// dependency of the artifact, so each consumer breaks (qits-3888).
//
// Bind (against the git tag) calls this, and records the bytes in the
// manifest; stage writes those bytes, so the staged POM is the tag's.
func flattenMavenPom(read func(string) ([]byte, error), modPath string, source PomSource) ([]byte, error) {
	pomPath := path.Join(modPath, "pom.xml")
	rawBytes, err := read(pomPath)
	if err != nil {
		return nil, err
	}
	if rawBytes == nil {
		return nil, fmt.Errorf("the tag holds no %s", pomPath)
	}
	child, err := parseRawPom(rawBytes)
	if err != nil {
		// Leave malformed XML for checkMaven to refuse with its standard message.
		return rawBytes, nil
	}
	b := &boms{source: source}
	if child.Parent == nil {
		// A standalone pom is published as it is; its own
		// dependencyManagement must supply what its dependencies omit. The
		// BOMs it imports are read only when what it states falls short.
		m, err := (&boms{skipImports: true}).model([]rawPom{child}, 0)
		if err == nil {
			if _, err = flatDependencies(child, m, pomPath); err != nil && hasImports(child) {
				if m, err = b.model([]rawPom{child}, 0); err != nil {
					return nil, fmt.Errorf("%s: %v", pomPath, err)
				}
				_, err = flatDependencies(child, m, pomPath)
			}
		}
		if err != nil {
			return nil, err
		}
		return rawBytes, nil
	}
	// Walk local parent chain (child -> parent -> grandparent ...).
	chain := []rawPom{child}
	curDir := modPath
	visited := map[string]bool{pomPath: true}
	for len(chain) < 16 {
		top := chain[len(chain)-1]
		if top.Parent == nil {
			break
		}
		rel := "../pom.xml"
		if top.Parent.RelativePath != nil {
			rel = strings.TrimSpace(*top.Parent.RelativePath)
		}
		if rel == "" {
			break
		}
		parentPath := path.Clean(path.Join(curDir, rel))
		if parentPath == "." || strings.HasPrefix(parentPath, "../") || parentPath == ".." {
			break
		}
		if visited[parentPath] {
			break
		}
		pb, err := read(parentPath)
		if err != nil {
			return nil, err
		}
		if pb == nil {
			break
		}
		p, err := parseRawPom(pb)
		if err != nil {
			return nil, fmt.Errorf("parent %s: %v", parentPath, err)
		}
		visited[parentPath] = true
		chain = append(chain, p)
		curDir = path.Dir(parentPath)
	}
	if len(chain) == 1 {
		// Parent is not a local reactor POM: it is published, and it
		// supplies what the module omits. Keep the raw POM untouched.
		return rawBytes, nil
	}
	if top := chain[len(chain)-1].Parent; top != nil && b.source != nil {
		// The reactor parent inherits from a released pom (a framework's
		// parent): its properties and dependencyManagement apply too.
		if chain, err = b.remoteChain(strings.TrimSpace(top.GroupID), strings.TrimSpace(top.ArtifactID), strings.TrimSpace(top.Version), chain); err != nil {
			return nil, fmt.Errorf("%s: the reactor parent's parent: %v", pomPath, err)
		}
	}

	m, err := b.model(chain, 0)
	if err != nil {
		return nil, fmt.Errorf("%s: %v", pomPath, err)
	}
	deps, err := flatDependencies(child, m, pomPath)
	if err != nil {
		return nil, err
	}
	packaging := m.resolve(child.Packaging)
	if packaging == "jar" {
		packaging = ""
	}
	out := flatPom{
		Xmlns:        "http://maven.apache.org/POM/4.0.0",
		XmlnsXsi:     "http://www.w3.org/2001/XMLSchema-instance",
		SchemaLoc:    "http://maven.apache.org/POM/4.0.0 https://maven.apache.org/xsd/maven-4.0.0.xsd",
		ModelVersion: "4.0.0",
		GroupID:      m.groupID,
		ArtifactID:   m.artifactID,
		Version:      m.version,
		Packaging:    packaging,
		Name:         m.resolve(child.Name),
		Description:  m.resolve(child.Description),
		URL:          m.url,
	}
	if len(deps) > 0 {
		out.Dependencies = &flatPomDeps{Items: deps}
	}
	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	enc := xml.NewEncoder(&buf)
	enc.Indent("", "  ")
	if err := enc.Encode(out); err != nil {
		return nil, err
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

// flatDependencies are child's published dependencies (compile, runtime,
// provided) with m's management applied as Maven applies it: the managed
// version and scope where the dependency states none, the managed
// exclusions where it states none. A dependency left with no version, or
// with a placeholder nothing defines, is an error naming every one.
func flatDependencies(child rawPom, m pomModel, pomPath string) ([]flatPomDep, error) {
	var deps []flatPomDep
	var missing []string
	for _, d := range child.Dependencies {
		dg, da := m.resolve(d.GroupID), m.resolve(d.ArtifactID)
		dtype, classifier := m.resolve(d.Type), m.resolve(d.Classifier)
		managed := m.managed[depKey(dg, da, dtype, classifier)]
		scope := m.resolve(d.Scope)
		if scope == "" {
			scope = managed.scope
		}
		if scope != "" && scope != "compile" && scope != "runtime" && scope != "provided" {
			continue
		}
		dv := m.resolve(d.Version)
		if dv == "" {
			dv = managed.version
		}
		if dv == "" || strings.Contains(dv, "${") {
			missing = append(missing, dg+":"+da+" ("+map[bool]string{true: "no version", false: dv}[dv == ""]+")")
			continue
		}
		if dtype == "jar" {
			dtype = ""
		}
		if scope == "compile" {
			scope = ""
		}
		opt := m.resolve(d.Optional)
		if opt != "true" {
			opt = ""
		}
		fd := flatPomDep{
			GroupID:    dg,
			ArtifactID: da,
			Version:    dv,
			Type:       dtype,
			Classifier: classifier,
			Scope:      scope,
			Optional:   opt,
		}
		ex := d.Exclusions
		if len(ex) == 0 {
			ex = managed.exclusions
		}
		if len(ex) > 0 {
			var items []flatPomExclusion
			for _, e := range ex {
				items = append(items, flatPomExclusion{GroupID: m.resolve(e.GroupID), ArtifactID: m.resolve(e.ArtifactID)})
			}
			fd.Exclusions = &flatPomExclusions{Items: items}
		}
		deps = append(deps, fd)
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("%s: no version resolves for %s — neither the pom, its reactor parents' dependencyManagement nor a BOM they import names one, "+
			"and Maven rejects a published pom with a versionless dependency, so qits-release does not publish it", pomPath, strings.Join(missing, ", "))
	}
	return deps, nil
}

func interpolatePomProps(s string, props map[string]string) string {
	if !strings.Contains(s, "${") {
		return s
	}
	var out strings.Builder
	for i := 0; i < len(s); {
		if i+2 < len(s) && s[i] == '$' && s[i+1] == '{' {
			end := strings.IndexByte(s[i+2:], '}')
			if end > 0 {
				key := s[i+2 : i+2+end]
				if val, ok := props[key]; ok {
					out.WriteString(val)
					i += 2 + end + 1
					continue
				}
			}
		}
		out.WriteByte(s[i])
		i++
	}
	return out.String()
}

// readRegularMaybe reads a regular file from root, returning (nil, nil) when
// the path does not exist.
func readRegularMaybe(wt *os.Root, name string, max int64) ([]byte, error) {
	if _, err := wt.Lstat(name); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return readRegular(wt, name, max)
}

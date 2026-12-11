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
	XMLName      xml.Name            `xml:"project"`
	Parent       *rawPomParent       `xml:"parent"`
	GroupID      string              `xml:"groupId"`
	ArtifactID   string              `xml:"artifactId"`
	Version      string              `xml:"version"`
	Packaging    string              `xml:"packaging"`
	Name         string              `xml:"name"`
	Description  string              `xml:"description"`
	URL          string              `xml:"url"`
	Properties   rawPomProperties    `xml:"properties"`
	DepMgmt      *rawPomDepMgmt      `xml:"dependencyManagement"`
	Dependencies []rawPomDependency  `xml:"dependencies>dependency"`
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
	GroupID    string             `xml:"groupId"`
	ArtifactID string             `xml:"artifactId"`
	Version    string             `xml:"version"`
	Type       string             `xml:"type"`
	Classifier string             `xml:"classifier"`
	Scope      string             `xml:"scope"`
	Optional   string             `xml:"optional"`
	Exclusions []rawPomExclusion  `xml:"exclusions>exclusion"`
}

type rawPomExclusion struct {
	GroupID    string `xml:"groupId"`
	ArtifactID string `xml:"artifactId"`
}

type flatPom struct {
	XMLName      xml.Name         `xml:"project"`
	Xmlns        string           `xml:"xmlns,attr"`
	XmlnsXsi     string           `xml:"xmlns:xsi,attr"`
	SchemaLoc    string           `xml:"xsi:schemaLocation,attr"`
	ModelVersion string           `xml:"modelVersion"`
	GroupID      string           `xml:"groupId"`
	ArtifactID   string           `xml:"artifactId"`
	Version      string           `xml:"version"`
	Packaging    string           `xml:"packaging,omitempty"`
	Name         string           `xml:"name,omitempty"`
	Description  string           `xml:"description,omitempty"`
	URL          string           `xml:"url,omitempty"`
	Dependencies *flatPomDeps     `xml:"dependencies,omitempty"`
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

// flattenMavenPom produces the published POM bytes for a Maven module at
// modPath. When the module has no local <parent> inside the repository, it
// returns the raw pom.xml bytes unchanged. When it inherits from a local
// reactor parent, it merges properties and dependencyManagement along the
// local parent chain, drops test/system/import dependencies, resolves
// placeholders, and emits a standalone POM with no <parent> so consumers
// resolve the artifact without requiring the unpublished reactor parent.
//
// Both Bind (against the git tag) and stage (against the worktree) call this
// exact function, so the staged POM digest always matches the tag binding.
func flattenMavenPom(read func(string) ([]byte, error), modPath string) ([]byte, error) {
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
	if child.Parent == nil {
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
		// Parent is not a local reactor POM; keep the raw POM untouched.
		return rawBytes, nil
	}

	// Merge properties and coordinates outermost-first so child overrides parent.
	props := map[string]string{}
	var groupID, version, url string
	for i := len(chain) - 1; i >= 0; i-- {
		m := chain[i]
		if g := strings.TrimSpace(m.GroupID); g != "" {
			groupID = g
		} else if m.Parent != nil && strings.TrimSpace(m.Parent.GroupID) != "" && groupID == "" {
			groupID = strings.TrimSpace(m.Parent.GroupID)
		}
		if v := strings.TrimSpace(m.Version); v != "" {
			version = v
		} else if m.Parent != nil && strings.TrimSpace(m.Parent.Version) != "" && version == "" {
			version = strings.TrimSpace(m.Parent.Version)
		}
		if u := strings.TrimSpace(m.URL); u != "" {
			url = u
		}
		for _, e := range m.Properties.Entries {
			props[e.Key] = e.Value
		}
	}
	artifactID := strings.TrimSpace(child.ArtifactID)
	props["project.groupId"] = groupID
	props["project.artifactId"] = artifactID
	props["project.version"] = version
	props["pom.groupId"] = groupID
	props["pom.artifactId"] = artifactID
	props["pom.version"] = version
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
	resolve := func(s string) string {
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

	groupID = resolve(groupID)
	artifactID = resolve(artifactID)
	version = resolve(version)
	url = resolve(url)
	name := resolve(child.Name)
	description := resolve(child.Description)
	packaging := resolve(child.Packaging)
	if packaging == "jar" {
		packaging = ""
	}

	// Collect dependencyManagement outermost-first (child overrides parent).
	managed := map[string]string{}
	for i := len(chain) - 1; i >= 0; i-- {
		dm := chain[i].DepMgmt
		if dm == nil {
			continue
		}
		for _, d := range dm.Dependencies {
			dg := resolve(d.GroupID)
			da := resolve(d.ArtifactID)
			dv := resolve(d.Version)
			if dg != "" && da != "" && dv != "" {
				managed[dg+":"+da] = dv
			}
		}
	}

	// Filter dependencies to published scopes (compile/empty, runtime, provided).
	var deps []flatPomDep
	for _, d := range child.Dependencies {
		scope := resolve(d.Scope)
		if scope != "" && scope != "compile" && scope != "runtime" && scope != "provided" {
			continue
		}
		dg := resolve(d.GroupID)
		da := resolve(d.ArtifactID)
		dv := resolve(d.Version)
		if dv == "" {
			dv = managed[dg+":"+da]
		}
		dtype := resolve(d.Type)
		if dtype == "jar" {
			dtype = ""
		}
		if scope == "compile" {
			scope = ""
		}
		opt := resolve(d.Optional)
		if opt != "true" {
			opt = ""
		}
		fd := flatPomDep{
			GroupID:    dg,
			ArtifactID: da,
			Version:    dv,
			Type:       dtype,
			Classifier: resolve(d.Classifier),
			Scope:      scope,
			Optional:   opt,
		}
		if len(d.Exclusions) > 0 {
			var ex []flatPomExclusion
			for _, e := range d.Exclusions {
				ex = append(ex, flatPomExclusion{
					GroupID:    resolve(e.GroupID),
					ArtifactID: resolve(e.ArtifactID),
				})
			}
			fd.Exclusions = &flatPomExclusions{Items: ex}
		}
		deps = append(deps, fd)
	}

	out := flatPom{
		Xmlns:        "http://maven.apache.org/POM/4.0.0",
		XmlnsXsi:     "http://www.w3.org/2001/XMLSchema-instance",
		SchemaLoc:    "http://maven.apache.org/POM/4.0.0 https://maven.apache.org/xsd/maven-4.0.0.xsd",
		ModelVersion: "4.0.0",
		GroupID:      groupID,
		ArtifactID:   artifactID,
		Version:      version,
		Packaging:    packaging,
		Name:         name,
		Description:  description,
		URL:          url,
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

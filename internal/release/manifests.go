package release

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/strict"
)

// The manifest version bump of a release (Java ManifestVersionBump.java),
// decided here in Go on the fold's files as the githost serves them: the
// release commit holds these edits and nothing else. Each edit splices the
// new version into the span the parser found, so the rest of the file
// stays byte for byte.
//
// Only the root decides: pom.xml makes it Maven, package.json npm, both
// both. A fold with neither has no edit, and the fold itself is tagged.

// versionRule is a version a manifest may carry (Java ManifestVersionBump).
var versionRule = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)

// npmProject is a workspace project's package.json (Java: projects/*/package.json).
var npmProject = regexp.MustCompile(`^projects/[^/]+/package\.json$`)

// ErrManifest is a manifest that cannot be stamped: the release is refused,
// and trying again does not help.
var ErrManifest = errors.New("the manifests could not be stamped")

func manifestErr(file, format string, args ...any) error {
	return fmt.Errorf("%w: %s: %s", ErrManifest, file, fmt.Sprintf(format, args...))
}

// Bump answers the files the release commit changes, each with its new
// content: the fold's manifests at version. paths is the fold's tree; read
// answers a file of the fold.
func Bump(paths []string, read func(string) ([]byte, error), version string) (map[string][]byte, error) {
	if !versionRule.MatchString(version) {
		return nil, manifestErr("version", "%q is not a version a manifest may carry", version)
	}
	out := map[string][]byte{}
	if slices.Contains(paths, "pom.xml") {
		if err := bumpMaven(paths, read, version, out); err != nil {
			return nil, err
		}
	}
	if slices.Contains(paths, "package.json") {
		if err := bumpNpm(paths, read, version, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// span is a byte range of a file whose text becomes the version.
type span struct{ from, to int64 }

// splice puts with into content at each span, which must not overlap.
func splice(content []byte, spans []span, with string) []byte {
	slices.SortFunc(spans, func(a, b span) int { return int(a.from - b.from) })
	var b bytes.Buffer
	at := int64(0)
	for _, s := range spans {
		b.Write(content[at:s.from])
		b.WriteString(with)
		at = s.to
	}
	b.Write(content[at:])
	return b.Bytes()
}

// pom is what the bump reads of one pom: its coordinates and the spans of
// the versions it may rewrite.
type pom struct {
	file              string
	groupID, artifact string
	parentGroup       string
	parentArtifact    string
	modules           []string
	own               *versionAt
	parent            *versionAt
	deps              []dependency
}

type versionAt struct {
	text string
	at   span
}

type dependency struct {
	groupID, artifact string
	version           *versionAt
}

// readPom reads a pom with a strict XML decoder. Only elements directly
// under <project> (and <parent>, <dependencies>, <dependencyManagement>)
// count, as Maven reads them.
func readPom(file string, content []byte) (pom, error) {
	p := pom{file: file}
	d := xml.NewDecoder(bytes.NewReader(content))
	d.Strict = true
	var stack []string
	var dep *dependency
	var text strings.Builder
	var textFrom int64
	for {
		start := d.InputOffset()
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return p, manifestErr(file, "it is not well-formed XML: %v", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			stack = append(stack, t.Name.Local)
			text.Reset()
			textFrom = d.InputOffset()
			if strings.Join(stack, "/") == "project/dependencies/dependency" || strings.Join(stack, "/") == "project/dependencyManagement/dependencies/dependency" {
				dep = &dependency{}
			}
		case xml.CharData:
			text.Write(t)
		case xml.Comment, xml.ProcInst, xml.Directive:
			if len(stack) > 0 && stack[len(stack)-1] == "version" {
				return p, manifestErr(file, "a <version> holds a comment or an instruction")
			}
		case xml.EndElement:
			where := strings.Join(stack, "/")
			value := strings.TrimSpace(text.String())
			at := span{textFrom, start}
			switch where {
			case "project/groupId":
				p.groupID = value
			case "project/artifactId":
				p.artifact = value
			case "project/version":
				p.own = &versionAt{value, at}
			case "project/parent/groupId":
				p.parentGroup = value
			case "project/parent/artifactId":
				p.parentArtifact = value
			case "project/parent/version":
				p.parent = &versionAt{value, at}
			case "project/modules/module":
				p.modules = append(p.modules, value)
			}
			if dep != nil {
				switch t.Name.Local {
				case "groupId":
					dep.groupID = value
				case "artifactId":
					dep.artifact = value
				case "version":
					dep.version = &versionAt{value, at}
				case "dependency":
					p.deps = append(p.deps, *dep)
					dep = nil
				}
			}
			stack = stack[:len(stack)-1]
			text.Reset()
		}
		_ = start
	}
	if p.artifact == "" {
		return p, manifestErr(file, "it names no <artifactId>")
	}
	if p.groupID == "" {
		p.groupID = p.parentGroup
	}
	return p, nil
}

// bumpMaven walks the reactor from the root pom by its <module>s, breadth
// first (never by the tree listing), and stamps each pom's own version,
// its parent's when the parent is in the reactor, and every literal
// dependency version that names a reactor module.
func bumpMaven(paths []string, read func(string) ([]byte, error), version string, out map[string][]byte) error {
	var poms []pom
	seen := map[string]bool{}
	queue := []string{"pom.xml"}
	for len(queue) > 0 {
		file := queue[0]
		queue = queue[1:]
		if seen[file] {
			continue
		}
		seen[file] = true
		if !slices.Contains(paths, file) {
			return manifestErr(file, "the reactor names this module, and the fold has no such pom")
		}
		content, err := read(file)
		if err != nil {
			return fmt.Errorf("reading %s: %w", file, err)
		}
		p, err := readPom(file, content)
		if err != nil {
			return err
		}
		poms = append(poms, p)
		for _, m := range p.modules {
			next, err := modulePom(file, m)
			if err != nil {
				return err
			}
			queue = append(queue, next)
		}
	}
	reactor := map[string]bool{}
	for _, p := range poms {
		reactor[p.groupID+":"+p.artifact] = true
	}
	stamped := 0
	for _, p := range poms {
		var spans []span
		add := func(v *versionAt) {
			if v != nil && !strings.HasPrefix(v.text, "${") {
				spans = append(spans, v.at)
			}
		}
		add(p.own)
		if p.parent != nil && reactor[p.parentGroup+":"+p.parentArtifact] {
			add(p.parent)
		}
		for _, d := range p.deps {
			group := d.groupID
			if group == "" || strings.HasPrefix(group, "${") || group == p.parentGroup {
				group = p.groupID
			}
			if reactor[group+":"+d.artifact] || reactor[p.parentGroup+":"+d.artifact] && d.groupID == "" {
				add(d.version)
			}
		}
		if len(spans) == 0 {
			continue
		}
		content, err := read(p.file)
		if err != nil {
			return fmt.Errorf("reading %s: %w", p.file, err)
		}
		out[p.file] = splice(content, spans, version)
		stamped += len(spans)
	}
	if stamped == 0 {
		return manifestErr("pom.xml", "the reactor holds no version to stamp")
	}
	return nil
}

// modulePom is the pom a <module> of the pom at file names: a directory
// holding pom.xml, or a pom file. One that leaves the repository is refused.
func modulePom(file, module string) (string, error) {
	if module == "" || strings.ContainsAny(module, "\\\x00") || strings.HasPrefix(module, "/") {
		return "", manifestErr(file, "the module %q is not a path in this repository", module)
	}
	joined := path.Join(path.Dir(file), module)
	if joined == ".." || strings.HasPrefix(joined, "../") {
		return "", manifestErr(file, "the module %q leaves the repository", module)
	}
	if !strings.HasSuffix(joined, ".xml") {
		joined = path.Join(joined, "pom.xml")
	}
	return joined, nil
}

// bumpNpm stamps package.json's version, package-lock.json's version and
// its root package's, and every workspace project's package.json.
func bumpNpm(paths []string, read func(string) ([]byte, error), version string, out map[string][]byte) error {
	quoted, _ := json.Marshal(version)
	files := []string{"package.json"}
	for _, p := range paths {
		if npmProject.MatchString(p) {
			files = append(files, p)
		}
	}
	slices.Sort(files[1:])
	if slices.Contains(paths, "package-lock.json") {
		files = append(files, "package-lock.json")
	}
	for _, file := range files {
		content, err := read(file)
		if err != nil {
			return fmt.Errorf("reading %s: %w", file, err)
		}
		want := [][]string{{"version"}}
		if file == "package-lock.json" {
			want = append(want, []string{"packages", "", "version"})
		}
		var spans []span
		for _, at := range want {
			s, err := jsonString(content, at)
			if err != nil {
				return manifestErr(file, "%v", err)
			}
			spans = append(spans, s)
		}
		out[file] = splice(content, spans, string(quoted))
	}
	return nil
}

// jsonString finds the span of the string value at the key path, quotes
// included. The document must be one JSON object; a key twice on the path
// or a value that is not a string is refused.
func jsonString(content []byte, keys []string) (span, error) {
	if err := strict.JSON(content); err != nil {
		return span{}, err
	}
	d := json.NewDecoder(bytes.NewReader(content))
	var found *span
	var walk func(depth int) error
	walk = func(depth int) error {
		tok, err := d.Token()
		if err != nil {
			return fmt.Errorf("it is not JSON: %v", err)
		}
		delim, ok := tok.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '[':
			for d.More() {
				if err := walk(-1); err != nil {
					return err
				}
			}
		case '{':
			for d.More() {
				k, err := d.Token()
				if err != nil {
					return fmt.Errorf("it is not JSON: %v", err)
				}
				key, _ := k.(string)
				onPath := depth >= 0 && depth < len(keys) && key == keys[depth]
				if onPath && depth == len(keys)-1 {
					from := d.InputOffset()
					v, err := d.Token()
					if err != nil {
						return fmt.Errorf("it is not JSON: %v", err)
					}
					if _, ok := v.(string); !ok {
						return fmt.Errorf("%s is not a string", strings.Join(keys, "/"))
					}
					if found != nil {
						return fmt.Errorf("it names %s twice", strings.Join(keys, "/"))
					}
					to := d.InputOffset()
					from += int64(bytes.IndexByte(content[from:to], '"'))
					found = &span{from, to}
					continue
				}
				next := -1
				if onPath {
					next = depth + 1
				}
				if err := walk(next); err != nil {
					return err
				}
			}
		}
		_, err = d.Token()
		if err != nil {
			return fmt.Errorf("it is not JSON: %v", err)
		}
		return nil
	}
	if err := walk(0); err != nil {
		return span{}, err
	}
	if _, err := d.Token(); err != io.EOF {
		return span{}, fmt.Errorf("it holds more than one JSON value")
	}
	if found == nil {
		return span{}, fmt.Errorf("it has no %s", strings.Join(keys, "/"))
	}
	return *found, nil
}

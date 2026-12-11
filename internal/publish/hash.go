package publish

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"unicode/utf16"

	"qits.wohlben.eu/qits-release-service/internal/strict"
)

// The content hash of a package (the qits CLI's ContentHash, HashManifest,
// MavenContentHash, NpmContentHash, GoContentHash and SbomCanonical, in
// platform-access-commands/…/cli/access/publish), so that "publish only if
// changed" (owner ruling 2026-10-09) compares with what the Java flow
// recorded in qits-artifacts' ledger. A package publishes when its hash
// differs from the newest version's.
//
// Not ported: --include (no entry declares it here; an entry with include:
// or link: is refused before the hash) and the reactor's bundled and
// linked siblings (the same refusal makes the reactor empty).

// HashPrefix is a content hash's version and algorithm.
const HashPrefix = "v1:sha256:"

// hashManifest is HashManifest.
type hashManifest struct {
	kind  string
	files [][2]string
	sbom  []string
}

func (m *hashManifest) file(path string, content []byte) error {
	if strings.ContainsAny(path, "\t\n\r\x00") {
		return fmt.Errorf("the entry %q carries a tab, a line break or a NUL, which the content hash refuses", path)
	}
	sum := sha256.Sum256(content)
	m.files = append(m.files, [2]string{path, hex.EncodeToString(sum[:])})
	return nil
}

// text is HashManifest.text: the file lines ordered by path, then by line,
// in UTF-8 byte order; the SBOM's lines a sorted set.
func (m *hashManifest) text() string {
	lines := map[string]bool{}
	for _, f := range m.files {
		lines["f\t"+f[1]+"\t"+f[0]] = true
	}
	var sorted []string
	for l := range lines {
		sorted = append(sorted, l)
	}
	pathOf := func(l string) string { return l[strings.IndexByte(l[2:], '\t')+3:] }
	sort.Slice(sorted, func(i, j int) bool {
		a, b := pathOf(sorted[i]), pathOf(sorted[j])
		if a != b {
			return a < b
		}
		return sorted[i] < sorted[j]
	})
	var b strings.Builder
	b.WriteString("qits-content-hash\tv1\n")
	b.WriteString("type\t" + m.kind + "\n")
	for _, l := range sorted {
		b.WriteString(l + "\n")
	}
	kind := "none"
	if m.sbom != nil {
		kind = "cyclonedx"
	}
	b.WriteString("s\t" + kind + "\n")
	set := slices.Compact(slices.Sorted(slices.Values(m.sbom)))
	for _, l := range set {
		b.WriteString(l + "\n")
	}
	return b.String()
}

func (m *hashManifest) value() string {
	sum := sha256.Sum256([]byte(m.text()))
	return HashPrefix + hex.EncodeToString(sum[:])
}

// entry is one entry of an archive.
type entry struct {
	name string
	dir  bool
	data []byte
}

// MavenHash is MavenContentHash: every jar entry but directories,
// META-INF/MANIFEST.MF and META-INF/maven/**, and the SBOM.
func MavenHash(jar []entry, sbom []byte) (string, error) {
	return MavenHashWithOptions(jar, sbom, nil, nil)
}

// MavenHashWithOptions is MavenHash with optional include: glob filtering and
// linked reactor sibling version overrides for SBOM canonicalization.
func MavenHashWithOptions(jar []entry, sbom []byte, includes []string, linked map[string]string) (string, error) {
	m := &hashManifest{kind: "maven"}
	matched := 0
	for _, e := range jar {
		if strings.HasSuffix(e.name, "/") || e.name == "META-INF/MANIFEST.MF" || strings.HasPrefix(e.name, "META-INF/maven/") {
			continue
		}
		if !matchesAnyInclude(includes, e.name) {
			continue
		}
		matched++
		if err := m.file(e.name, e.data); err != nil {
			return "", err
		}
	}
	if len(includes) > 0 && matched == 0 {
		return "", errors.New("maven include: globs matched no jar entry")
	}
	return withSbomLinked(m, sbom, linked)
}

// GoHash is GoContentHash: every file of the module zip, its path past the
// module@version/ prefix, and the SBOM.
func GoHash(zip []entry, sbom []byte) (string, error) {
	m := &hashManifest{kind: "go"}
	for _, e := range zip {
		if e.dir {
			continue
		}
		name := e.name
		if at := strings.IndexByte(name, '@'); at >= 0 {
			if slash := strings.IndexByte(name[at:], '/'); slash >= 0 {
				name = name[at+slash+1:]
			}
		}
		if err := m.file(name, e.data); err != nil {
			return "", err
		}
	}
	return withSbom(m, sbom)
}

// NpmHash is NpmContentHash: every regular file of the tarball past its
// first segment, package.json without its version and canonical, and the
// SBOM.
func NpmHash(tgz []entry, sbom []byte) (string, error) {
	return NpmHashWithOptions(tgz, sbom, nil)
}

// NpmHashWithOptions is NpmHash with optional include: glob filtering.
func NpmHashWithOptions(tgz []entry, sbom []byte, includes []string) (string, error) {
	m := &hashManifest{kind: "npm"}
	matched := 0
	for _, e := range tgz {
		name := e.name
		if slash := strings.IndexByte(name, '/'); slash >= 0 {
			name = name[slash+1:]
		}
		if !matchesAnyInclude(includes, name) {
			continue
		}
		matched++
		data := e.data
		if name == "package.json" {
			var err error
			if data, err = manifestWithoutVersion(data); err != nil {
				return "", err
			}
		}
		if err := m.file(name, data); err != nil {
			return "", err
		}
	}
	if len(includes) > 0 && matched == 0 {
		return "", errors.New("npm include: globs matched no tarball entry")
	}
	return withSbom(m, sbom)
}

func withSbom(m *hashManifest, sbom []byte) (string, error) {
	return withSbomLinked(m, sbom, nil)
}

func withSbomLinked(m *hashManifest, sbom []byte, linked map[string]string) (string, error) {
	if sbom != nil {
		lines, err := sbomLinesWithLinks(sbom, linked)
		if err != nil {
			return "", err
		}
		m.sbom = lines
		if m.sbom == nil {
			m.sbom = []string{}
		}
	}
	return m.value(), nil
}

// decode reads one JSON value, numbers kept as written, and nothing after it.
func decode(data []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("there is more after the JSON value")
	}
	return v, nil
}

// manifestWithoutVersion is CanonicalJson.manifestWithoutVersion.
func manifestWithoutVersion(data []byte) ([]byte, error) {
	if err := strict.JSON(data); err != nil {
		return nil, fmt.Errorf("package.json is refused: %v", err)
	}
	v, err := decode(data)
	if err != nil {
		return nil, fmt.Errorf("package.json is not JSON: %v", err)
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("package.json is not a JSON object")
	}
	delete(obj, "version")
	var b strings.Builder
	canonical(obj, &b)
	return []byte(b.String()), nil
}

// canonical is CanonicalJson.write: keys sorted as Java's String.compareTo
// (UTF-16 code units), no spaces, Java's escapes. Numbers keep their text.
func canonical(v any, b *strings.Builder) {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			return slices.Compare(utf16.Encode([]rune(keys[i])), utf16.Encode([]rune(keys[j]))) < 0
		})
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			quote(k, b)
			b.WriteByte(':')
			canonical(t[k], b)
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			canonical(e, b)
		}
		b.WriteByte(']')
	case string:
		quote(t, b)
	case json.Number:
		b.WriteString(t.String())
	case bool:
		fmt.Fprint(b, t)
	default:
		b.WriteString("null")
	}
}

func quote(s string, b *strings.Builder) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}

// sbomLines is SbomCanonical.lines with an empty reactor.
func sbomLines(data []byte) ([]string, error) {
	return sbomLinesWithLinks(data, nil)
}

func sbomLinesWithLinks(data []byte, linked map[string]string) ([]string, error) {
	v, err := decode(data)
	if err != nil {
		return nil, fmt.Errorf("the SBOM is not JSON: %v", err)
	}
	doc, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("the SBOM is not a JSON object")
	}
	components, hasComponents := doc["components"].([]any)
	dependencies, hasDependencies := doc["dependencies"].([]any)
	if !hasComponents && !hasDependencies {
		return nil, errors.New("the SBOM has no components and no dependencies")
	}
	meta, _ := doc["metadata"].(map[string]any)
	rootComponent, _ := meta["component"].(map[string]any)
	rootRef, hasRoot := textOf(rootComponent, "bom-ref")
	refs := map[string]string{}
	if hasRoot {
		refs[rootRef] = "<root>"
	}
	var lines []string
	var all []map[string]any
	var collect func([]any)
	collect = func(list []any) {
		for _, c := range list {
			obj, ok := c.(map[string]any)
			if !ok {
				continue
			}
			all = append(all, obj)
			if nested, ok := obj["components"].([]any); ok {
				collect(nested)
			}
		}
	}
	collect(components)
	for _, c := range all {
		ref, hasRef := textOf(c, "bom-ref")
		if hasRoot && hasRef && ref == rootRef {
			continue
		}
		id := identity(c)
		if hasRef {
			refs[ref] = id
		}
		version, _ := textOf(c, "version")
		hashes := hashesOf(c)
		if len(linked) > 0 {
			if group, okG := textOf(c, "group"); okG {
				if name, okN := textOf(c, "name"); okN {
					if decided, ok := linked[group+":"+name]; ok {
						version, hashes = decided, ""
					}
				}
			}
		}
		lines = append(lines, "c\t"+id+"\t"+version+"\t"+hashes)
	}
	for _, d := range dependencies {
		dep, _ := d.(map[string]any)
		from, ok := textOf(dep, "ref")
		on, isList := dep["dependsOn"].([]any)
		if !ok || !isList {
			continue
		}
		mappedFrom := mapped(refs, from)
		for _, to := range on {
			s, ok := to.(string)
			if !ok {
				continue
			}
			mappedTo := mapped(refs, s)
			if mappedFrom == "<root>" && mappedTo == "<root>" {
				continue
			}
			lines = append(lines, "e\t"+mappedFrom+"\t"+mappedTo)
		}
	}
	return lines, nil
}

func mapped(refs map[string]string, ref string) string {
	if m, ok := refs[ref]; ok {
		return m
	}
	return ref
}

func textOf(obj map[string]any, field string) (string, bool) {
	s, ok := obj[field].(string)
	return s, ok
}

// identity is SbomCanonical.identity: the purl without its version, else
// group/name.
func identity(c map[string]any) string {
	if purl, ok := textOf(c, "purl"); ok {
		end := len(purl)
		if q := strings.IndexByte(purl, '?'); q >= 0 {
			end = q
		}
		if h := strings.IndexByte(purl, '#'); h >= 0 && h < end {
			end = h
		}
		base := purl[:end]
		slash := strings.LastIndexByte(base, '/')
		if at := strings.IndexByte(base[slash+1:], '@'); at >= 0 {
			base = base[:slash+1+at]
		}
		return base + purl[end:]
	}
	name, _ := textOf(c, "name")
	if group, ok := textOf(c, "group"); ok {
		return group + "/" + name
	}
	return name
}

func hashesOf(c map[string]any) string {
	list, ok := c["hashes"].([]any)
	if !ok {
		return ""
	}
	var parts []string
	for _, h := range list {
		obj, _ := h.(map[string]any)
		alg, okA := textOf(obj, "alg")
		content, okC := textOf(obj, "content")
		if okA && okC {
			parts = append(parts, strings.ToLower(alg)+"="+strings.ToLower(content))
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

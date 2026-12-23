package automations

import (
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// The Gradle version catalog in a dependency bump (qits-4977): a maven
// manifest beside the pom. A `property:<ref>` change moves the ref's version
// under [versions], a `dependency:<group>:<artifact>` change the version a
// library's own entry holds. The catalog is read with a TOML parser, and an
// edit stands only when the edited file decodes to the same document with
// the intended version alone changed.

// catalogPath is where Gradle reads the catalog, in the root or in the
// directory of a build of its own.
const catalogPath = "gradle/libs.versions.toml"

func isCatalog(p string) bool { return p == catalogPath || strings.HasSuffix(p, "/"+catalogPath) }

const (
	// maxCatalogDepth bounds the brackets and the dotted keys of a catalog:
	// the parser's memory grows with the square of either.
	maxCatalogDepth = 8
	// maxCatalogTries bounds the places one edit is tried at.
	maxCatalogTries = 32
)

// catalog is what a version catalog says.
type catalog struct {
	versions map[string]any
	// libraries and plugins are sorted by alias.
	libraries, plugins []catalogEntry
}

// catalogEntry is one entry of [libraries] or [plugins].
type catalogEntry struct {
	alias string
	// coords are a library's "<group>:<artifact>".
	coords string
	// ref is the version it reads from [versions], "" for none.
	ref string
	// literal is the version it holds itself, "" for none.
	literal string
	// rich: its version is a table of strictly, require, prefer or reject.
	rich bool
}

// decodeCatalog decodes a catalog, bounded before the parser reads it.
func decodeCatalog(file string, content []byte) (map[string]any, error) {
	if len(content) > maxManifestBytes {
		return nil, refusef("refusing the bump: %s is over %d bytes", file, maxManifestBytes)
	}
	if why := catalogShape(content); why != "" {
		return nil, refusef("refusing the bump: %s %s, which the bump does not read", file, why)
	}
	doc := map[string]any{}
	if _, err := toml.Decode(string(content), &doc); err != nil {
		return nil, refusef("refusing the bump: %s is no TOML the bump reads: %v", file, err)
	}
	return doc, nil
}

// catalogShape says what of content no catalog needs, "" for nothing: a
// multi-line string, or brackets or a dotted key nested too deep.
func catalogShape(content []byte) string {
	var quote byte
	depth, dots, comment := 0, 0, false
	for i := 0; i < len(content); i++ {
		c := content[i]
		switch {
		case c == '\n':
			quote, dots, comment = 0, 0, false
		case comment:
		case quote != 0:
			if c == '\\' && quote == '"' {
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '#':
			comment = true
		case c == '"' || c == '\'':
			if i+2 < len(content) && content[i+1] == c && content[i+2] == c {
				return "holds a multi-line string"
			}
			quote = c
		case c == '[' || c == '{':
			depth++
		case c == ']' || c == '}':
			depth--
		case c == '.':
			dots++
		case c == ',' || c == '=':
			dots = 0
		}
		if depth > maxCatalogDepth || dots > maxCatalogDepth {
			return "is nested too deep"
		}
	}
	return ""
}

// readCatalog reads the versions, libraries and plugins of a catalog. An
// entry it cannot read refuses: it could be a use the bump must know.
func readCatalog(file string, content []byte) (catalog, error) {
	var c catalog
	doc, err := decodeCatalog(file, content)
	if err != nil {
		return c, err
	}
	table := func(name string) (map[string]any, error) {
		v, found := doc[name]
		t, ok := v.(map[string]any)
		if found && !ok {
			return nil, refusef("refusing the bump: %s holds a %s that is no table", file, name)
		}
		return t, nil
	}
	if c.versions, err = table("versions"); err != nil {
		return c, err
	}
	for _, section := range []string{"libraries", "plugins"} {
		entries, err := table(section)
		if err != nil {
			return c, err
		}
		for _, alias := range slices.Sorted(maps.Keys(entries)) {
			e, ok := readCatalogEntry(entries[alias], section == "plugins")
			if !ok {
				return c, refusef("refusing the bump: %s holds %s.%s in a form the bump does not read", file, section, alias)
			}
			e.alias = alias
			if section == "plugins" {
				c.plugins = append(c.plugins, e)
			} else {
				c.libraries = append(c.libraries, e)
			}
		}
	}
	return c, nil
}

// readCatalogEntry reads "group:artifact:version" ("id:version" for a
// plugin), or a table of module, or group and name, and a version.
func readCatalogEntry(v any, plugin bool) (catalogEntry, bool) {
	var e catalogEntry
	if s, ok := v.(string); ok {
		if plugin {
			return e, true
		}
		cut := strings.LastIndex(s, ":")
		if strings.Count(s, ":") != 2 {
			return e, false
		}
		e.coords, e.literal = s[:cut], s[cut+1:]
		return e, catalogCoords(e.coords) && e.literal != ""
	}
	t, ok := v.(map[string]any)
	if !ok {
		return e, false
	}
	if !plugin {
		module, byModule := t["module"]
		group, byGroup := t["group"]
		name, byName := t["name"]
		switch {
		case byModule && !byGroup && !byName:
			e.coords, _ = module.(string)
		case !byModule && byGroup && byName:
			g, _ := group.(string)
			n, _ := name.(string)
			e.coords = g + ":" + n
		}
		if !catalogCoords(e.coords) {
			return e, false
		}
	}
	switch version := t["version"].(type) {
	case nil:
		// A platform manages it.
	case string:
		e.literal = version
		return e, version != ""
	case map[string]any:
		if ref, found := version["ref"]; found {
			e.ref, _ = ref.(string)
			return e, e.ref != "" && len(version) == 1
		}
		e.rich = true
	default:
		return e, false
	}
	return e, true
}

func catalogCoords(s string) bool {
	group, artifact, ok := strings.Cut(s, ":")
	return ok && coordChars.MatchString(group) && coordChars.MatchString(artifact)
}

// sameRef says whether two names are one version to Gradle, which reads
// "-", "_" and "." in a name as the same.
func sameRef(a, b string) bool {
	normal := strings.NewReplacer("-", ".", "_", ".")
	return normal.Replace(a) == normal.Replace(b)
}

// defines says whether [versions] holds ref, in any spelling.
func (c catalog) defines(ref string) bool {
	for name := range c.versions {
		if sameRef(name, ref) {
			return true
		}
	}
	return false
}

// names says whether a library of the catalog is coords.
func (c catalog) names(coords string) bool {
	return slices.ContainsFunc(c.libraries, func(e catalogEntry) bool { return e.coords == coords })
}

// pinned are the versions a change at kind:rest would overwrite.
func (c catalog) pinned(kind, rest string) []string {
	var vs []string
	switch kind {
	case "property":
		if v, ok := c.versions[rest].(string); ok {
			vs = append(vs, v)
		}
	case "dependency":
		for _, e := range c.libraries {
			if e.coords == rest && e.literal != "" {
				vs = append(vs, e.literal)
			}
		}
	}
	return vs
}

// planCatalog decides a change of a catalog and answers the edited file.
func planCatalog(c Change, content []byte) ([]byte, error) {
	file := c.ManifestPath
	cat, err := readCatalog(file, content)
	if err != nil {
		return nil, err
	}
	switch kind, rest, _ := strings.Cut(text(c.Location), ":"); kind {
	case "property":
		return planCatalogRef(c, rest, cat, content)
	case "dependency":
		return planCatalogLibrary(c, rest, cat, content)
	}
	return nil, refusef("refusing a maven change of %s at %q: no location the bump edits", file, text(c.Location))
}

// planCatalogRef moves one version of [versions]. Every use of it must be a
// library of the platform's own groups, the change's among them.
func planCatalogRef(c Change, ref string, cat catalog, content []byte) ([]byte, error) {
	file := c.ManifestPath
	refuse := func(format string, args ...any) error {
		return refusef("refusing to bump version %s of %s: "+format, append([]any{ref, file}, args...)...)
	}
	value, found := cat.versions[ref]
	if !found {
		return nil, refuse("[versions] does not define it")
	}
	for name := range cat.versions {
		if name != ref && sameRef(name, ref) {
			return nil, refuse("[versions] also defines %s, the same name to Gradle", name)
		}
	}
	used := false
	for _, e := range cat.libraries {
		if !sameRef(e.ref, ref) {
			continue
		}
		if group, _, _ := strings.Cut(e.coords, ":"); !internalGroup(group) {
			return nil, refuse("libraries.%s uses it for %s, outside the platform's own groups", e.alias, e.coords)
		}
		used = used || e.coords == c.Name
	}
	for _, e := range cat.plugins {
		if sameRef(e.ref, ref) {
			return nil, refuse("plugins.%s uses it, and a bump moves no plugin", e.alias)
		}
	}
	if !used {
		return nil, refuse("no library %s uses it", c.Name)
	}
	old, ok := value.(string)
	if !ok || !plainVersion(old) {
		return nil, refuse("%v is no plain version", value)
	}
	return editCatalog(file, content, old, c.To, func(doc map[string]any) {
		doc["versions"].(map[string]any)[ref] = c.To
	})
}

// planCatalogLibrary moves the version in every entry of coords that holds
// one. An entry that reads a ref is the property change's to move.
func planCatalogLibrary(c Change, coords string, cat catalog, content []byte) ([]byte, error) {
	file := c.ManifestPath
	refuse := func(format string, args ...any) error {
		return refusef("refusing to bump %s: "+format, append([]any{coords}, args...)...)
	}
	var pins []catalogEntry
	for _, e := range cat.libraries {
		switch {
		case e.coords != coords:
		case e.ref != "":
			return nil, refuse("libraries.%s of %s reads version %s, which a property change moves", e.alias, file, e.ref)
		case e.rich || e.literal != "" && !plainVersion(e.literal):
			return nil, refuse("libraries.%s of %s holds no plain version", e.alias, file)
		case e.literal != "":
			pins = append(pins, e)
		}
	}
	if len(pins) == 0 {
		return nil, refuse("%s pins no version of it", file)
	}
	var err error
	for _, e := range pins {
		content, err = editCatalog(file, content, e.literal, c.To, func(doc map[string]any) {
			libraries := doc["libraries"].(map[string]any)
			if entry, ok := libraries[e.alias].(map[string]any); ok {
				entry["version"] = c.To
			} else {
				libraries[e.alias] = coords + ":" + c.To
			}
		})
		if err != nil {
			return nil, err
		}
	}
	return content, nil
}

// plainVersion is one fixed version: no range, and none Gradle resolves
// (1.+, latest.release).
func plainVersion(v string) bool {
	return versionChars.MatchString(v) && !strings.HasSuffix(v, "+") && !strings.HasPrefix(v, "latest.")
}

// editCatalog replaces one old in content by to, where the file then decodes
// to the document want makes of it. It tries each old that ends a quoted
// string; one in a comment or of another key does not give that document.
func editCatalog(file string, content []byte, old, to string, want func(map[string]any)) ([]byte, error) {
	if old == to {
		return content, nil
	}
	wanted, err := decodeCatalog(file, content)
	if err != nil {
		return nil, err
	}
	want(wanted)
	src := string(content)
	for at, tries := 0, 0; ; at++ {
		i := strings.Index(src[at:], old)
		if i < 0 {
			break
		}
		at += i
		end := at + len(old)
		if at == 0 || end == len(src) || !strings.ContainsRune(`"':`, rune(src[at-1])) || src[end] != '"' && src[end] != '\'' {
			continue
		}
		if tries++; tries > maxCatalogTries {
			break
		}
		edited := []byte(src[:at] + to + src[end:])
		if got, err := decodeCatalog(file, edited); err == nil && reflect.DeepEqual(got, wanted) {
			return edited, nil
		}
	}
	return nil, refusef("refusing to edit %s: version %s is written in a form the bump does not read", file, old)
}

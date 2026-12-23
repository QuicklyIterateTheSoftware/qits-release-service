package automations

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/strict"
)

// The manifest edits of a dependency bump, decided in Go (review of
// qits-3378): which pom property, dependency version, Gradle catalog
// version (catalog.go), go.mod require and package.json specifier a change
// may move, and to what. The service runs
// it on the fold's files from the githost before the run starts; the
// publish step runs it again on the fold's blobs from its own repository
// and commits what it answers, never what a step left. It refuses what it
// cannot read with certainty: a third-party pin is never moved.

// maxManifestBytes caps one manifest the plan reads.
const maxManifestBytes = 1 << 20

// manifestPlan is what a bump does to its manifests.
type manifestPlan struct {
	// exact is the content each edited pom.xml, catalog and go.mod has after the
	// bump; the publish step commits it (for go.mod, indirect-only tidy
	// changes from go mod tidy are also admitted via goModLeft).
	exact map[string][]byte
	// goBumps maps each edited go.mod path to its planned module -> version
	// bumps, so goModLeft verifies every planned bump landed at its version.
	goBumps map[string]map[string]string
	// npm is the specifier each package.json change sets.
	npm map[string][]npmSpec
}

type npmSpec struct{ section, name, spec string }

// argSafe is a path no command reads as an option: no segment starts with
// "-". safePath already refuses spaces, quotes, "$" and control characters.
func argSafe(p string) bool {
	return safePath(p) && !slices.ContainsFunc(strings.Split(p, "/"), func(s string) bool { return strings.HasPrefix(s, "-") })
}

// planManifests plans every manifest edit of changes. poms are the fold's
// tracked pom.xml files; read answers a tracked file's content.
func planManifests(changes []Change, poms []string, read func(string) ([]byte, error)) (manifestPlan, error) {
	plan := manifestPlan{
		exact:   map[string][]byte{},
		goBumps: map[string]map[string]string{},
		npm:     map[string][]npmSpec{},
	}
	for _, p := range poms {
		if !argSafe(p) {
			return plan, refusef("refusing the bump: the fold tracks a pom.xml at %q, a path a command could read as an option", p)
		}
	}
	current := func(p string) ([]byte, error) {
		if b, ok := plan.exact[p]; ok {
			return b, nil
		}
		return read(p)
	}
	for _, c := range changes {
		loc := text(c.Location)
		var edited []byte
		var err error
		switch c.Ecosystem {
		case EcoMaven:
			if isCatalog(c.ManifestPath) {
				var content []byte
				if content, err = current(c.ManifestPath); err == nil {
					edited, err = planCatalog(c, content)
				}
				break
			}
			kind, rest, _ := strings.Cut(loc, ":")
			switch kind {
			case "pact-adopt":
				adopt, err := planPactAdopt(rest, c.To, poms, current)
				if err != nil {
					return plan, err
				}
				for p, b := range adopt {
					plan.exact[p] = b
				}
				continue
			case "property":
				edited, err = planProperty(c, rest, poms, current)
			case "dependency":
				gid, aid, _ := strings.Cut(rest, ":")
				var content []byte
				if content, err = current(c.ManifestPath); err == nil {
					edited, err = editPomDependency(c.ManifestPath, content, gid, aid, c.To)
				}
			default:
				return plan, refusef("refusing a maven change at %q: no location the bump edits", loc)
			}
		case EcoGo:
			var content []byte
			if content, err = current(c.ManifestPath); err == nil {
				version, _ := GoVersion(c.To)
				edited, err = editGoMod(c.ManifestPath, content, c.Name, version)
				if err == nil {
					if plan.goBumps[c.ManifestPath] == nil {
						plan.goBumps[c.ManifestPath] = map[string]string{}
					}
					plan.goBumps[c.ManifestPath][c.Name] = version
				}
			}
		case EcoNpm:
			var content []byte
			if content, err = read(c.ManifestPath); err == nil {
				var s npmSpec
				if s, err = planNpm(c.ManifestPath, content, c.Name, c.To); err == nil {
					plan.npm[c.ManifestPath] = append(plan.npm[c.ManifestPath], s)
				}
			}
		default:
			continue
		}
		if err != nil {
			return plan, err
		}
		if edited != nil {
			plan.exact[c.ManifestPath] = edited
		}
	}
	return plan, nil
}

// planPactAdopt computes the exact pom edits of a pact adopt on top of the
// current planned poms, so a pact adopt composes cleanly with property or
// dependency version edits on the same pom.xml.
func planPactAdopt(coords, to string, poms []string, current func(string) ([]byte, error)) (map[string][]byte, error) {
	content := map[string]string{}
	for _, p := range poms {
		b, err := current(p)
		if err != nil {
			return nil, err
		}
		content[p] = string(b)
	}
	a, err := adoption(coords, to, poms, content)
	if err != nil || a.pinned {
		return nil, err
	}
	out := make(map[string][]byte, len(a.files))
	for p, text := range a.files {
		out[p] = []byte(text)
	}
	return out, nil
}

// planProperty decides a property change over every tracked pom and edits
// the one definition.
func planProperty(c Change, prop string, poms []string, current func(string) ([]byte, error)) ([]byte, error) {
	var defs []pomSpan
	users := map[string]bool{}
	for _, p := range poms {
		content, err := current(p)
		if err != nil {
			return nil, err
		}
		scan, err := scanPom(p, content, prop)
		if err != nil {
			return nil, err
		}
		defs = append(defs, scan.defs...)
		for _, u := range scan.users {
			users[u] = true
		}
	}
	if !users[c.Name] {
		return nil, refusef("refusing to bump ${%s}: no dependency, plugin or parent %s in a tracked pom uses it as its version", prop, c.Name)
	}
	if len(defs) != 1 {
		return nil, refusef("refusing to bump ${%s}: the tracked poms define it %d times; a bump moves one definition", prop, len(defs))
	}
	d := defs[0]
	if d.file != c.ManifestPath {
		return nil, refusef("refusing to bump ${%s}: it is defined in %s, not in %s", prop, d.file, c.ManifestPath)
	}
	content, err := current(d.file)
	if err != nil {
		return nil, err
	}
	return replaceSpan(d, content, c.To)
}

// pomSpan is the content of one element: [start, end) of file.
type pomSpan struct {
	file       string
	start, end int64
}

// pomVersion is an element's literal value: optional space, then a version.
var pomVersion = regexp.MustCompile(`^\s*([0-9A-Za-z._+-]+)\s*$`)

func replaceSpan(s pomSpan, content []byte, to string) ([]byte, error) {
	raw := content[s.start:s.end]
	m := pomVersion.FindSubmatchIndex(raw)
	if m == nil {
		return nil, refusef("refusing to edit %s at byte %d: %q is no plain version", s.file, s.start, raw)
	}
	out := slices.Clone(content[:s.start+int64(m[2])])
	out = append(out, to...)
	return append(out, content[s.start+int64(m[3]):]...), nil
}

// pomFrame is one open element while a pom is read.
type pomFrame struct {
	name, path string
	start      int64
	text       strings.Builder
	fields     map[string]string
	// versionUse: its <version> is exactly ${prop}.
	versionUse bool
	version    *pomSpan
}

// pomScan is what one pom says of a property.
type pomScan struct {
	// defs are the property's definitions under <project><properties>.
	defs []pomSpan
	// users are the coordinates whose version is exactly ${prop}.
	users []string
	// pins are the literal versions of coordinates, by "<group>:<artifact>".
	pins map[string][]pomSpan
	// coords are every coordinate the pom names, with a version or without.
	coords map[string]bool
}

var coordElements = []string{"dependency", "plugin", "parent", "extension"}

// scanPom reads a pom with encoding/xml. Every use of ${prop} must be the
// whole <version> of a dependency, plugin, parent or extension whose
// coordinates are the platform's own; any other use (another element, an
// attribute, another property's value, a plugin's configuration, a third
// party's version), or a pom it cannot read, refuses, naming the file and
// the element. A definition of prop anywhere but <project><properties>
// refuses too.
func scanPom(file string, content []byte, prop string) (pomScan, error) {
	scan := pomScan{pins: map[string][]pomSpan{}, coords: map[string]bool{}}
	if len(content) > maxManifestBytes {
		return scan, refusef("refusing the bump: %s is over %d bytes", file, maxManifestBytes)
	}
	use := "${" + prop + "}"
	d := xml.NewDecoder(bytes.NewReader(content))
	var stack []*pomFrame
	var projectGroup string
	refuse := func(where, why string) error {
		return refusef("refusing the bump: %s %s %s", file, where, why)
	}
	for {
		before := d.InputOffset()
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return scan, refusef("refusing the bump: %s is no XML the bump reads: %v", file, err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			f := &pomFrame{name: t.Name.Local, start: d.InputOffset(), fields: map[string]string{}}
			f.path = f.name
			if len(stack) > 0 {
				f.path = stack[len(stack)-1].path + "/" + f.name
			}
			for _, a := range t.Attr {
				if prop != "" && strings.Contains(a.Value, use) {
					return scan, refuse("<"+f.path+">", "uses "+use+" in its attribute "+a.Name.Local)
				}
			}
			stack = append(stack, f)
		case xml.CharData:
			if len(stack) > 0 {
				stack[len(stack)-1].text.Write(t)
			}
		case xml.Directive:
			return scan, refuse("", "holds a <!"+strings.SplitN(string(t), " ", 2)[0]+"> directive, which the bump does not read")
		case xml.EndElement:
			f := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			var parent *pomFrame
			if len(stack) > 0 {
				parent = stack[len(stack)-1]
			}
			value := strings.TrimSpace(f.text.String())
			if f.path == "project/groupId" && value != "" {
				projectGroup = value
			}
			if f.path == "project/parent/groupId" && projectGroup == "" && value != "" {
				projectGroup = value
			}
			if parent != nil {
				parent.fields[f.name] = value
				if f.name == "version" {
					parent.version = &pomSpan{file: file, start: f.start, end: before}
				}
			}
			if prop != "" && parent != nil && parent.name == "properties" && f.name == prop {
				if f.path != "project/properties/"+prop {
					return scan, refuse("<"+f.path+">", "defines "+prop+" outside <project><properties>; a bump moves only that definition")
				}
				scan.defs = append(scan.defs, pomSpan{file: file, start: f.start, end: before})
			}
			if prop != "" && strings.Contains(f.text.String(), use) {
				inConfig := strings.Contains(f.path, "/configuration/")
				if f.name != "version" || value != use || parent == nil || !slices.Contains(coordElements, parent.name) || inConfig {
					return scan, refuse("<"+f.path+">", "uses "+use+", and only a <version> of a dependency, plugin, parent or extension may")
				}
				parent.versionUse = true
			}
			if slices.Contains(coordElements, f.name) && !strings.Contains(f.path, "/configuration/") {
				group, artifact := f.fields["groupId"], f.fields["artifactId"]
				if group == "${project.groupId}" && projectGroup != "" {
					group = projectGroup
				}
				if group == "" && (f.name == "plugin" || f.name == "extension") {
					group = "org.apache.maven.plugins"
				}
				coords := group + ":" + artifact
				scan.coords[coords] = true
				if f.versionUse {
					if !coordChars.MatchString(group) || !coordChars.MatchString(artifact) {
						return scan, refuse("<"+f.path+">", "uses "+use+" for coordinates the bump cannot read ("+coords+")")
					}
					if !internalGroup(group) {
						return scan, refuse("<"+f.path+">", "uses "+use+" for "+coords+", outside the platform's own groups")
					}
					scan.users = append(scan.users, coords)
				}
				if f.version != nil {
					scan.pins[coords] = append(scan.pins[coords], *f.version)
				}
			}
		}
	}
	return scan, nil
}

// editPomDependency sets every literal <version> of the dependency, plugin
// or parent gid:aid in one pom. One that reads a property is the property
// change's to move; none at all refuses.
func editPomDependency(file string, content []byte, gid, aid, to string) ([]byte, error) {
	scan, err := scanPom(file, content, "")
	if err != nil {
		return nil, err
	}
	spans := scan.pins[gid+":"+aid]
	if len(spans) == 0 {
		return nil, refusef("refusing to bump %s:%s: %s pins no version of it", gid, aid, file)
	}
	out := content
	for i := len(spans) - 1; i >= 0; i-- {
		if bytes.Contains(content[spans[i].start:spans[i].end], []byte("${")) {
			return nil, refusef("refusing to bump %s:%s: %s pins it with a property, which a property change moves", gid, aid, file)
		}
		if out, err = replaceSpan(spans[i], out, to); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// goDirectives are the go.mod directives the strict reader knows.
var goDirectives = []string{"module", "go", "toolchain", "require", "replace", "exclude", "retract", "godebug", "tool", "ignore"}

var goField = regexp.MustCompile(`^[0-9A-Za-z._~/+=>-]+$`)

// editGoMod sets the one require of module to version. It reads go.mod line
// by line and refuses what it does not understand: an unknown directive, a
// quoted path, a module required more than once, a replace or exclude that
// touches the module.
func editGoMod(file string, content []byte, module, version string) ([]byte, error) {
	if len(content) > maxManifestBytes {
		return nil, refusef("refusing the bump: %s is over %d bytes", file, maxManifestBytes)
	}
	lines := strings.SplitAfter(string(content), "\n")
	block := ""
	at := -1
	for i, raw := range lines {
		code, _, _ := strings.Cut(raw, "//")
		fields := strings.Fields(code)
		refuse := func(why string) error {
			return refusef("refusing to bump %s: %s line %d %s", module, file, i+1, why)
		}
		if len(fields) == 0 {
			continue
		}
		directive := block
		if block == "" {
			directive = fields[0]
			if !slices.Contains(goDirectives, directive) {
				return nil, refuse("holds " + fields[0] + ", which the bump does not read")
			}
			fields = fields[1:]
			if len(fields) == 1 && fields[0] == "(" {
				block = directive
				continue
			}
		} else if len(fields) == 1 && fields[0] == ")" {
			block = ""
			continue
		}
		for _, f := range fields {
			if !goField.MatchString(f) {
				return nil, refuse("holds " + f + ", which the bump does not read")
			}
		}
		if len(fields) == 0 || fields[0] != module && !slices.Contains(fields, module) {
			continue
		}
		switch directive {
		case "require":
			if len(fields) != 2 || fields[0] != module {
				return nil, refuse("requires " + module + " in a form the bump does not read")
			}
			if at >= 0 {
				return nil, refuse("requires " + module + " a second time")
			}
			at = i
		case "replace", "exclude", "retract", "tool", "ignore":
			return nil, refuse("names " + module + " in a " + directive + " directive; a bump moves only its require")
		}
	}
	if at < 0 {
		return nil, refusef("refusing to bump %s: %s requires no such module", module, file)
	}
	code, comment, hasComment := strings.Cut(lines[at], "//")
	fields := strings.Fields(code)
	old := fields[len(fields)-1]
	cut := strings.LastIndex(code, old)
	line := code[:cut] + version + code[cut+len(old):]
	if hasComment {
		line += "//" + comment
	}
	lines[at] = line
	return []byte(strings.Join(lines, "")), nil
}

type parsedGoMod struct {
	nonRequire []string
	direct     map[string]string
	all        map[string]string
}

// parseGoMod reads a go.mod strictly with the same line grammar as editGoMod.
func parseGoMod(content []byte) (parsedGoMod, bool) {
	out := parsedGoMod{direct: map[string]string{}, all: map[string]string{}}
	if len(content) > maxManifestBytes {
		return out, false
	}
	block := ""
	for _, raw := range strings.SplitAfter(string(content), "\n") {
		code, comment, hasComment := strings.Cut(raw, "//")
		fields := strings.Fields(code)
		if len(fields) == 0 {
			continue
		}
		directive := block
		if block == "" {
			directive = fields[0]
			if !slices.Contains(goDirectives, directive) {
				return out, false
			}
			fields = fields[1:]
			if len(fields) == 1 && fields[0] == "(" {
				block = directive
				continue
			}
		} else if len(fields) == 1 && fields[0] == ")" {
			block = ""
			continue
		}
		for _, f := range fields {
			if !goField.MatchString(f) {
				return out, false
			}
		}
		if directive == "require" {
			if len(fields) != 2 {
				return out, false
			}
			mod, ver := fields[0], fields[1]
			if _, dup := out.all[mod]; dup {
				return out, false
			}
			out.all[mod] = ver
			if !(hasComment && strings.TrimSpace(comment) == "indirect") {
				out.direct[mod] = ver
			}
			continue
		}
		out.nonRequire = append(out.nonRequire, directive+" "+strings.Join(fields, " "))
	}
	return out, block == ""
}

// goModLeft says whether the go.mod a run left after `go get && go mod tidy`
// matches want everywhere except `// indirect` require entries (qits-3834):
// every non-require directive (module, go, toolchain, replace, exclude, ...)
// must match want identically, every direct require in left must match want's
// version (allowing go mod tidy to drop a stale `// indirect` comment without
// changing the version), every direct require in want must stay at its exact
// version in left, and every module the bump planned to move must be present
// at its exact planned version.
func goModLeft(want, left []byte, bumped map[string]string) bool {
	w, ok := parseGoMod(want)
	if !ok {
		return false
	}
	l, ok := parseGoMod(left)
	if !ok {
		return false
	}
	if !slices.Equal(w.nonRequire, l.nonRequire) {
		return false
	}
	for mod, ver := range l.direct {
		if w.all[mod] != ver {
			return false
		}
	}
	for mod, ver := range w.direct {
		if l.all[mod] != ver {
			return false
		}
	}
	for mod, ver := range bumped {
		if l.all[mod] != ver {
			return false
		}
	}
	return true
}

var npmSections = []string{"dependencies", "devDependencies", "optionalDependencies"}

// planNpm reads package.json with encoding/json: name is declared once, in
// one of the three sections, as an exact version, ^ or ~; no alias, npm:
// specifier, override or resolution names it.
func planNpm(file string, content []byte, name, to string) (npmSpec, error) {
	var m map[string]any
	if len(content) > maxManifestBytes || strict.JSON(content) != nil || json.Unmarshal(content, &m) != nil {
		return npmSpec{}, refusef("refusing to bump %s: %s is no package.json the bump reads", name, file)
	}
	lower := strings.ToLower(name)
	var hit npmSpec
	for key, v := range m {
		section, _ := v.(map[string]any)
		for dep, spec := range section {
			s, _ := spec.(string)
			if strings.HasPrefix(s, "npm:") && strings.Contains(strings.ToLower(s), lower) || strings.EqualFold(dep, name) && strings.HasPrefix(s, "npm:") {
				return npmSpec{}, refusef("refusing to bump %s: %s aliases it (%s: %q)", name, file, dep, s)
			}
			if !strings.EqualFold(dep, name) {
				continue
			}
			if !slices.Contains(npmSections, key) {
				return npmSpec{}, refusef("refusing to bump %s: %s names it in %s", name, file, key)
			}
			if hit.section != "" {
				return npmSpec{}, refusef("refusing to bump %s: %s declares it in %s and %s", name, file, hit.section, key)
			}
			prefix := ""
			switch {
			case len(s) > 0 && s[0] >= '0' && s[0] <= '9':
			case len(s) > 1 && (s[0] == '^' || s[0] == '~') && s[1] >= '0' && s[1] <= '9':
				prefix = s[:1]
			default:
				return npmSpec{}, refusef("refusing to bump %s: %s pins it as %q, which is not an exact version, ^ or ~", name, file, s)
			}
			hit = npmSpec{section: key, name: dep, spec: prefix + to}
		}
	}
	for _, key := range []string{"overrides", "resolutions", "pnpm"} {
		if raw, _ := json.Marshal(m[key]); strings.Contains(strings.ToLower(string(raw)), lower) {
			return npmSpec{}, refusef("refusing to bump %s: %s names it in %s", name, file, key)
		}
	}
	if hit.section == "" {
		return npmSpec{}, refusef("refusing to bump %s: %s declares no dependency on it", name, file)
	}
	return hit, nil
}

// npmLeft says whether the package.json a run left is the fold's with only
// the planned specifiers set: the same JSON, whatever its formatting.
func npmLeft(fold, left []byte, specs []npmSpec) bool {
	var want, got map[string]any
	if strict.JSON(fold) != nil || strict.JSON(left) != nil || json.Unmarshal(fold, &want) != nil || json.Unmarshal(left, &got) != nil {
		return false
	}
	for _, s := range specs {
		want[s.section].(map[string]any)[s.name] = s.spec
	}
	return reflect.DeepEqual(want, got)
}

// isManifest says whether p is a manifest the plan decides.
func isManifest(p string) bool {
	switch path.Base(p) {
	case "pom.xml", "go.mod", "package.json":
		return true
	}
	return isCatalog(p)
}

// serviceEdits says whether the service alone edits manifest p: the run
// step leaves a pom.xml or a catalog as the fold had it.
func serviceEdits(p string) bool { return path.Base(p) == "pom.xml" || isCatalog(p) }

// manifestErr names a manifest the run left as the plan does not.
func manifestErr(p, why string) error {
	return fmt.Errorf("the run left %s %s; the bump commits only the edits the service planned", p, why)
}

package automations

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// A bump never moves a pin to an older version than the fold already
// carries (qits-3930). qits-maintenance plans a change from main, and its
// `from` is no precondition; a request's fold is main plus its ticket
// branches, so a ticket that already moved the pin past the planned target
// would otherwise be overwritten with the older version. Before anything
// runs, each change's pin is read at the fold: when its current version is
// newer than the target, that one change is skipped and named, and the
// others go ahead. A pin the guard cannot read or compare is bumped as
// before.

// The guard also skips a change whose pin the fold no longer carries at all
// (qits-4033): a ticket that drops a dependency, as qits-3398 dropped the
// retired qits-projects-service's golden masters, would otherwise fail the
// whole bump, because qits-maintenance still plans the move from main.

// A wrapper's gitlinks are the estate pins' to move (qits-5053). When
// qits-maintenance plans one, that change is skipped: a refusal would keep
// every request of the wrapper red.

// skippedChange is one change the guard skipped: the fold's pin is newer,
// or, when dropped, the fold has no such pin, or, when estate, it is a
// gitlink of a wrapper.
type skippedChange struct {
	change  Change
	current string
	dropped bool
	estate  bool
}

// String names the skipped edit as the automation's detail says it.
func (s skippedChange) String() string {
	c := s.change
	where := c.ManifestPath
	if loc := text(c.Location); loc != "" {
		where += " " + loc
	}
	if s.estate {
		return fmt.Sprintf("%s %s -> %s (%s)", c.Ecosystem, c.Name, c.To, where)
	}
	if s.dropped {
		return fmt.Sprintf("%s %s -> %s (%s): the fold no longer pins it", c.Ecosystem, c.Name, c.To, where)
	}
	return fmt.Sprintf("%s %s -> %s (%s): the fold pins %s, which is newer", c.Ecosystem, c.Name, c.To, where, s.current)
}

// SkippedDetail is what a bump's detail says of the changes it skipped, ""
// when it skipped none.
func (r Rules) SkippedDetail() string {
	var parts []string
	if len(r.Skipped) > 0 {
		parts = append(parts, fmt.Sprintf("skipped %d edit(s) that would downgrade a pin: %s", len(r.Skipped), strings.Join(r.Skipped, "; ")))
	}
	if len(r.Dropped) > 0 {
		parts = append(parts, fmt.Sprintf("skipped %d edit(s) of a pin the fold no longer carries: %s", len(r.Dropped), strings.Join(r.Dropped, "; ")))
	}
	if len(r.Estate) > 0 {
		parts = append(parts, fmt.Sprintf("left %d gitlink(s) of the wrapper to the estate pins: %s", len(r.Estate), strings.Join(r.Estate, "; ")))
	}
	return strings.Join(parts, "; ")
}

// comparableVersion is a version the guard compares: dotted numbers, an
// optional leading v (a Go module's v0.<YYYYMMDD>.<time>, a calver tag, a
// plain Maven or npm release).
var comparableVersion = regexp.MustCompile(`^v?[0-9]{1,18}(\.[0-9]{1,18})*$`)

// newer says whether current is a version strictly newer than to, in
// qits-maintenance's order: numerically per dot segment. Either one not
// comparable is never newer.
func newer(current, to string) bool {
	if !comparableVersion.MatchString(current) || !comparableVersion.MatchString(to) {
		return false
	}
	return versionOrder(strings.TrimPrefix(current, "v"), strings.TrimPrefix(to, "v")) > 0
}

// splitDowngrades separates the changes whose pin the fold already carries
// at a newer version, or that are a wrapper's gitlinks. Only a githost that
// does not answer is an error; a pin that cannot be read is not skipped.
func splitDowngrades(in bumpInputs, poms []string) (kept []Change, skipped []skippedChange, err error) {
	for _, c := range in.changes {
		if in.wrapper && c.Ecosystem == EcoGitlink {
			skipped = append(skipped, skippedChange{change: c, estate: true})
			continue
		}
		gone, err := dropped(in, c, poms)
		if err != nil {
			return nil, nil, err
		}
		if gone {
			skipped = append(skipped, skippedChange{change: c, dropped: true})
			continue
		}
		current, err := pinnedAt(in, c, poms)
		if err != nil {
			return nil, nil, err
		}
		to := c.To
		if c.Ecosystem == EcoGo {
			if v, err := GoVersion(c.To); err == nil {
				to = v
			}
		}
		if s := newest(current); s != "" && newer(s, to) {
			skipped = append(skipped, skippedChange{change: c, current: s})
			continue
		}
		kept = append(kept, c)
	}
	return kept, skipped, nil
}

// dropped says whether the fold no longer carries change c's pin at all
// (qits-4033). Only a Maven, npm or Go pin is judged, and only when every
// file it needs reads cleanly: a Maven pin is dropped when no tracked pom
// names the coordinates and, for a property, none defines the property (in a
// Gradle catalog the same of that one file, or when it is gone); an
// npm or Go pin when its manifest is gone from the fold or does not name
// the package or module anywhere. Anything else is not dropped, and the
// edit's own planning decides it as before.
func dropped(in bumpInputs, c Change, poms []string) (bool, error) {
	if in.read == nil || len(in.tree) == 0 {
		return false, nil
	}
	switch c.Ecosystem {
	case EcoMaven:
		kind, rest, _ := strings.Cut(text(c.Location), ":")
		prop := ""
		switch kind {
		case "property":
			prop = rest
		case "dependency":
		default:
			return false, nil
		}
		if isCatalog(c.ManifestPath) {
			if !slices.Contains(in.tree, c.ManifestPath) {
				return true, nil
			}
			content, err := in.read(c.ManifestPath)
			if err != nil || content == nil {
				return false, unreadable(err)
			}
			cat, cerr := readCatalog(c.ManifestPath, content)
			return cerr == nil && !cat.names(c.Name) && (prop == "" || !cat.defines(prop)), nil
		}
		for _, p := range poms {
			content, err := in.read(p)
			if err != nil || content == nil {
				return false, unreadable(err)
			}
			scan, serr := scanPom(p, content, prop)
			if serr != nil || len(scan.defs) > 0 || scan.coords[c.Name] {
				return false, nil
			}
		}
		return true, nil
	case EcoNpm, EcoGo:
		if !slices.Contains(in.tree, c.ManifestPath) {
			return true, nil
		}
		content, err := in.read(c.ManifestPath)
		if err != nil || content == nil {
			return false, unreadable(err)
		}
		if c.Ecosystem == EcoGo {
			if _, ok := parseGoMod(content); !ok {
				return false, nil
			}
		} else if json.Unmarshal(content, new(map[string]any)) != nil {
			return false, nil
		}
		return !strings.Contains(strings.ToLower(string(content)), strings.ToLower(c.Name)), nil
	}
	return false, nil
}

// newest is the highest comparable version of vs, "" when none is.
func newest(vs []string) string {
	best := ""
	for _, v := range vs {
		if comparableVersion.MatchString(v) && (best == "" || versionOrder(strings.TrimPrefix(v, "v"), strings.TrimPrefix(best, "v")) > 0) {
			best = v
		}
	}
	return best
}

// pinnedAt reads the versions change c's edit would overwrite at the fold.
// None when the pin cannot be read: the edit then goes ahead as it did.
func pinnedAt(in bumpInputs, c Change, poms []string) ([]string, error) {
	if c.Ecosystem == EcoGitlink {
		if in.linked == nil {
			return nil, nil
		}
		tag, err := in.linked(c.ManifestPath, c.Name)
		if err != nil || tag == "" {
			return nil, unreadable(err)
		}
		return []string{tag}, nil
	}
	read := func(p string) ([]byte, error) {
		if in.read == nil {
			return nil, nil
		}
		b, err := in.read(p)
		return b, unreadable(err)
	}
	loc := text(c.Location)
	switch c.Ecosystem {
	case EcoDocker:
		content, err := read(c.ManifestPath)
		if content == nil {
			return nil, err
		}
		if arg, ok := strings.CutPrefix(loc, "arg:"); ok {
			return oneOf(dockerArgTags(string(content), arg, c.Name)), nil
		}
		return oneOf(dockerFromTags(string(content), c.Name)), nil
	case EcoGo:
		content, err := read(c.ManifestPath)
		if content == nil {
			return nil, err
		}
		if mod, ok := parseGoMod(content); ok && mod.all[c.Name] != "" {
			return []string{mod.all[c.Name]}, nil
		}
	case EcoNpm:
		content, err := read(c.ManifestPath)
		if content == nil {
			return nil, err
		}
		return npmPinned(content, c.Name), nil
	case EcoMaven:
		kind, rest, _ := strings.Cut(loc, ":")
		if isCatalog(c.ManifestPath) {
			content, err := read(c.ManifestPath)
			if content == nil {
				return nil, err
			}
			cat, cerr := readCatalog(c.ManifestPath, content)
			if cerr != nil {
				return nil, nil
			}
			return cat.pinned(kind, rest), nil
		}
		switch kind {
		case "property":
			var defs []string
			for _, p := range poms {
				content, err := read(p)
				if content == nil {
					if err != nil {
						return nil, err
					}
					continue
				}
				scan, serr := scanPom(p, content, rest)
				if serr != nil {
					return nil, nil
				}
				for _, d := range scan.defs {
					defs = append(defs, strings.TrimSpace(string(content[d.start:d.end])))
				}
			}
			return oneOf(defs), nil
		case "dependency":
			content, err := read(c.ManifestPath)
			if content == nil {
				return nil, err
			}
			scan, serr := scanPom(c.ManifestPath, content, "")
			if serr != nil {
				return nil, nil
			}
			var vs []string
			for _, s := range scan.pins[rest] {
				vs = append(vs, strings.TrimSpace(string(content[s.start:s.end])))
			}
			return vs, nil
		}
		// A pact adopt adds a pin and never moves one.
	}
	return nil, nil
}

// unreadable keeps an error the bump must wait on (a githost that does not
// answer) and drops a refusal (the fold tracks no such file): the edit's own
// planning refuses that, as it did.
func unreadable(err error) error {
	var refused *Refusal
	if err == nil || errors.As(err, &refused) {
		return nil
	}
	return err
}

// oneOf is vs when it holds exactly one value, as the edit itself demands.
func oneOf(vs []string) []string {
	if len(vs) != 1 {
		return nil
	}
	return vs
}

var (
	dockerFrom = regexp.MustCompile(`^[ \t]*[Ff][Rr][Oo][Mm][ \t]+(?:--[^ \t]+[ \t]+)*`)
	blankRun   = regexp.MustCompile(`[ \t]`)
)

// stripDockerHost steps over an optional leading registry host segment in rest,
// matching bump-from.awk and bump-arg.awk.
func stripDockerHost(rest string) string {
	if slash := strings.IndexByte(rest, '/'); slash > 0 {
		first := rest[:slash]
		if !strings.ContainsAny(first, " \t") &&
			(strings.ContainsAny(first, ".:$") || first == "localhost") &&
			strings.Count(first, "{") == strings.Count(first, "}") {
			return rest[slash+1:]
		}
	}
	return rest
}

// tagOf is the tag of `<img>:<tag>[ ...]` in rest, as bump-from.awk and
// bump-arg.awk cut it, without a digest.
func tagOf(rest, img string) (string, bool) {
	tail, ok := strings.CutPrefix(rest, img+":")
	if !ok {
		return "", false
	}
	if i := blankRun.FindStringIndex(tail); i != nil {
		tail = tail[:i[0]]
	}
	tag, _, _ := strings.Cut(tail, "@")
	return tag, true
}

// dockerFromTags are the tags of every FROM line bump-from.awk edits.
func dockerFromTags(content, img string) []string {
	var tags []string
	for _, line := range strings.Split(content, "\n") {
		if loc := dockerFrom.FindStringIndex(line); loc != nil {
			if tag, ok := tagOf(stripDockerHost(line[loc[1]:]), img); ok {
				tags = append(tags, tag)
			}
		}
	}
	return tags
}

// dockerArgTags are the tags of every ARG line bump-arg.awk edits.
func dockerArgTags(content, arg, img string) []string {
	if !argName.MatchString(arg) {
		return nil
	}
	re := regexp.MustCompile(`^[ \t]*[Aa][Rr][Gg][ \t]+` + arg + `=`)
	var tags []string
	for _, line := range strings.Split(content, "\n") {
		loc := re.FindStringIndex(line)
		if loc == nil {
			continue
		}
		if tag, ok := tagOf(stripDockerHost(line[loc[1]:]), img); ok {
			tags = append(tags, tag)
		}
	}
	return tags
}

// npmPinned is the version name's specifier names, without its ^ or ~.
func npmPinned(content []byte, name string) []string {
	var m map[string]any
	if json.Unmarshal(content, &m) != nil {
		return nil
	}
	var vs []string
	for _, section := range npmSections {
		deps, _ := m[section].(map[string]any)
		for dep, spec := range deps {
			if s, ok := spec.(string); ok && strings.EqualFold(dep, name) {
				vs = append(vs, strings.TrimLeft(s, "^~"))
			}
		}
	}
	return oneOf(vs)
}

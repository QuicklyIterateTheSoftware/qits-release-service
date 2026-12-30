package dsl

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
	"qits.wohlben.eu/qits-system-golib/leases"

	"qits.wohlben.eu/qits-release-service/internal/strict"
)

// Error is a parse or compose error. It names the file and, when known, the
// line.
type Error struct {
	Source string
	Line   int
	Msg    string
}

func (e *Error) Error() string {
	if e.Line > 0 {
		return fmt.Sprintf("%s:%d: %s", e.Source, e.Line, e.Msg)
	}
	return e.Source + ": " + e.Msg
}

func errAt(source string, n *yaml.Node, format string, args ...any) error {
	line := 0
	if n != nil {
		line = n.Line
	}
	return &Error{Source: source, Line: line, Msg: fmt.Sprintf(format, args...)}
}

var (
	archetypeName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	userName      = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	imageRef      = regexp.MustCompile(`^qits/build-images/[a-z0-9][a-z0-9._-]*(:[A-Za-z0-9._-]+|@sha256:[0-9a-f]{64})$`)
)

// ParseArchetype parses an archetype file. name is the name it is known by
// (its file name); the file must say the same in archetype:.
func ParseArchetype(source, name string, content []byte) (Archetype, error) {
	root, err := load(source, content)
	if err != nil {
		return Archetype{}, err
	}
	a := Archetype{Source: source, Steps: map[Phase][]Step{}}
	allowed := []string{"archetype", "defaults", "memory-probe", "checkout", "dependencies", "build", "publish"}
	err = eachKey(source, root, allowed, func(key string, k, v *yaml.Node) error {
		switch key {
		case "archetype":
			s, err := str(source, v, "archetype")
			if err != nil {
				return err
			}
			if s != name {
				return errAt(source, v, "archetype: is %q, and the file is %q: they must be the same", s, name)
			}
			a.Name = s
		case "defaults":
			d, err := parseDefaults(source, v)
			if err != nil {
				return err
			}
			a.Defaults = d
		case "memory-probe":
			p, err := boolean(source, v, "memory-probe")
			if err != nil {
				return err
			}
			a.MemoryProbe = p
		default:
			steps, err := parseSteps(source, Phase(key), v, false)
			if err != nil {
				return err
			}
			a.Steps[Phase(key)] = steps
		}
		return nil
	})
	if err != nil {
		return Archetype{}, err
	}
	if a.Name == "" {
		return Archetype{}, &Error{Source: source, Msg: "archetype: is missing; it names the archetype, " + strconv.Quote(name)}
	}
	if !archetypeName.MatchString(a.Name) {
		return Archetype{}, &Error{Source: source, Msg: fmt.Sprintf("archetype: %q is not a lowercase slug", a.Name)}
	}
	if len(a.Steps[Build]) == 0 {
		return Archetype{}, &Error{Source: source, Msg: "an archetype declares at least one build step"}
	}
	return a, nil
}

// ParseOverrides parses a repository's .config/qits/release-steps.yml.
func ParseOverrides(source string, content []byte) (Overrides, error) {
	root, err := load(source, content)
	if err != nil {
		return Overrides{}, err
	}
	o := Overrides{Source: source, Memory: map[StepRef]int{}, Steps: map[Phase][]Step{}}
	allowed := []string{"memory", "checkout", "dependencies", "build", "publish"}
	err = eachKey(source, root, allowed, func(key string, k, v *yaml.Node) error {
		if key != "memory" {
			steps, err := parseSteps(source, Phase(key), v, true)
			if err != nil {
				return err
			}
			o.Steps[Phase(key)] = steps
			return nil
		}
		if v.Kind != yaml.MappingNode {
			return errAt(source, v, "memory: is a mapping of <phase>/<step name>: <MB>, for example \"build/build and test: 8000\"")
		}
		for i := 0; i < len(v.Content); i += 2 {
			rk, rv := v.Content[i], v.Content[i+1]
			ref, err := parseRef(source, rk)
			if err != nil {
				return err
			}
			if !ref.Phase.Leased() && ref.Phase != Dependencies {
				return errAt(source, rk, "memory: %s: a %s step leases no memory; it runs under the fixed %d MB limit", ref, ref.Phase, FixedLimitMB)
			}
			mb, err := memory(source, rv, ref.String())
			if err != nil {
				return err
			}
			if _, dup := o.Memory[ref]; dup {
				return errAt(source, rk, "memory: names %s twice", ref)
			}
			o.Memory[ref] = mb
		}
		return nil
	})
	if err != nil {
		return Overrides{}, err
	}
	return o, nil
}

func load(source string, content []byte) (*yaml.Node, error) {
	if err := strict.YAML(content); err != nil {
		return nil, &Error{Source: source, Msg: "refused: " + err.Error()}
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return nil, &Error{Source: source, Msg: "not YAML: " + err.Error()}
	}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		return nil, &Error{Source: source, Msg: "the file is empty"}
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, errAt(source, root, "the file is a mapping of keys")
	}
	return root, nil
}

// eachKey calls fn for each key of a mapping, refusing an unknown or a
// repeated key.
func eachKey(source string, m *yaml.Node, allowed []string, fn func(key string, k, v *yaml.Node) error) error {
	seen := map[string]bool{}
	for i := 0; i < len(m.Content); i += 2 {
		k, v := m.Content[i], m.Content[i+1]
		if k.Kind != yaml.ScalarNode || !slices.Contains(allowed, k.Value) {
			return errAt(source, k, "unknown key %q; the keys here are %s", k.Value, strings.Join(allowed, ", "))
		}
		if seen[k.Value] {
			return errAt(source, k, "%s: is declared twice", k.Value)
		}
		seen[k.Value] = true
		if err := fn(k.Value, k, v); err != nil {
			return err
		}
	}
	return nil
}

func parseDefaults(source string, v *yaml.Node) (Defaults, error) {
	var d Defaults
	if v.Kind != yaml.MappingNode {
		return d, errAt(source, v, "defaults: is a mapping of image, user and timeout")
	}
	err := eachKey(source, v, []string{"image", "user", "timeout"}, func(key string, k, v *yaml.Node) error {
		var err error
		switch key {
		case "image":
			d.Image, err = image(source, v)
		case "user":
			d.User, err = user(source, v)
		case "timeout":
			d.TimeoutSeconds, err = timeout(source, v)
		}
		return err
	})
	return d, err
}

func parseSteps(source string, phase Phase, v *yaml.Node, override bool) ([]Step, error) {
	if v.Kind != yaml.SequenceNode || len(v.Content) == 0 {
		return nil, errAt(source, v, "%s: is a list of steps; omit the key for none", phase)
	}
	var steps []Step
	names := map[string]bool{}
	for _, n := range v.Content {
		s, err := parseStep(source, phase, n, override)
		if err != nil {
			return nil, err
		}
		if names[s.Name] {
			return nil, errAt(source, n, "%s: two steps are named %q; a name is unique within its phase", phase, s.Name)
		}
		names[s.Name] = true
		steps = append(steps, s)
	}
	return steps, nil
}

func parseStep(source string, phase Phase, n *yaml.Node, override bool) (Step, error) {
	var s Step
	if n.Kind != yaml.MappingNode {
		return s, errAt(source, n, "%s: a step is a mapping with at least name and script", phase)
	}
	allowed := []string{"name", "image", "user", "timeout", "memory", "key", "buildkit", "check-outputs", "script"}
	if override {
		allowed = append(allowed, "before", "after", "writes")
	} else {
		allowed = append(allowed, "requires", "only-when-declared", "makes")
	}
	var memoryNode, keyNode, buildkitNode, checkNode, madeNode, onlyNode *yaml.Node
	err := eachKey(source, n, allowed, func(key string, k, v *yaml.Node) error {
		var err error
		switch key {
		case "name":
			s.Name, err = str(source, v, "name")
			if err == nil && strings.Contains(s.Name, "/") {
				err = errAt(source, v, "name: %q has a /; a step is named <phase>/<name>, so a name has none", s.Name)
			}
		case "image":
			s.Image, err = image(source, v)
		case "user":
			s.User, err = user(source, v)
		case "timeout":
			s.TimeoutSeconds, err = timeout(source, v)
		case "memory":
			memoryNode = k
			s.MemoryMB, err = memory(source, v, "memory")
		case "key":
			keyNode = k
			s.Key, err = globs(source, v)
		case "buildkit":
			buildkitNode = k
			s.Buildkit, err = boolean(source, v, "buildkit")
		case "check-outputs":
			checkNode = k
			s.CheckOutputs, err = outputKinds(source, v)
		case "script":
			s.Script, err = str(source, v, "script")
		case "before":
			s.Before, err = str(source, v, "before")
		case "after":
			s.After, err = str(source, v, "after")
		case "requires":
			s.Requires, err = stepRequires(source, v)
		case "only-when-declared":
			onlyNode = k
			s.OnlyWhenDeclared, err = boolean(source, v, "only-when-declared")
		case "makes":
			madeNode = k
			s.Makes, err = makes(source, v)
		case "writes":
			madeNode = k
			s.Writes, err = writes(source, v)
		}
		return err
	})
	if err != nil {
		return s, err
	}
	where := fmt.Sprintf("%s step %q", phase, s.Name)
	switch {
	case s.Name == "":
		return s, errAt(source, n, "%s: a step needs a name", phase)
	case override && phase == Checkout:
		// It would run in the standing preparer, as the user of every
		// request's platform steps (qits-4387).
		return s, errAt(source, n, "%s: the checkout phase is the platform's; a repository's own steps belong in the dependencies phase", where)
	case strings.TrimSpace(s.Script) == "":
		return s, errAt(source, n, "%s needs a script", where)
	case s.Before != "" && s.After != "":
		return s, errAt(source, n, "%s names both before: and after:; give one", where)
	}
	if phase.Leased() {
		if memoryNode == nil && !override {
			return s, errAt(source, n, "%s needs memory: in MB, the memory its lease takes (4 GB is 4000)", where)
		}
		if keyNode != nil {
			return s, errAt(source, keyNode, "%s: key: is for dependency steps only", where)
		}
	} else {
		if memoryNode != nil && phase != Dependencies {
			return s, errAt(source, memoryNode, "%s: memory: is for dependency, build and publish steps; a %s step leases no memory and runs under the fixed %d MB limit", where, phase, FixedLimitMB)
		}
		if buildkitNode != nil && s.Buildkit {
			return s, errAt(source, buildkitNode, "%s: buildkit: is for build and publish steps", where)
		}
		if phase == Dependencies && keyNode == nil {
			return s, errAt(source, n, "%s needs key:, the lockfiles whose change makes it run again (for example [\"**/package-lock.json\"])", where)
		}
		if phase == Checkout && keyNode != nil {
			return s, errAt(source, keyNode, "%s: key: is for dependency steps only", where)
		}
	}
	if checkNode != nil && phase != Build {
		return s, errAt(source, checkNode, "%s: check-outputs: is for build steps only", where)
	}
	if madeNode != nil && phase != Publish {
		return s, errAt(source, madeNode, "%s: %s: is for publish steps only: a release stages what they leave", where, madeNode.Value)
	}
	if s.OnlyWhenDeclared && len(s.Makes) == 0 {
		return s, errAt(source, onlyNode, "%s: only-when-declared: needs makes:, which names the artifacts' types", where)
	}
	return s, nil
}

// makeTypes are the types of release.yml's artifacts whose files a release
// stages.
var makeTypes = []string{"maven", "npm", "go", "daemon", "docs", "apk"}

// makes reads an archetype step's makes: (qits-5801).
func makes(source string, v *yaml.Node) ([]Makes, error) {
	const example = "makes: is a list of what the step makes, for example [{ type: npm, file: declared, sbom: sbom.json }]"
	if v.Kind != yaml.SequenceNode || len(v.Content) == 0 {
		return nil, errAt(source, v, example)
	}
	var out []Makes
	for _, n := range v.Content {
		if n.Kind != yaml.MappingNode {
			return nil, errAt(source, n, example)
		}
		var m Makes
		err := eachKey(source, n, []string{"type", "file", "sbom"}, func(key string, k, v *yaml.Node) error {
			s, err := str(source, v, key)
			if err != nil {
				return err
			}
			switch {
			case key == "type" && !slices.Contains(makeTypes, s):
				return errAt(source, v, "makes: type: %q is no type a release stages; they are %s", s, strings.Join(makeTypes, ", "))
			case key == "type":
				m.Type = s
				return nil
			case s != MakesDeclared && !worktreePath(strings.TrimPrefix(s, "{path}/")):
				return errAt(source, v, "makes: %s: is %q or a clean path in the worktree, got %q", key, MakesDeclared, s)
			case key == "file":
				m.File = s
			default:
				m.Sbom = s
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if m.Type == "" || m.File == "" && m.Sbom == "" {
			return nil, errAt(source, n, "makes: an entry needs type: and file: or sbom:")
		}
		out = append(out, m)
	}
	return out, nil
}

// writes reads a repository step's writes: (qits-5801).
func writes(source string, v *yaml.Node) ([]string, error) {
	if v.Kind != yaml.SequenceNode || len(v.Content) == 0 {
		return nil, errAt(source, v, "writes: is a list of the files the step leaves in the worktree, for example [golib/.sbom/sbom.json]")
	}
	var out []string
	for _, n := range v.Content {
		if n.Kind != yaml.ScalarNode || !worktreePath(strings.ReplaceAll(n.Value, VersionMark, "0")) {
			return nil, errAt(source, n, "writes: %q is no clean path in the worktree, relative and without ..; the release's version is written %s", n.Value, VersionMark)
		}
		if slices.Contains(out, n.Value) {
			return nil, errAt(source, n, "writes: names %q twice", n.Value)
		}
		out = append(out, n.Value)
	}
	return out, nil
}

// worktreePath says whether p is a clean path inside the worktree and not the
// worktree itself.
func worktreePath(p string) bool { return p != "." && cleanRelPath(p) }

// stepRequires reads an archetype step's requires: (qits-4188), the
// capabilities release.yml's requires: must list for the step to be in the
// plan. Each is one of leases.Capabilities, named once.
func stepRequires(source string, v *yaml.Node) ([]string, error) {
	known := strings.Join(leases.Capabilities, ", ")
	if v.Kind != yaml.SequenceNode || len(v.Content) == 0 {
		return nil, errAt(source, v, "requires: is a non-empty list of capabilities, for example requires: [kvm] (known: %s)", known)
	}
	var out []string
	for _, c := range v.Content {
		if c.Kind != yaml.ScalarNode || c.Tag != "!!str" {
			return nil, errAt(source, c, "requires: holds capability names, for example requires: [kvm] (known: %s)", known)
		}
		out = append(out, c.Value)
		if err := leases.ValidateRequires(out); err != nil {
			return nil, errAt(source, c, "requires: %v", err)
		}
	}
	return out, nil
}

func parseRef(source string, n *yaml.Node) (StepRef, error) {
	phase, name, ok := strings.Cut(n.Value, "/")
	ref := StepRef{Phase(phase), name}
	if n.Kind != yaml.ScalarNode || !ok || name == "" || !ref.Phase.valid() {
		return ref, errAt(source, n, "%q does not name a step; write <phase>/<step name>, for example build/build and test", n.Value)
	}
	return ref, nil
}

func str(source string, v *yaml.Node, key string) (string, error) {
	if v.Kind != yaml.ScalarNode || v.Tag == "!!null" || strings.TrimSpace(v.Value) == "" {
		return "", errAt(source, v, "%s: is a text and cannot be empty", key)
	}
	if key == "script" {
		return v.Value, nil
	}
	return strings.TrimSpace(v.Value), nil
}

func boolean(source string, v *yaml.Node, key string) (bool, error) {
	if v.Kind != yaml.ScalarNode || v.Tag != "!!bool" {
		return false, errAt(source, v, "%s: is true or false", key)
	}
	return v.Value == "true", nil
}

func integer(source string, v *yaml.Node, key string) (int, error) {
	if v.Kind != yaml.ScalarNode || v.Tag != "!!int" {
		return 0, errAt(source, v, "%s: is a whole number, got %q", key, v.Value)
	}
	i, err := strconv.Atoi(v.Value)
	if err != nil {
		return 0, errAt(source, v, "%s: is a whole number, got %q", key, v.Value)
	}
	return i, nil
}

func memory(source string, v *yaml.Node, key string) (int, error) {
	mb, err := integer(source, v, key)
	if err != nil {
		return 0, errAt(source, v, "%s: is the memory in MB, a whole number (4 GB is 4000), got %q", key, v.Value)
	}
	if mb < 1 || mb > MaxMemoryMB {
		return 0, errAt(source, v, "%s: %d MB is out of range; give 1 to %d", key, mb, MaxMemoryMB)
	}
	return mb, nil
}

func timeout(source string, v *yaml.Node) (int, error) {
	s, err := integer(source, v, "timeout")
	if err != nil {
		return 0, errAt(source, v, "timeout: is in seconds, a whole number, got %q", v.Value)
	}
	if s < 1 || s > MaxTimeoutSeconds {
		return 0, errAt(source, v, "timeout: %d seconds is out of range; give 1 to %d", s, MaxTimeoutSeconds)
	}
	return s, nil
}

func image(source string, v *yaml.Node) (string, error) {
	s, err := str(source, v, "image")
	if err != nil {
		return "", err
	}
	if !imageRef.MatchString(s) {
		return "", errAt(source, v, "image: %q is not an image under %s with a tag or digest (for example %s)", s, ImagePrefix, DefaultImage)
	}
	return s, nil
}

func user(source string, v *yaml.Node) (string, error) {
	s, err := str(source, v, "user")
	if err != nil {
		return "", err
	}
	if s == "root" || s == "0" || strings.HasPrefix(s, "0:") {
		return "", errAt(source, v, "user: a step never runs as root")
	}
	if !userName.MatchString(s) {
		return "", errAt(source, v, "user: %q is not a user name", s)
	}
	return s, nil
}

func outputKinds(source string, v *yaml.Node) ([]string, error) {
	if v.Kind != yaml.SequenceNode || len(v.Content) == 0 {
		return nil, errAt(source, v, "check-outputs: is a list of %s", strings.Join(OutputKinds, ", "))
	}
	var kinds []string
	for _, n := range v.Content {
		if n.Kind != yaml.ScalarNode || !slices.Contains(OutputKinds, n.Value) {
			return nil, errAt(source, n, "check-outputs: %q is not a kind; the kinds are %s", n.Value, strings.Join(OutputKinds, ", "))
		}
		if slices.Contains(kinds, n.Value) {
			return nil, errAt(source, n, "check-outputs: names %q twice", n.Value)
		}
		kinds = append(kinds, n.Value)
	}
	return kinds, nil
}

func globs(source string, v *yaml.Node) ([]string, error) {
	if v.Kind != yaml.SequenceNode || len(v.Content) == 0 {
		return nil, errAt(source, v, "key: is a list of lockfile globs, for example [\"**/package-lock.json\"]")
	}
	var out []string
	for _, n := range v.Content {
		if n.Kind != yaml.ScalarNode {
			return nil, errAt(source, n, "key: each entry is a glob")
		}
		if err := ValidGlob(n.Value); err != nil {
			return nil, errAt(source, n, "key: %v", err)
		}
		out = append(out, n.Value)
	}
	return out, nil
}

// ValidGlob checks a key glob: a relative path inside the worktree, with
// *, ? and [] in a segment and ** as a whole segment.
func ValidGlob(g string) error {
	if g == "" || strings.HasPrefix(g, "/") {
		return fmt.Errorf("%q is not a relative path", g)
	}
	for _, seg := range strings.Split(g, "/") {
		switch {
		case seg == "" || seg == "." || seg == "..":
			return fmt.Errorf("%q has an empty, . or .. segment", g)
		case seg == "**":
		case strings.Contains(seg, "**"):
			return fmt.Errorf("%q: ** is a whole segment", g)
		default:
			if _, err := path.Match(seg, ""); err != nil {
				return fmt.Errorf("%q: %v", g, err)
			}
		}
	}
	return nil
}

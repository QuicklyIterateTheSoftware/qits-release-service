// Package origins holds the lockfile origin check (qits-731): every
// JavaScript lockfile in a worktree resolves from the platform's two
// registries. A package manager fetches from what its lockfile names, not
// from the configured registry, so a lockfile is a list of addresses.
//
// The check parses each lockfile with a real JSON or YAML parser, so no
// escape, quoting or YAML form hides an address. It fails closed: a lockfile
// it cannot read, parse or understand is a refusal, as is a lockfile kind it
// does not read (yarn, bun).
//
// The same walk holds a repository of the project qits to the rule of
// qits-5177: it names no module or package that another project releases,
// in any go.mod, go.work, go.sum, package.json, package-lock.json,
// npm-shrinkwrap.json or pnpm-lock.yaml. A name says nothing of its project
// (the nodes module has the platform's prefix and scope), so qits-release
// reads which artifacts those are, from qits-maintenance and the githost's
// repository rows, and tells the step (QITS_FOREIGN_PACKAGES); the step has
// no token to ask. A Go module matches under either platform prefix, an npm
// package by its name. Only a request of the project qits is told, so
// another project may name qits modules. When qits-release could not read
// them it says why instead (QITS_FOREIGN_PACKAGES_UNKNOWN) and the step
// checks the origins alone: waiting would stop qits-maintenance releasing
// its own fix. A go.mod or package.json that does not parse names nothing
// a tool fetches, and is passed.
//
// It runs inside qits-release, as the plan's builtin "check-lockfile-origins"
// (dsl.BuiltinLockfileOrigins), because the step images carry no YAML parser.
// The runner gives it the worktree as an fs.FS.
package origins

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Pruned are the directory names the check never enters: installed
// packages, build output and git's own store.
var Pruned = []string{"node_modules", "target", ".git"}

// Read are the lockfiles the check reads; Refused are the lockfiles it
// cannot read, so their presence fails the check.
var (
	Read    = []string{"package-lock.json", "npm-shrinkwrap.json", "pnpm-lock.yaml"}
	Refused = []string{"yarn.lock", "bun.lock", "bun.lockb"}
)

// maxLinkDepth is how many linked directories deep the walk follows.
const maxLinkDepth = 4

// maxLockfile is the largest lockfile the check reads (64 MB).
const maxLockfile = 64 << 20

// Problem is one refusal: the lockfile (or directory) and why.
type Problem struct {
	Path   string
	Reason string
	// Foreign are the addresses outside the registries, at most five.
	Foreign []string
	// Count is how many foreign addresses there are in all.
	Count int
	// Message, where it is set, is the whole refusal: a module or package
	// of another project (qits-5177).
	Message string
}

func (p Problem) String() string {
	if p.Message != "" {
		return p.Message
	}
	if p.Count == 0 {
		return p.Path + ": " + p.Reason
	}
	s := fmt.Sprintf("%s resolves %d package(s) outside the platform's registries:", p.Path, p.Count)
	for _, f := range p.Foreign {
		s += "\n  " + f
	}
	return s
}

// Error is the check's refusal, every problem in path order.
type Error struct {
	Problems []Problem
	Registry string
	// Sources is the registry the sources name, where it is another one.
	Sources string
}

func (e *Error) Error() string {
	var b strings.Builder
	origins := false
	for _, p := range e.Problems {
		b.WriteString("qits-release: " + p.String() + "\n")
		origins = origins || p.Message == ""
	}
	if !origins {
		return strings.TrimSuffix(b.String(), "\n")
	}
	only := " only"
	if e.Sources != "" {
		only += " (npm's also from " + e.Sources + ", as the sources do)"
	}
	b.WriteString("qits-release: a lockfile here must resolve from " + e.Registry + only +
		", and be one this check reads (package-lock.json, npm-shrinkwrap.json, pnpm-lock.yaml). " +
		"No lockfile is rewritten on this platform: regenerate it against the public registries (npm_config_registry=" +
		e.Registry + "artifacts/npm/npmjs/, npm_config_@qits:registry=" + e.Registry + "artifacts/npm/npm/) and commit it.")
	return b.String()
}

// modulePrefix is what QITS_GO_MODULE_PREFIX may be, as internal/config takes
// it: checked again, because it becomes an address here.
var modulePrefix = regexp.MustCompile(`^qits(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?){2,}$`)

// Check reads every lockfile of the worktree fsys. domain is the
// platform's domain (QITS_DOMAIN). goModulePrefix, "" for the domain's own,
// is qits.<the sources' domain>: a package-lock.json may then also name that
// platform's registry (qits-4826), as npm fetches from this one all the same.
// It returns nil, the number of lockfiles read, or an *Error naming every
// problem. It checks no names: CheckWith does, when it is given them.
func Check(fsys fs.FS, domain, goModulePrefix string) (int, error) {
	counts, err := CheckWith(fsys, Options{Domain: domain, GoModulePrefix: goModulePrefix})
	return counts.Lockfiles, err
}

// Options are what CheckWith checks a worktree against.
type Options struct {
	// Domain is the platform's domain (QITS_DOMAIN).
	Domain string
	// GoModulePrefix is QITS_GO_MODULE_PREFIX, "" for the domain's own.
	GoModulePrefix string
	// Foreign are the go and npm artifacts of other projects (qits-5177).
	// Nil checks no names at all and reads no Go file; empty reads them
	// and finds none.
	Foreign []Package
}

// Counts are what CheckWith read.
type Counts struct {
	// Lockfiles are the lockfiles whose origins were checked.
	Lockfiles int
	// Manifests are the files whose names were checked against the
	// foreign set (go.mod, go.work, go.sum, package.json and the
	// lockfiles), 0 when there was none.
	Manifests int
}

// CheckWith is Check with the options: with a foreign set it also refuses
// every manifest or lockfile that names one of its modules or packages.
func CheckWith(fsys fs.FS, o Options) (Counts, error) {
	domain, goModulePrefix := o.Domain, o.GoModulePrefix
	if strings.TrimSpace(domain) == "" {
		return Counts{}, errors.New("qits-release: no QITS_DOMAIN, so no lockfile origin can be checked")
	}
	c := &checker{
		fsys:     fsys,
		registry: "https://registry.qits." + domain + "/",
	}
	if goModulePrefix != "" && goModulePrefix != "qits."+domain {
		if !modulePrefix.MatchString(goModulePrefix) {
			return Counts{}, fmt.Errorf("qits-release: the module prefix %q names no domain, so no lockfile origin can be checked", goModulePrefix)
		}
		c.sources = "https://registry." + goModulePrefix + "/"
	}
	if o.Foreign != nil {
		c.names = newForeignNames(o.Foreign, domain, goModulePrefix)
	}
	c.walk(".", 0)
	counts := Counts{Lockfiles: c.read, Manifests: c.manifests}
	if len(c.problems) == 0 {
		return counts, nil
	}
	sort.SliceStable(c.problems, func(i, j int) bool { return c.problems[i].Path < c.problems[j].Path })
	return counts, &Error{Problems: c.problems, Registry: c.registry, Sources: c.sources}
}

type checker struct {
	fsys     fs.FS
	registry string
	sources  string // the sources' registry, "" when it is this one
	problems []Problem
	read     int
	// names are the foreign modules and packages, nil when none are
	// checked; manifests counts the files read for them.
	names     *foreignNames
	manifests int
}

func (c *checker) refuse(p, reason string) {
	c.problems = append(c.problems, Problem{Path: p, Reason: reason})
}

// walk visits dir. A directory it cannot list is a refusal: it may hold a
// lockfile. A linked directory is walked too, up to maxLinkDepth deep.
func (c *checker) walk(dir string, links int) {
	entries, err := fs.ReadDir(c.fsys, dir)
	if err != nil {
		c.refuse(dir, "the directory cannot be read: "+err.Error())
		return
	}
	for _, e := range entries {
		name := e.Name()
		p := path.Join(dir, name)
		isDir := e.IsDir()
		if e.Type()&fs.ModeSymlink != 0 {
			info, err := fs.Stat(c.fsys, p)
			if err != nil {
				// It may be a lockfile or a directory of them: fail closed.
				c.refuse(p, "a link that cannot be followed inside the worktree, so what it holds is unchecked: "+err.Error())
				continue
			}
			isDir = info.IsDir()
			if isDir && !pruned(name) {
				if links >= maxLinkDepth {
					c.refuse(p, fmt.Sprintf("more than %d linked directories deep; the check stops here", maxLinkDepth))
					continue
				}
				c.walk(p, links+1)
				continue
			}
		}
		switch {
		case isDir:
			if !pruned(name) {
				c.walk(p, links)
			}
		case contains(Refused, name):
			c.refuse(p, "a lockfile this check cannot read, so its origins are unchecked; use npm (package-lock.json) or pnpm (pnpm-lock.yaml)")
		case contains(Read, name):
			c.lockfile(p, name)
		case c.names != nil && contains(Manifests, name):
			c.manifest(p, name)
		}
	}
}

func (c *checker) lockfile(p, name string) {
	data, err := c.readFile(p)
	if err != nil {
		c.refuse(p, "the lockfile cannot be read: "+err.Error())
		return
	}
	var foreign []string
	if name == "pnpm-lock.yaml" {
		foreign, err = c.pnpm(data)
	} else {
		foreign, err = c.npm(path.Dir(p), data)
	}
	if err != nil {
		c.refuse(p, "the lockfile cannot be checked: "+err.Error())
		return
	}
	c.read++
	if len(foreign) > 0 {
		c.problems = append(c.problems, Problem{Path: p, Foreign: foreign[:min(5, len(foreign))], Count: len(foreign)})
	}
	if c.names != nil {
		c.lockfileNames(p, name, data)
	}
}

func (c *checker) readFile(p string) ([]byte, error) {
	f, err := c.fsys.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxLockfile+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxLockfile {
		return nil, fmt.Errorf("larger than %d MB", maxLockfile>>20)
	}
	return data, nil
}

// gitShorthand matches the specs npm and pnpm fetch with git or from a
// code host, alone or after a package name: git+…, git:, github:, and git's
// user@host.name:path.
var gitShorthand = regexp.MustCompile(`^(@?[^@\s]+@)?(git\+|git:|github:|gitlab:|bitbucket:|gist:|[A-Za-z0-9._-]+@[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+:)`)

// foreign says whether v names a place outside the platform registry. A plain
// version, an npm: alias, a link: or file: path names none.
func (c *checker) foreign(v string) bool {
	if strings.HasPrefix(v, c.registry) {
		return false
	}
	return strings.Contains(v, "://") || gitShorthand.MatchString(strings.TrimSpace(v))
}

// npm reads a package-lock.json or npm-shrinkwrap.json, any lockfileVersion:
// every "resolved", "version" and "from" of every package entry, in
// "packages" and in the old nested "dependencies". Only these may name the
// sources' registry: every npm ci here replaces the host, and pnpm fetches a
// lockfile's tarball from the host it names.
func (c *checker) npm(dir string, data []byte) ([]string, error) {
	var doc map[string]any
	if err := strictJSON(data, &doc); err != nil {
		return nil, err
	}
	if doc == nil {
		return nil, errors.New("the lockfile is no JSON object")
	}
	v, ok := doc["lockfileVersion"].(float64)
	if !ok || v < 1 || v > 3 || v != float64(int(v)) {
		return nil, fmt.Errorf("lockfileVersion %v is not 1, 2 or 3", doc["lockfileVersion"])
	}
	var foreign []string
	if pkgs, ok := doc["packages"]; ok {
		m, ok := pkgs.(map[string]any)
		if !ok {
			return nil, errors.New(`"packages" is no object`)
		}
		for _, k := range sortedKeys(m) {
			f, err := c.npmEntry(dir, "packages."+k, m[k], false)
			if err != nil {
				return nil, err
			}
			foreign = append(foreign, f...)
		}
	}
	if deps, ok := doc["dependencies"]; ok {
		f, err := c.npmDependencies(dir, "dependencies", deps)
		if err != nil {
			return nil, err
		}
		foreign = append(foreign, f...)
	}
	return foreign, nil
}

// npmDependencies reads the nested "dependencies" of lockfileVersion 1 (and
// 2's copy of it): name → entry, each entry with its own "dependencies".
func (c *checker) npmDependencies(dir, where string, deps any) ([]string, error) {
	m, ok := deps.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s is no object", where)
	}
	var foreign []string
	for _, k := range sortedKeys(m) {
		f, err := c.npmEntry(dir, where+"."+k, m[k], true)
		if err != nil {
			return nil, err
		}
		foreign = append(foreign, f...)
	}
	return foreign, nil
}

// goldenMasters matches the entry of a provider's released recordings.
var goldenMasters = regexp.MustCompile(`@qits/[a-z0-9-]+-golden-masters$`)

// leaves says whether v is a path out of the checkout (qits-5150), as a
// lockfile in dir names it: npm writes `../x` for a linked directory and
// `file:../x.tgz` for a tarball, both from the lockfile's directory.
func leaves(dir, v string) bool {
	p, file := strings.CutPrefix(v, "file:")
	if strings.Contains(v, "://") || !file && !strings.HasPrefix(p, ".") && !path.IsAbs(p) {
		return false
	}
	if path.IsAbs(p) || strings.HasPrefix(p, "~") {
		return true
	}
	at := path.Join(dir, p)
	return at == ".." || strings.HasPrefix(at, "../")
}

func (c *checker) npmEntry(dir, where string, entry any, nested bool) ([]string, error) {
	e, ok := entry.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s is no object", where)
	}
	var foreign []string
	for _, field := range []string{"resolved", "version", "from"} {
		raw, ok := e[field]
		if !ok {
			continue
		}
		s, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("%s.%s is no string", where, field)
		}
		if leaves(dir, s) {
			return nil, fmt.Errorf("%s.%s is %s, a path outside this checkout: npm ci links or skips what is not there and still succeeds. "+
				"Depend on a released version; an override for local tests is never committed (qits help guide)", where, field, s)
		}
		if link, _ := e["link"].(bool); (link || strings.HasPrefix(s, "file:")) && goldenMasters.MatchString(where) {
			return nil, fmt.Errorf("%s.%s is %s, a directory or file of this checkout: golden masters come only from their provider's release. "+
				"An override for local tests is never committed (qits help guide)", where, field, s)
		}
		if c.foreign(s) && (c.sources == "" || !strings.HasPrefix(s, c.sources)) {
			foreign = append(foreign, s)
		}
	}
	if raw, ok := e["link"]; ok {
		if _, ok := raw.(bool); !ok {
			return nil, fmt.Errorf("%s.link is no true or false", where)
		}
	}
	if nested {
		if deps, ok := e["dependencies"]; ok {
			f, err := c.npmDependencies(dir, where+".dependencies", deps)
			if err != nil {
				return nil, err
			}
			foreign = append(foreign, f...)
		}
	}
	return foreign, nil
}

// strictJSON decodes one JSON value and refuses anything after it.
func strictJSON(data []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("no valid JSON: %w", err)
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("no valid JSON: more after the first value")
	}
	return nil
}

// resolutionKeys are the keys a pnpm resolution may hold.
var resolutionKeys = []string{"integrity", "tarball", "commit", "repo", "type", "directory", "path"}

// pnpm reads a pnpm-lock.yaml, every document of it: each "resolution"
// mapping wherever it sits, and every "version" scalar. Anchors, aliases,
// merge keys and tags are refused: pnpm writes none, and they could make a
// value mean something else to another reader.
func (c *checker) pnpm(data []byte) ([]string, error) {
	d := yaml.NewDecoder(bytes.NewReader(data))
	var foreign []string
	docs := 0
	for {
		var n yaml.Node
		err := d.Decode(&n)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("no valid YAML: %w", err)
		}
		docs++
		if len(n.Content) != 1 || n.Content[0].Kind != yaml.MappingNode {
			return nil, errors.New("a document of the lockfile is no mapping")
		}
		if err := plain(&n); err != nil {
			return nil, err
		}
		f, err := c.pnpmNode(n.Content[0], "")
		if err != nil {
			return nil, err
		}
		foreign = append(foreign, f...)
	}
	if docs == 0 {
		return nil, errors.New("the lockfile is empty")
	}
	return foreign, nil
}

// plain refuses anchors, aliases, merge keys, tags other than the core
// schema's own, and a key twice in one mapping.
func plain(n *yaml.Node) error {
	if n.Kind == yaml.AliasNode {
		return fmt.Errorf("line %d: an alias (*%s); this check reads no anchors or aliases", n.Line, n.Value)
	}
	if n.Anchor != "" {
		return fmt.Errorf("line %d: an anchor (&%s); this check reads no anchors or aliases", n.Line, n.Anchor)
	}
	switch n.Tag {
	case "", "!!str", "!!int", "!!float", "!!bool", "!!null", "!!map", "!!seq", "!!timestamp":
	case "!!merge":
		return fmt.Errorf("line %d: a merge key (<<); this check reads none", n.Line)
	default:
		return fmt.Errorf("line %d: the tag %s; this check reads none", n.Line, n.Tag)
	}
	if n.Kind == yaml.MappingNode {
		seen := map[string]bool{}
		for i := 0; i < len(n.Content); i += 2 {
			k := n.Content[i]
			if k.Kind == yaml.ScalarNode && seen[k.Value] {
				return fmt.Errorf("line %d: the key %q twice; readers disagree on which one counts", k.Line, k.Value)
			}
			seen[k.Value] = true
		}
	}
	for _, c := range n.Content {
		if err := plain(c); err != nil {
			return err
		}
	}
	return nil
}

func (c *checker) pnpmNode(n *yaml.Node, key string) ([]string, error) {
	var foreign []string
	switch n.Kind {
	case yaml.MappingNode:
		if key == "resolution" {
			return c.resolution(n)
		}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if k.Kind != yaml.ScalarNode {
				return nil, fmt.Errorf("line %d: a key that is no scalar", k.Line)
			}
			f, err := c.pnpmNode(v, k.Value)
			if err != nil {
				return nil, err
			}
			foreign = append(foreign, f...)
		}
	case yaml.SequenceNode:
		for _, item := range n.Content {
			f, err := c.pnpmNode(item, "")
			if err != nil {
				return nil, err
			}
			foreign = append(foreign, f...)
		}
	case yaml.ScalarNode:
		switch key {
		case "resolution":
			return nil, fmt.Errorf("line %d: a resolution that is no mapping", n.Line)
		case "version", "tarball", "repo":
			if c.foreign(n.Value) {
				foreign = append(foreign, n.Value)
			}
		}
	}
	return foreign, nil
}

// resolution reads one pnpm resolution: integrity only (the configured
// registry, which the archetypes set), a tarball, a directory, or a git
// repository, which is never one of the registries.
func (c *checker) resolution(n *yaml.Node) ([]string, error) {
	fields := map[string]string{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if !contains(resolutionKeys, k.Value) {
			return nil, fmt.Errorf("line %d: a resolution with %q, which this check does not know", k.Line, k.Value)
		}
		if v.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("line %d: the resolution's %s is no scalar", v.Line, k.Value)
		}
		fields[k.Value] = v.Value
	}
	var foreign []string
	switch t := fields["type"]; t {
	case "", "directory":
	case "git":
		if fields["repo"] == "" {
			return nil, fmt.Errorf("line %d: a git resolution without a repo", n.Line)
		}
	default:
		return nil, fmt.Errorf("line %d: a resolution of type %q, which this check does not know", n.Line, t)
	}
	if r, ok := fields["repo"]; ok && !strings.HasPrefix(r, c.registry) {
		foreign = append(foreign, r)
	}
	if t, ok := fields["tarball"]; ok && c.foreign(t) {
		foreign = append(foreign, t)
	}
	return foreign, nil
}

func pruned(name string) bool { return contains(Pruned, name) }

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

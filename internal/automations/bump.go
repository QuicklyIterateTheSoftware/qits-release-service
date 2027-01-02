package automations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/changelogs"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	rel "qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The dependency bump (Java DependencyBumpAutomation and qits-ci's
// automations/dependency-bump.yml, feature qits-3378). qits-maintenance
// decides what is owed and asks for the request with the change list
// (the open body's changes, qits:system only). This service resolves what
// Java's script resolved with a token beside the repository's code: a
// gitlink's tag to its commit (the githost's tags, in place of
// `git ls-remote`), a Go release calver to its module version, and the
// changelogs and tickets of `qits changelog bump-message` (the docs store,
// with this service's own bearer). The run step only edits manifests and
// lockfiles; the publish step writes the gitlinks and the message composed
// here.

// Change is one dependency a bump moves: Java's pending.Change, with the
// changelog qits-maintenance proved published (CiClient.changes).
type Change struct {
	Ecosystem    string     `json:"ecosystem"`
	ManifestPath string     `json:"manifestPath"`
	Name         string     `json:"name"`
	From         *string    `json:"from"`
	To           string     `json:"to"`
	Location     *string    `json:"location,omitempty"`
	Changelog    *Changelog `json:"changelog,omitempty"`
}

// Changelog names the published changelogs a change pulls in.
type Changelog struct {
	Repository string   `json:"repository"`
	Versions   []string `json:"versions"`
}

// The ecosystems of a change.
const (
	EcoMaven   = "maven"
	EcoNpm     = "npm"
	EcoDocker  = "docker"
	EcoGo      = "go"
	EcoGitlink = "gitlink"
)

// The platform's own coordinates (qits-maintenance's internal.* settings):
// a bump moves these and nothing else (owner ruling, qits-1164).
const (
	internalMavenGroup  = "eu.wohlben.qits"
	internalNpmScope    = "@qits/"
	internalImagePrefix = "qits/"
)

// The charsets of Java's script: a value outside them is refused, never
// quoted.
var (
	versionChars  = regexp.MustCompile(`^[0-9A-Za-z._+-]+$`)
	manifestChars = regexp.MustCompile(`^[0-9A-Za-z._/-]+$`)
	mavenName     = regexp.MustCompile(`^[0-9A-Za-z._:-]+$`)
	coordChars    = regexp.MustCompile(`^[0-9A-Za-z._-]+$`)
	npmName       = regexp.MustCompile(`^[@A-Za-z0-9._/-]+$`)
	argName       = regexp.MustCompile(`^[A-Za-z_][0-9A-Za-z_]*$`)
	repoName      = regexp.MustCompile(`^[0-9A-Za-z._-]+$`)
	goModuleChars = regexp.MustCompile(`^[0-9A-Za-z._~/-]+$`)
	fromChars     = regexp.MustCompile(`^[^\x00-\x1f\x7f]{0,200}$`)
	segment       = regexp.MustCompile(`^[A-Za-z0-9._~+:@-]+$`)
	ticketID      = regexp.MustCompile("^([A-Za-z0-9][A-Za-z0-9-]*)-([0-9]{1,18})$")
	ticketsLine   = regexp.MustCompile("^associated tickets:((?: `[A-Za-z0-9][A-Za-z0-9-]*-[0-9]{1,18}`)*)$")
	ticketInLine  = regexp.MustCompile("`([^`]+)`")
)

// Refusal is a bump the service will not run: the kind fails, naming it.
type Refusal struct{ Reason string }

func (r *Refusal) Error() string { return r.Reason }

func refusef(format string, args ...any) error { return &Refusal{Reason: fmt.Sprintf(format, args...)} }

func text(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// CheckChange refuses a change Java's script refuses, and every coordinate
// that is not the platform's own: a bump never moves a third-party
// dependency (owner ruling). goModulePrefix is what the platform's Go modules
// start with.
func CheckChange(c Change, goModulePrefix string) error {
	m, loc := c.ManifestPath, text(c.Location)
	switch {
	case !versionChars.MatchString(c.To):
		return refusef("refusing an implausible version: %s", c.To)
	case m == "" || strings.Contains(m, "..") || !manifestChars.MatchString(m) || !argSafe(m):
		return refusef("refusing an implausible manifest: %s", m)
	case !fromChars.MatchString(text(c.From)):
		return refusef("refusing an implausible from version of %s", c.Name)
	}
	base := path.Base(m)
	switch c.Ecosystem {
	case EcoMaven:
		if !mavenName.MatchString(c.Name) {
			return refusef("refusing an implausible dependency: %s", c.Name)
		}
		if group, _, _ := strings.Cut(c.Name, ":"); !internalGroup(group) {
			return refusef("refusing to bump %s: only the platform's own Maven groups (%s) are bumped", c.Name, internalMavenGroup)
		}
		if base != "pom.xml" && !isCatalog(m) {
			return refusef("refusing a Maven bump whose manifest is not a pom.xml or a Gradle version catalog: %s", m)
		}
		if isCatalog(m) && strings.HasPrefix(loc, "pact-adopt:") {
			return refusef("refusing a pact adopt in %s: a pact is adopted in a pom.xml", m)
		}
		switch kind, rest, _ := strings.Cut(loc, ":"); kind {
		case "property":
			if !coordChars.MatchString(rest) {
				return refusef("refusing an implausible property: %s", rest)
			}
		case "dependency", "pact-adopt":
			gid, aid, ok := strings.Cut(rest, ":")
			if !ok || !coordChars.MatchString(gid) || !coordChars.MatchString(aid) {
				return refusef("refusing implausible coordinates: %s", loc)
			}
			// The edit acts on the location's coordinates: they are the
			// name's, or an internal name could move a third party's pin.
			if kind == "dependency" && c.Name != rest {
				return refusef("refusing a dependency bump whose name %s is not its location's %s", c.Name, rest)
			}
			if kind == "pact-adopt" {
				consumer, provider, ok := strings.Cut(aid, "-pacts-")
				if c.Name != rest {
					return refusef("refusing a pact adopt whose name %s is not its location's %s", c.Name, rest)
				}
				if !ok || consumer == "" || provider == "" {
					return refusef("refusing to adopt %s: not a <consumer>-pacts-<provider> artifact", aid)
				}
			}
		default:
			return refusef("unknown maven location: %s", loc)
		}
	case EcoNpm:
		if !npmName.MatchString(c.Name) {
			return refusef("refusing an implausible dependency: %s", c.Name)
		}
		if !strings.HasPrefix(strings.ToLower(c.Name), internalNpmScope) {
			return refusef("refusing to bump %s: only the platform's own npm scope (%s) is bumped", c.Name, internalNpmScope)
		}
		if base != "package.json" {
			return refusef("refusing an npm bump whose manifest is not a package.json: %s", m)
		}
	case EcoDocker:
		if !npmName.MatchString(c.Name) {
			return refusef("refusing an implausible image: %s", c.Name)
		}
		if !strings.HasPrefix(c.Name, internalImagePrefix) {
			return refusef("refusing to bump %s: only the platform's own images (%s…) are bumped", c.Name, internalImagePrefix)
		}
		if base != "Dockerfile" && !strings.HasPrefix(base, "Dockerfile.") && !strings.HasSuffix(base, ".Dockerfile") {
			return refusef("refusing a docker bump whose manifest is not a Dockerfile: %s", m)
		}
		if arg, ok := strings.CutPrefix(loc, "arg:"); ok && !argName.MatchString(arg) {
			return refusef("refusing an implausible build argument: %s", arg)
		}
	case EcoGo:
		if goModulePrefix == "" || !strings.HasPrefix(c.Name, goModulePrefix+"/") || len(c.Name) == len(goModulePrefix)+1 {
			return refusef("refusing to bump %s: only the platform's own Go modules (%s/...) are bumped", c.Name, goModulePrefix)
		}
		if strings.HasSuffix(c.Name, "/") || strings.HasSuffix(c.Name, ".") || strings.Contains(c.Name, "//") ||
			strings.Contains(c.Name, "/.") || strings.Contains(c.Name, "./") || !goModuleChars.MatchString(c.Name) {
			return refusef("refusing an implausible Go module path: %s", c.Name)
		}
		if base != "go.mod" {
			return refusef("refusing a Go bump whose manifest is not a go.mod: %s", m)
		}
		if _, err := GoVersion(c.To); err != nil {
			return err
		}
	case EcoGitlink:
		// A gitlink is a repository of the platform's own githost by
		// construction; Bump checks the sibling is in the project.
		if !repoName.MatchString(c.Name) {
			return refusef("refusing an implausible submodule: %s", c.Name)
		}
	default:
		return refusef("unknown ecosystem: %s", c.Ecosystem)
	}
	if c.Changelog != nil {
		if !segment.MatchString(c.Changelog.Repository) {
			return refusef("the changelog repository %q of %s is not a repository name", c.Changelog.Repository, c.Name)
		}
		for _, v := range c.Changelog.Versions {
			if !segment.MatchString(v) {
				return refusef("the changelog version %q of %s is not a version", v, c.Name)
			}
		}
	}
	return nil
}

// GoVersion is a Go module's version as Java's script spells it: a
// v0.<YYYYMMDD>.<time> as is, a release calver <YYYY>.<MDD>.<time> mapped
// to it (2026.1204.81632 is v0.20261204.81632), each checked as the one
// shape a platform release has.
func GoVersion(to string) (string, error) {
	version := to
	if !strings.HasPrefix(to, "v0.") {
		parts := strings.Split(to, ".")
		if len(parts) != 3 || len(parts[0]) != 4 || !digits(parts[0]) || len(parts[1]) < 1 || len(parts[1]) > 4 ||
			!digits(parts[1]) || parts[2] == "" || !digits(parts[2]) {
			return "", refusef("refusing a Go version that is neither v0.<YYYYMMDD>.<time> nor a release calver: %s", to)
		}
		monthday, _ := strconv.Atoi(parts[1])
		t := strings.TrimLeft(parts[2], "0")
		if t == "" {
			t = "0"
		}
		version = fmt.Sprintf("v0.%s%02d%02d.%s", parts[0], monthday/100, monthday%100, t)
	}
	date, t, _ := strings.Cut(strings.TrimPrefix(version, "v0."), ".")
	ok := len(date) == 8 && digits(date) && t != "" && digits(t) && (t == "0" || t[0] != '0')
	if ok {
		month, _ := strconv.Atoi(date[4:6])
		day, _ := strconv.Atoi(date[6:8])
		ok = month >= 1 && month <= 12 && day >= 1 && day <= 31
	}
	if !ok {
		return "", refusef("refusing an implausible Go version: %s (from %s)", version, to)
	}
	return version, nil
}

func digits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

// The run step's environment: what the bump edits, the files it may
// commit, the fold's tracked poms and the two npm registries.
const (
	EnvBumpChanges     = "QITS_BUMP_CHANGES"
	EnvBumpCommitPaths = "QITS_BUMP_COMMIT_PATHS"
	EnvBumpPoms        = "QITS_BUMP_POMS"
	EnvBumpRegistry    = "QITS_BUMP_REGISTRY_ORIGIN"
)

// maxRunEnv bounds the change list the run step's environment carries.
const maxRunEnv = 96 << 10

// changelogRead is one upstream release's changelog Markdown and how it was
// found, so bumpMessage can link directly to the upstream repository's
// docs/release-notes/<version>/CHANGELOG.md or fall back to its legacy docs
// artifact (qits-6230).
type changelogRead struct {
	content     string
	projectSlug string
	inRepo      bool
}

// bumpInputs are what a bump is planned from, read by the service.
type bumpInputs struct {
	changes []Change
	item    string
	// domain and projectSlug build direct links to upstream release notes.
	domain      string
	projectSlug string
	// tree is the fold's files; poms the content of each tracked pom.xml
	// (read only when a pact adopt needs them).
	tree []string
	poms map[string]string
	// read answers a tracked file's content at the fold.
	read func(string) ([]byte, error)
	// tags resolves a gitlink: the commit of the sibling's tag, "" when the
	// sibling or the tag is not there.
	tags func(sibling, tag string) (string, error)
	// changelog reads one upstream changelog (in-repo release notes or legacy
	// @changelog artifact fallback).
	changelog func(repository, version string) (changelogRead, error)
	// registry is the platform's npm origin.
	registry string
	wrapper  bool
	// gitmodules is the fold's .gitmodules: a gitlink bump sets only the
	// path of the submodule its name is.
	gitmodules string
	// linked is the newest tag of sibling at the fold's gitlink path, ""
	// when the gitlink or its commit's tag is not there (qits-3930).
	linked func(path, sibling string) (string, error)
}

// internalGroup is the platform's own Maven group or one of its subgroups.
func internalGroup(group string) bool {
	return group == internalMavenGroup || strings.HasPrefix(group, internalMavenGroup+".")
}

// planBump is the bump's rules: the exact files it may commit, the
// gitlinks it sets, the message (Java's subject, body and changelogs) and
// the run step's environment.
func planBump(in bumpInputs, goModulePrefix string) (Rules, error) {
	rules := Rules{Kind: "dependency-bump", Bump: true, Item: in.item, Gitlinks: map[string]string{}, Run: map[string]string{}}
	if len(in.changes) == 0 {
		return rules, refusef("qits-maintenance asked for no change")
	}
	paths := map[string]bool{}
	var run []map[string]any
	var poms []string
	for _, p := range in.tree {
		if p == "pom.xml" || strings.HasSuffix(p, "/pom.xml") {
			poms = append(poms, p)
		}
	}
	sort.Strings(poms)
	// A change whose pin the fold already carries newer is skipped, named,
	// and the rest go ahead (qits-3930). Every change is checked first: a
	// skip never lets a refused one pass.
	for _, c := range in.changes {
		if err := CheckChange(c, goModulePrefix); err != nil {
			return rules, err
		}
	}
	kept, skipped, err := splitDowngrades(in, poms)
	if err != nil {
		return rules, err
	}
	for _, s := range skipped {
		if s.dropped {
			rules.Dropped = append(rules.Dropped, s.String())
			continue
		}
		if s.estate {
			rules.Estate = append(rules.Estate, s.String())
			continue
		}
		rules.Skipped = append(rules.Skipped, s.String())
	}
	if len(kept) == 0 {
		return rules, nil
	}
	in.changes = kept
	var body []string
	applied := map[string]bool{}
	for _, c := range in.changes {
		if err := CheckChange(c, goModulePrefix); err != nil {
			return rules, err
		}
		dir := path.Dir(c.ManifestPath)
		beside := func(name string) string {
			if dir == "." {
				return name
			}
			return dir + "/" + name
		}
		line := fmt.Sprintf("- %s %s %s -> %s (%s)", c.Ecosystem, c.Name, text(c.From), c.To, c.ManifestPath)
		switch c.Ecosystem {
		case EcoGitlink:
			// The path set is the named sibling's submodule, never another's.
			if !slices.ContainsFunc(submodules(in.gitmodules), func(m submodule) bool {
				return m.path == c.ManifestPath && strings.HasPrefix(m.url, "../") && strings.TrimSuffix(path.Base(m.url), ".git") == c.Name
			}) {
				return rules, refusef("refusing to bump the gitlink %s: .gitmodules declares no submodule of %s there", c.ManifestPath, c.Name)
			}
			sha, err := in.tags(c.Name, c.To)
			if err != nil {
				return rules, err
			}
			if !shaRule.MatchString(sha) {
				return rules, refusef("no tag %s in %s", c.To, c.Name)
			}
			rules.Gitlinks[c.ManifestPath] = sha
		case EcoNpm:
			paths[c.ManifestPath], paths[beside("package-lock.json")], paths[beside("pnpm-lock.yaml")] = true, true, true
		case EcoGo:
			version, _ := GoVersion(c.To)
			line = fmt.Sprintf("- go %s %s -> %s (%s)", c.Name, text(c.From), version, c.ManifestPath)
			paths[c.ManifestPath], paths[beside("go.sum")] = true, true
		case EcoMaven:
			paths[c.ManifestPath] = true
			if kind, rest, _ := strings.Cut(text(c.Location), ":"); kind == "pact-adopt" {
				for _, p := range poms {
					paths[p] = true
				}
				adopt, err := adoption(rest, c.To, poms, in.poms)
				if err != nil {
					return rules, err
				}
				if adopt.pinned {
					// Java's adopt is idempotent: nothing applied, no line.
					continue
				}
				line = fmt.Sprintf("- maven %s adopt %s's pact %s, copying %s's (%s)", c.Name, adopt.consumer, c.To, adopt.template,
					strings.Join(adopt.edited, ", "))
			}
		default:
			paths[c.ManifestPath] = true
		}
		body = append(body, line)
		applied[c.Ecosystem+"\t"+c.Name] = true
		if c.Ecosystem != EcoGitlink {
			run = append(run, map[string]any{"ecosystem": c.Ecosystem, "manifestPath": c.ManifestPath, "name": c.Name,
				"from": c.From, "to": c.To, "location": c.Location})
		}
	}
	// The manifest edits are decided here, before anything runs, and again
	// by the publish step on its own copy of the fold (manifests.go).
	if _, err := planManifests(in.changes, poms, in.read); err != nil {
		return rules, err
	}
	rules.Changes = in.changes
	for p := range paths {
		rules.Paths = append(rules.Paths, p)
	}
	sort.Strings(rules.Paths)
	raw, _ := json.Marshal(run)
	if run == nil {
		raw = []byte("[]")
	}
	if len(raw) > maxRunEnv {
		return rules, refusef("the change list is %d bytes; a bump step carries at most %d", len(raw), maxRunEnv)
	}
	message, err := bumpMessage(in, len(in.changes), body, applied)
	if err != nil {
		return rules, err
	}
	rules.Message = message
	rules.Run = map[string]string{EnvBumpChanges: string(raw), EnvBumpCommitPaths: strings.Join(rules.Paths, "\n"),
		EnvBumpPoms: strings.Join(poms, "\n"), EnvBumpRegistry: in.registry}
	return rules, nil
}

// bumpMessage is the commit message of a dependency bump:
// `[chore(<tickets>): ]bump(<item>): N dependencies`, then the body lines
// of what was applied and a `Release notes:` section linking directly to each
// bumped upstream version's release notes in its own repository (or legacy
// @changelog artifact fallback), without copying upstream changelog bodies
// (qits-6230).
func bumpMessage(in bumpInputs, n int, body []string, applied map[string]bool) (string, error) {
	versions := map[string][]string{}
	for _, c := range in.changes {
		if c.Changelog == nil || !applied[c.Ecosystem+"\t"+c.Name] {
			continue
		}
		for _, v := range c.Changelog.Versions {
			if !slices.ContainsFunc(versions[c.Changelog.Repository], func(o string) bool { return versionOrder(o, v) == 0 }) {
				versions[c.Changelog.Repository] = append(versions[c.Changelog.Repository], v)
			}
		}
	}
	repos := make([]string, 0, len(versions))
	for r := range versions {
		repos = append(repos, r)
	}
	sort.Strings(repos)
	tickets := map[string]bool{}
	var notes []string
	for _, repo := range repos {
		vs := versions[repo]
		sort.SliceStable(vs, func(i, j int) bool { return versionOrder(vs[i], vs[j]) < 0 })
		for _, v := range vs {
			entry, err := in.changelog(repo, v)
			if errors.Is(err, changelogs.ErrNotFound) {
				return "", refusef("no changelog for %s %s", repo, v)
			}
			if err != nil {
				return "", err
			}
			content := strings.TrimRight(entry.content, "\r\n")
			ids, err := associatedTickets(content)
			if err != nil {
				return "", refusef("the changelog of %s %s is malformed: %v", repo, v, err)
			}
			for _, id := range ids {
				tickets[id] = true
			}
			slug := strings.TrimSpace(entry.projectSlug)
			if slug == "" {
				slug = strings.TrimSpace(in.projectSlug)
			}
			notes = append(notes, formatReleaseNoteLink(strings.TrimSpace(in.domain), slug, repo, v, entry.inRepo))
		}
	}
	subject := BumpSubject(in.item, n)
	if len(tickets) > 0 {
		ids := make([]string, 0, len(tickets))
		for id := range tickets {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ticketLess(ids[i], ids[j]) })
		subject = "chore(" + strings.Join(ids, ", ") + "): " + subject
	}
	var rest []string
	if b := strings.TrimRight(strings.Join(body, "\n"), "\n"); b != "" {
		rest = append(rest, b)
	}
	if len(notes) > 0 {
		rest = append(rest, "Release notes:\n"+strings.Join(notes, "\n"))
	}
	msg := subject + "\n"
	if r := strings.TrimRight(strings.Join(rest, "\n\n"), "\n"); r != "" {
		msg += "\n" + r + "\n"
	}
	if len(msg) > maxBodyBytes {
		return "", refusef("the bump's commit message is %d bytes; an automation commits at most %d", len(msg), maxBodyBytes)
	}
	return msg, nil
}

func formatReleaseNoteLink(domain, slug, repo, version string, inRepo bool) string {
	if domain != "" && slug != "" {
		if inRepo {
			relPath := rel.ReleaseNotesPrefix(version) + "CHANGELOG.md"
			u := fmt.Sprintf("https://qits.%s/projects/%s/components/%s/code?tag=%s&path=%s",
				domain, url.PathEscape(slug), url.PathEscape(repo), url.QueryEscape(version), url.QueryEscape(relPath))
			return fmt.Sprintf("- %s %s: %s", repo, version, u)
		}
		u := fmt.Sprintf("https://qits.%s/projects/%s/components/%s/docs/@changelog/%s/-/%s",
			domain, url.PathEscape(slug), url.PathEscape(repo), url.PathEscape(repo), url.PathEscape(version))
		return fmt.Sprintf("- %s %s: %s", repo, version, u)
	}
	return fmt.Sprintf("- %s %s (%sCHANGELOG.md)", repo, version, rel.ReleaseNotesPrefix(version))
}

// associatedTickets are the ids the last non-empty line of a changelog
// names (the CLI's AssociatedTickets.parse).
func associatedTickets(markdown string) ([]string, error) {
	last := ""
	for _, line := range strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			last = line
		}
	}
	if last == "" {
		return nil, errors.New("the changelog is empty")
	}
	m := ticketsLine.FindStringSubmatch(last)
	if m == nil {
		return nil, errors.New("the changelog's last line is not `associated tickets: ...`")
	}
	var ids []string
	for _, id := range ticketInLine.FindAllStringSubmatch(m[1], -1) {
		ids = append(ids, id[1])
	}
	return ids, nil
}

// ticketLess orders ids by project, then number (the CLI's ORDER).
func ticketLess(a, b string) bool {
	ma, mb := ticketID.FindStringSubmatch(a), ticketID.FindStringSubmatch(b)
	if ma[1] != mb[1] {
		return ma[1] < mb[1]
	}
	na, _ := strconv.ParseInt(ma[2], 10, 64)
	nb, _ := strconv.ParseInt(mb[2], 10, 64)
	return na < nb
}

// versionOrder compares calendar versions segment by segment, numerically
// where both are numbers (the CLI's VERSION_ORDER).
func versionOrder(a, b string) int {
	left, right := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < max(len(left), len(right)); i++ {
		if i >= len(left) {
			return -1
		}
		if i >= len(right) {
			return 1
		}
		var c int
		if num.MatchString(left[i]) && num.MatchString(right[i]) {
			x, _ := strconv.ParseInt(left[i], 10, 64)
			y, _ := strconv.ParseInt(right[i], 10, 64)
			c = cmpInt(x, y)
		} else {
			c = strings.Compare(left[i], right[i])
		}
		if c != 0 {
			return c
		}
	}
	return 0
}

var num = regexp.MustCompile(`^[0-9]{1,18}$`)

func cmpInt(x, y int64) int {
	switch {
	case x < y:
		return -1
	case x > y:
		return 1
	}
	return 0
}

// adopted is what a pact adopt does to the fold's poms, as Java's awk
// programs decide it.
type adopted struct {
	pinned             bool
	consumer, template string
	edited             []string
	files              map[string]string
}

// adoption ports Java's pact adopt (bump-pact-template.awk and
// bump-pact-adopt.awk) over the fold's poms, root first: whether a pom
// already pins the artifact, the sibling consumer copied, the poms the
// copy edits, and each edited pom's resulting content.
func adoption(coords, to string, poms []string, content map[string]string) (adopted, error) {
	_, aid, _ := strings.Cut(coords, ":")
	consumer, provider, _ := strings.Cut(aid, "-pacts-")
	out := adopted{consumer: consumer, files: map[string]string{}}
	ordered := slices.DeleteFunc(slices.Clone(poms), func(p string) bool { return p == "pom.xml" })
	if slices.Contains(poms, "pom.xml") {
		ordered = append([]string{"pom.xml"}, ordered...)
	}
	if len(ordered) == 0 {
		return out, refusef("refusing to adopt %s: the repository tracks no pom.xml", aid)
	}
	for _, p := range ordered {
		if strings.Contains(content[p], "<artifactId>"+aid+"</artifactId>") {
			out.pinned = true
			return out, nil
		}
	}
	sfx := "-pacts-" + provider
	found := ""
	for _, p := range ordered {
		for _, line := range strings.Split(content[p], "\n") {
			m := artifactRe.FindStringSubmatch(line)
			if m == nil || len(m[1]) <= len(sfx) || !strings.HasSuffix(m[1], sfx) {
				continue
			}
			if found == "" {
				found = p
			}
			if found == p {
				out.template = strings.TrimSuffix(m[1], sfx)
			}
		}
	}
	if out.template == "" {
		return out, refusef("refusing to adopt %s: %s pins no consumer pact to copy; the first consumer pact of a provider is set up by hand", aid, provider)
	}
	tf, cf := out.template+sfx, aid
	ts, cs := strings.TrimPrefix(out.template, "qits-")+sfx, strings.TrimPrefix(consumer, "qits-")+sfx
	renamed := func(n string) string {
		w := "." + n + "."
		for _, pair := range [][2]string{{tf, cf}, {ts, cs}} {
			if pair == [2]string{ts, cs} && ts == tf {
				break
			}
			if i := strings.Index(w, "."+pair[0]+"."); i >= 0 {
				r := w[:i+1] + pair[1] + w[i+1+len(pair[0]):]
				return r[1 : len(r)-1]
			}
		}
		return ""
	}
	dep := false
	var refs, props []string
	for _, p := range ordered {
		edited, s, err := adoptPom(content[p], tf, aid, to, renamed)
		if err != nil {
			return out, err
		}
		if len(s) > 0 {
			out.edited = append(out.edited, p)
			out.files[p] = edited
			for _, st := range s {
				switch {
				case st == "dep":
					dep = true
				case strings.HasPrefix(st, "ref "):
					refs = append(refs, strings.TrimPrefix(st, "ref "))
				case strings.HasPrefix(st, "prop "):
					props = append(props, strings.TrimPrefix(st, "prop "))
				}
			}
		}
	}
	if !dep {
		return out, refusef("refusing to adopt %s: %s has no <dependency> block to copy", aid, tf)
	}
	for _, ref := range refs {
		if !slices.Contains(props, ref) {
			return out, refusef("refusing to adopt %s: its copied version reads ${%s}, which no <properties> line of %s's declares", aid, ref, out.template)
		}
	}
	for _, prop := range props {
		tag := "<" + prop + ">"
		for _, p := range ordered {
			if strings.Contains(content[p], tag) {
				return out, refusef("refusing to adopt %s: <%s> is already declared, with no dependency naming the artifact", aid, prop)
			}
		}
	}
	return out, nil
}

var (
	artifactRe   = regexp.MustCompile(`<artifactId>([^<]*)</artifactId>`)
	depOpen      = regexp.MustCompile(`^[ \t]*<dependency>`)
	depClose     = regexp.MustCompile(`</dependency>[ \t]*$`)
	propsOpen    = regexp.MustCompile(`^[ \t]*<properties>`)
	propsClose   = regexp.MustCompile(`^[ \t]*</properties>`)
	propElement  = regexp.MustCompile(`<[A-Za-z0-9._-]+>[^<]*</[A-Za-z0-9._-]+>`)
	versionRe    = regexp.MustCompile(`<version>([^<]*)</version>`)
	blankPrefix  = regexp.MustCompile(`^[ \t]*$`)
	propertyName = regexp.MustCompile(`^<([^>]*)>`)
)

// adoptPom applies bump-pact-adopt.awk to one pom and returns the edited pom
// and its stats lines ("dep", "ref <p>", "prop <p>").
func adoptPom(pom, ta, na, to string, renamed func(string) string) (string, []string, error) {
	if pom == "" {
		return "", nil, nil
	}
	hasNL := strings.HasSuffix(pom, "\n")
	lines := strings.Split(strings.TrimSuffix(pom, "\n"), "\n")
	var out []string
	var stats []string
	inprops, inblock := false, false
	var buf []string
	a := ""
	for _, line := range lines {
		if !inblock && depOpen.MatchString(line) {
			inblock, buf, a = true, nil, ""
		}
		if inblock {
			buf = append(buf, line)
			if m := artifactRe.FindStringSubmatch(line); a == "" && m != nil {
				a = m[1]
			}
			if depClose.MatchString(line) {
				out = append(out, buf...)
				if a == ta {
					oldTag, newTag := "<artifactId>"+ta+"</artifactId>", "<artifactId>"+na+"</artifactId>"
					for _, b := range buf {
						cl := b
						if s := strings.Index(cl, oldTag); s >= 0 {
							cl = cl[:s] + newTag + cl[s+len(oldTag):]
						}
						if loc := versionRe.FindStringSubmatchIndex(cl); loc != nil {
							v := cl[loc[2]:loc[3]]
							var nv string
							if strings.HasPrefix(v, "${") && strings.HasSuffix(v, "}") {
								nx := renamed(v[2 : len(v)-1])
								if nx == "" {
									return "", nil, refusef("refusing to adopt %s: %s's <version>%s</version> is no property of its own to rename", na, ta, v)
								}
								nv = "${" + nx + "}"
								stats = append(stats, "ref "+nx)
							} else {
								nv = to
							}
							cl = cl[:loc[0]] + "<version>" + nv + "</version>" + cl[loc[1]:]
						}
						out = append(out, cl)
					}
					stats = append(stats, "dep")
				}
				inblock, buf = false, nil
			}
			continue
		}
		if propsOpen.MatchString(line) {
			inprops = true
		}
		if loc := propElement.FindStringIndex(line); inprops && loc != nil {
			el := line[loc[0]:loc[1]]
			name := propertyName.FindStringSubmatch(el)[1]
			if blankPrefix.MatchString(line[:loc[0]]) && strings.HasSuffix(el, "</"+name+">") {
				if nn := renamed(name); nn != "" {
					out = append(out, line, line[:loc[0]]+"<"+nn+">"+to+"</"+nn+">"+line[loc[1]:])
					stats = append(stats, "prop "+nn)
					continue
				}
			}
		}
		if propsClose.MatchString(line) {
			inprops = false
		}
		out = append(out, line)
	}
	if len(buf) > 0 {
		out = append(out, buf...)
	}
	res := strings.Join(out, "\n")
	if hasNL {
		res += "\n"
	}
	return res, stats, nil
}

// bumpRules reads what a bump of row a needs and plans it.
func (s *Service) bumpRules(ctx context.Context, r store.ReleaseRequest, a store.ReleaseAutomation, f facts, item string) (Rules, error) {
	var changes []Change
	if err := json.Unmarshal(a.Changes, &changes); err != nil {
		return Rules{}, refusef("the change list of the bump is unreadable: %v", err)
	}
	in := bumpInputs{changes: changes, item: item, domain: s.Domain, projectSlug: text(r.ProjectSlug),
		tree: f.tree, poms: map[string]string{}, wrapper: f.wrapper, gitmodules: f.files[".gitmodules"],
		registry: "https://registry.qits." + s.Domain}
	if s.Registries != nil {
		in.registry = s.Registries()
	}
	if slices.ContainsFunc(changes, func(c Change) bool { return strings.HasPrefix(text(c.Location), "pact-adopt:") }) {
		for _, p := range f.tree {
			if p == "pom.xml" || strings.HasSuffix(p, "/pom.xml") {
				content, err := s.Githost.File(ctx, r.RepoID, a.Sha, p)
				if err != nil {
					return Rules{}, githostErr(p, err)
				}
				in.poms[p] = content
			}
		}
	}
	var (
		cachedRepos []githost.Repository
		reposLoaded bool
	)
	projectRepos := func() ([]githost.Repository, error) {
		if reposLoaded {
			return cachedRepos, nil
		}
		repos, err := s.Githost.ProjectRepositories(ctx, r.ProjectID)
		if err != nil {
			return nil, githostErr("the project's repositories", err)
		}
		cachedRepos = repos
		reposLoaded = true
		return cachedRepos, nil
	}
	read := map[string][]byte{}
	in.read = func(p string) ([]byte, error) {
		if b, ok := read[p]; ok {
			return b, nil
		}
		if !slices.Contains(f.tree, p) {
			return nil, refusef("refusing the bump: the fold tracks no %s", p)
		}
		content, err := s.Githost.File(ctx, r.RepoID, a.Sha, p)
		if err != nil {
			return nil, githostErr(p, err)
		}
		read[p] = []byte(content)
		return read[p], nil
	}
	in.tags = func(sibling, tag string) (string, error) {
		repos, err := projectRepos()
		if err != nil {
			return "", err
		}
		for _, row := range repos {
			if row.Name == nil || *row.Name != sibling || row.Archived {
				continue
			}
			tags, err := s.Githost.TagList(ctx, row.ID)
			if err != nil {
				return "", githostErr("the tags of "+sibling, err)
			}
			for _, t := range tags {
				if t.Name == tag {
					return t.CommitSha, nil
				}
			}
			return "", refusef("no tag %s in %s", tag, sibling)
		}
		return "", refusef("refusing to bump the gitlink %s: no repository of the project has that name", sibling)
	}
	in.linked = func(p, sibling string) (string, error) {
		all, err := s.Githost.Changes(ctx, r.RepoID, a.Sha, githost.EmptyTree)
		if err != nil {
			return "", githostErr("the fold's gitlinks", err)
		}
		current := ""
		for _, f := range all.Files {
			if f.Path == p && f.NewMode != nil && *f.NewMode == "160000" && f.NewSha != nil {
				current = *f.NewSha
			}
		}
		if current == "" {
			return "", nil
		}
		repos, err := projectRepos()
		if err != nil {
			return "", err
		}
		for _, row := range repos {
			if row.Name == nil || *row.Name != sibling || row.Archived {
				continue
			}
			tags, err := s.Githost.TagList(ctx, row.ID)
			if err != nil {
				return "", githostErr("the tags of "+sibling, err)
			}
			var at []string
			for _, t := range tags {
				if t.CommitSha == current {
					at = append(at, t.Name)
				}
			}
			return newest(at), nil
		}
		return "", nil
	}
	in.changelog = func(repository, version string) (changelogRead, error) {
		slug := text(r.ProjectSlug)
		repos, err := projectRepos()
		if err != nil {
			return changelogRead{}, err
		}
		for _, row := range repos {
			if row.Name == nil || *row.Name != repository || row.Archived {
				continue
			}
			if row.ProjectSlug != "" {
				slug = row.ProjectSlug
			}
			content, err := s.Githost.File(ctx, row.ID, "refs/tags/"+version, rel.ReleaseNotesPrefix(version)+"CHANGELOG.md")
			switch {
			case err == nil:
				return changelogRead{content: content, projectSlug: slug, inRepo: true}, nil
			case errors.Is(err, githost.ErrNotFound), errors.Is(err, githost.ErrNoSuchRev):
				// Legacy upstream release without in-repo release notes: fall back to qits-artifacts.
			default:
				return changelogRead{}, fmt.Errorf("%w: the release notes of %s %s: %v", errGithost, repository, version, err)
			}
			break
		}
		if s.Changelogs == nil {
			return changelogRead{}, refusef("no docs store is configured to read the changelog of %s %s", repository, version)
		}
		content, err := s.Changelogs.Changelog(ctx, repository, version)
		if err != nil && !errors.Is(err, changelogs.ErrNotFound) {
			return changelogRead{}, fmt.Errorf("%w: the changelog of %s %s: %v", errGithost, repository, version, err)
		}
		return changelogRead{content: content, projectSlug: slug, inRepo: false}, err
	}
	return planBump(in, s.GoModulePrefix)
}

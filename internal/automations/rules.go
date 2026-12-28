package automations

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
)

// The author and committer of every automation commit: Java's.
const (
	AuthorName  = "qits maintenance"
	AuthorEmail = "maintenance@qits.local"
)

// The bounds of a commit (variables for the tests).
var (
	maxFileBytes  int64 = 32 << 20
	maxTotalBytes int64 = 256 << 20
	maxFiles            = 20000
	maxBodyBytes        = 64 << 10
	// maxWalk bounds the entries the stage looks at in a worktree.
	maxWalk = 2_000_000
)

// SummaryPrefix starts the log line that carries what the publish step
// made; this service reads the last such line.
const SummaryPrefix = "qits-release-automation: "

// Summary is what the publish step made: the commit, or none when the run
// changed nothing, and the paths it changed.
type Summary struct {
	Kind   string   `json:"kind"`
	Commit *string  `json:"commit"`
	Paths  []string `json:"paths"`
}

// ParseSummary reads the summary from a step's log: its last SummaryPrefix
// line, strictly.
func ParseSummary(log string) (Summary, bool) {
	lines := strings.Split(log, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		raw, found := strings.CutPrefix(strings.TrimSpace(lines[i]), SummaryPrefix)
		if !found {
			continue
		}
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.DisallowUnknownFields()
		var s Summary
		if dec.Decode(&s) != nil || dec.More() || s.Commit != nil && !shaRule.MatchString(*s.Commit) {
			return Summary{}, false
		}
		return s, true
	}
	return Summary{}, false
}

// The values the steps read, each checked before git sees it.
var (
	shaRule  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	kindRule = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)
	globRule = regexp.MustCompile(`^[0-9A-Za-z._/*?\[\]-]{1,200}$`)
	// pathRule takes "[" and "]": an Angular route folder is named [slug].
	// No path reaches git as a pathspec, where they would match as a glob.
	pathRule     = regexp.MustCompile(`^[0-9A-Za-z._/@+\[\]-]{1,400}$`)
	refRule      = regexp.MustCompile(`^refs/heads/rel/[a-z0-9][a-z0-9-]{0,78}/auto/[a-z][a-z0-9-]{0,39}$`)
	foldRule     = regexp.MustCompile(`^rel/[a-z0-9][a-z0-9-]{0,78}/fold$`)
	itemRule     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_/.-]*\(([A-Za-z0-9][A-Za-z0-9-]*-[0-9]{1,18})(, *[A-Za-z0-9][A-Za-z0-9-]*-[0-9]{1,18})*\)!?: .*`)
	itemIDRule   = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9-]*-[0-9]{1,18}|platform)$`)
	worktreeRule = regexp.MustCompile(`^(/[A-Za-z0-9_-][A-Za-z0-9._-]*)+/auto/[A-Za-z0-9_-][A-Za-z0-9._-]{0,99}$`)
	subjectRule  = regexp.MustCompile(`^(chore\([A-Za-z0-9-]+\): update [a-z0-9 ]+|` + bumpSubject + `|` + memorySubject + `)$`)
	bumpRule     = regexp.MustCompile(`^` + bumpSubject + `$`)
)

// bumpSubject is a bump's subject: bump(<item>): N dependencies, with the
// tickets its changelogs name ahead of it (Java's postlude).
const bumpSubject = `(chore\([A-Za-z0-9][A-Za-z0-9-]*-[0-9]{1,18}(, [A-Za-z0-9][A-Za-z0-9-]*-[0-9]{1,18})*\): )?bump\([A-Za-z0-9-]+\): [0-9]+ dependencies`

// ItemOf is the work item of a commit subject: the first of the newest of
// subjects (newest first) that names one, else "platform" (Java's prelude:
// git log -n 200 --format=%s at the fold).
func ItemOf(subjects []string) string {
	for i, line := range subjects {
		if i == 200 {
			break
		}
		if m := itemRule.FindStringSubmatch(line); m != nil {
			return m[1]
		}
	}
	return "platform"
}

// Rules are what one kind may commit at one fold: the allowlist, and the
// gitlinks it may set. The service derives them and hands them to the
// publish step through the environment.
type Rules struct {
	Kind string
	// Paths are globs (dsl.MatchGlob) of the files it may write.
	Paths []string
	// Gitlinks are the paths whose gitlink it sets, and to what; only these.
	Gitlinks map[string]string
	// Bump: the subject is bump(<item>): N dependencies, in Message, not
	// chore(<item>): update <kind>.
	Bump bool
	// Item is the work item of the subject.
	Item string
	// Message, when set, is the whole commit message, which the service
	// composed (the estate pins, the dependency bump): no run leaves one. A
	// bump always has one.
	Message string
	// Run is what the kind's run step is told beyond a step's environment
	// (the dependency bump's changes); never the publish step.
	Run map[string]string
	// Changes are a bump's changes, which the publish step plans the
	// manifest edits of again (manifests.go).
	Changes []Change
	// Skipped names a bump's changes left out because the fold already pins
	// a newer version (qits-3930); the automation's detail says them.
	Skipped []string
	// Dropped names a bump's changes left out because the fold no longer
	// carries their pin at all (qits-4033); the detail says them too.
	Dropped []string
	// Estate names a bump's gitlinks of a wrapper, left to the estate pins
	// (qits-5053); the detail says them too.
	Estate []string
	// SkipBaselines excludes .baselines/ from allowed() during QA output checks
	// for screenshot-baselines (qits-3382): thousands of .ref lines would
	// overflow the 96 KiB manifest. The build's update run holds no rendered
	// file to its reference, so the check is told the referenced paths and the
	// PNGs' digests apart, compactly: every rendered baseline file needs a
	// reference, and a PNG the one of its content (qits-4053, qits-5211,
	// check.go).
	SkipBaselines bool
	// AllBaselines: the store may lack baselines whose reference is unchanged,
	// so every rendered one is staged and uploaded where it is missing (qits-4843).
	AllBaselines bool
	// ChangedOnly: the run was told to leave out every baseline whose reference
	// names its bytes (qits-5506), so a page it did not write may be unchanged.
	ChangedOnly bool
	// Edits are a memory-limit run's edits (qits-3831): the publish step
	// sets the one memory: line of each file, from the fold's blob, and
	// commits nothing else.
	Edits []MemoryEdit
}

// The environment of the publish step.
const (
	EnvKind     = "QITS_AUTOMATION_KIND"
	EnvPaths    = "QITS_AUTOMATION_PATHS"
	EnvGitlinks = "QITS_AUTOMATION_GITLINKS"
	EnvBump     = "QITS_AUTOMATION_BUMP"
	EnvItem     = "QITS_AUTOMATION_ITEM"
	EnvRef      = "QITS_AUTOMATION_REF"
	EnvMessage  = "QITS_AUTOMATION_MESSAGE"
	EnvChanges  = "QITS_AUTOMATION_CHANGES"
	// EnvEdits are a memory-limit run's edits, one `<path> <from> <to>`
	// line each.
	EnvEdits = "QITS_AUTOMATION_EDITS"
	// EnvAllBaselines is "true" for Rules.AllBaselines.
	EnvAllBaselines = "QITS_AUTOMATION_ALL_BASELINES"
	// EnvChangedOnly is "true" for Rules.ChangedOnly. The run step is told the
	// same name; @qits/angular/screenshots reads it.
	EnvChangedOnly = "QITS_BASELINES_CHANGED_ONLY"
	// envRepo names the request's object store to the stage.
	envRepo = "QITS_AUTOMATION_REPOSITORY"
)

// Env is the rules as the step's environment.
func (r Rules) Env() map[string]string {
	env := map[string]string{EnvKind: r.Kind, EnvPaths: strings.Join(r.Paths, "\n"), EnvItem: r.Item}
	var links []string
	for p, sha := range r.Gitlinks {
		links = append(links, p+" "+sha)
	}
	sort.Strings(links)
	env[EnvGitlinks] = strings.Join(links, "\n")
	if r.Bump {
		env[EnvBump] = "true"
	}
	if r.AllBaselines {
		env[EnvAllBaselines] = "true"
	}
	if r.ChangedOnly {
		env[EnvChangedOnly] = "true"
	}
	if r.Message != "" {
		env[EnvMessage] = r.Message
	}
	if r.Bump {
		raw, _ := json.Marshal(r.Changes)
		env[EnvChanges] = string(raw)
	}
	if len(r.Edits) > 0 {
		var lines []string
		for _, e := range r.Edits {
			lines = append(lines, e.Path+" "+e.From+" "+e.To)
		}
		env[EnvEdits] = strings.Join(lines, "\n")
	}
	return env
}

// rulesFrom reads the rules from the environment, refusing anything a rule
// above does not take.
func rulesFrom(getenv func(string) string) (Rules, error) {
	r := Rules{Kind: getenv(EnvKind), Gitlinks: map[string]string{}, Bump: getenv(EnvBump) == "true", Item: getenv(EnvItem),
		Message: getenv(EnvMessage), AllBaselines: getenv(EnvAllBaselines) == "true",
		ChangedOnly: getenv(EnvChangedOnly) == "true"}
	if !kindRule.MatchString(r.Kind) {
		return r, fmt.Errorf("%s is not an automation kind", EnvKind)
	}
	if !itemIDRule.MatchString(r.Item) {
		return r, fmt.Errorf("%s is no work item", EnvItem)
	}
	for _, g := range strings.Split(getenv(EnvPaths), "\n") {
		if g == "" {
			continue
		}
		if !globRule.MatchString(g) || strings.Contains(g, "..") || strings.HasPrefix(g, "/") {
			return r, fmt.Errorf("%s holds %q, which is no path glob of the worktree", EnvPaths, g)
		}
		r.Paths = append(r.Paths, g)
	}
	for _, line := range strings.Split(getenv(EnvGitlinks), "\n") {
		if line == "" {
			continue
		}
		p, sha, ok := strings.Cut(line, " ")
		if !ok || !safePath(p) || !shaRule.MatchString(sha) {
			return r, fmt.Errorf("%s holds %q, which is no `<path> <commit>` line", EnvGitlinks, line)
		}
		r.Gitlinks[p] = sha
	}
	if r.Message != "" {
		subject, _, _ := strings.Cut(r.Message, "\n")
		if len(r.Message) > maxBodyBytes || strings.ContainsRune(r.Message, 0) || !utf8.ValidString(r.Message) ||
			!subjectRule.MatchString(subject) || r.Bump != bumpRule.MatchString(subject) {
			return r, fmt.Errorf("%s is no commit message the publish step writes", EnvMessage)
		}
	}
	if r.Message != "" {
		subject, _, _ := strings.Cut(r.Message, "\n")
		if (r.Kind == MemoryLimitKind) != memoryRuleSub.MatchString(subject) {
			return r, fmt.Errorf("%s is no commit message the publish step writes for %s", EnvMessage, r.Kind)
		}
	}
	for _, line := range strings.Split(getenv(EnvEdits), "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, " ")
		if r.Kind != MemoryLimitKind || len(f) != 3 || !deploymentFile(f[0]) || !memoryRule.MatchString(f[1]) || !memoryRule.MatchString(f[2]) ||
			slices.ContainsFunc(r.Edits, func(e MemoryEdit) bool { return e.Path == f[0] }) {
			return r, fmt.Errorf("%s holds %q, which is no `<deployment file> <from> <to>` line of %s", EnvEdits, line, MemoryLimitKind)
		}
		r.Edits = append(r.Edits, MemoryEdit{Path: f[0], From: f[1], To: f[2]})
	}
	if r.Kind == MemoryLimitKind && (len(r.Edits) == 0 || r.Message == "") {
		return r, fmt.Errorf("%s names no edit, or %s no message: a memory-limit run commits the service's edits alone", EnvEdits, EnvMessage)
	}
	if r.Bump && r.Message == "" {
		return r, fmt.Errorf("%s is empty, and a bump's message is the service's", EnvMessage)
	}
	if r.Bump {
		raw := getenv(EnvChanges)
		if len(raw) > maxRunEnv || json.Unmarshal([]byte(raw), &r.Changes) != nil ||
			slices.ContainsFunc(r.Changes, func(c Change) bool { return CheckChange(c, goModulePrefix(getenv)) != nil }) {
			return r, fmt.Errorf("%s is no change list the publish step plans", EnvChanges)
		}
	}
	if len(r.Paths) == 0 && len(r.Gitlinks) == 0 {
		return r, fmt.Errorf("%s and %s name nothing the kind may commit", EnvPaths, EnvGitlinks)
	}
	return r, nil
}

// goModulePrefix is the prefix of the platform's own Go modules, as a step is
// told it: by name only where it is not the domain's.
func goModulePrefix(getenv func(string) string) string {
	if prefix := getenv(dsl.GoModulePrefixEnv); prefix != "" {
		return prefix
	}
	if domain := getenv("QITS_DOMAIN"); domain != "" {
		return "qits." + domain
	}
	return ""
}

// safePath is a relative slash path with no empty, "." or ".." segment.
func safePath(p string) bool {
	return pathRule.MatchString(p) && !strings.HasPrefix(p, "/") && filepath.ToSlash(filepath.Clean(p)) == p &&
		p != "." && !strings.HasPrefix(p, "../") && p != ".."
}

// allowed says whether a file path is in the allowlist.
func (r Rules) allowed(p string) bool {
	if r.SkipBaselines && strings.HasPrefix(p, ".baselines/") {
		return false
	}
	for _, g := range r.Paths {
		if dsl.MatchGlob(g, p) {
			return true
		}
	}
	return false
}

// Subject is the subject of a kind's regeneration commit (Java's postlude):
// chore(<item>): update <kind, '-' as ' '>.
func Subject(kind, item string) string {
	return "chore(" + item + "): update " + strings.ReplaceAll(kind, "-", " ")
}

// BumpSubject is the subject of a bump commit: bump(<item>): N dependencies.
func BumpSubject(item string, n int) string {
	return "bump(" + item + "): " + strconv.Itoa(n) + " dependencies"
}

// Branch is a kind's own branch of the request whose fold branch is
// fold (rel/<qualified id>/fold): rel/<qualified id>/auto/<kind>.
func Branch(fold, kind string) string { return strings.TrimSuffix(fold, "/fold") + "/auto/" + kind }

// volumeOf is the volume a worktree is in: the parent of auto/.
func volumeOf(worktree string) string { return filepath.Dir(filepath.Dir(worktree)) }

// storeOf is the request's object store beside an automation worktree.
func storeOf(worktree string) string { return filepath.Join(volumeOf(worktree), "git") }

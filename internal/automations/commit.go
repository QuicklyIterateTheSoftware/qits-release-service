package automations

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
)

// The commit and push of an automation's output (feature qits-3378). Both
// run in a platform step of their own in the tools image, never beside the
// repository's code:
//
//   - CommitCommand runs with no token. It stages what the kind's run left
//     in its worktree into an index of a new repository in the container's
//     /tmp, refuses a path outside the kind's allowlist, a link, a gitlink
//     it was not asked to set, an oversized file or too many files, and
//     makes the commit itself, with the fixed author and subject. The commit
//     goes into the volume's object store; the step prints it.
//   - PushCommand runs with a token whose only git ref is the kind's own
//     rel/<request>/auto/<kind>. It never opens the worktree: it reads the
//     commit as data from the object store, checks it again (its parent, its
//     author, its subject, its paths), and pushes it to that ref.
//
// Nothing either runs comes from the volume: no hook, filter, attribute
// driver or configuration of the repository's.

// The commands, as dsl.ToolCommand names them.
const (
	CommitCommand = "automation-commit"
	PushCommand   = "automation-push"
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
	maxFiles            = 5000
	maxBodyBytes        = 64 << 10
)

// SummaryPrefix starts the log line that carries what the commit step made;
// this service reads the last such line.
const SummaryPrefix = "qits-release-automation: "

// Summary is what the commit step made: the commit, or none when the run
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

// The values the two commands read, each checked before git sees it.
var (
	shaRule      = regexp.MustCompile(`^[0-9a-f]{40}$`)
	kindRule     = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)
	globRule     = regexp.MustCompile(`^[0-9A-Za-z._/*?\[\]-]{1,200}$`)
	pathRule     = regexp.MustCompile(`^[0-9A-Za-z._/@+-]{1,400}$`)
	refRule      = regexp.MustCompile(`^refs/heads/rel/[a-z0-9][a-z0-9-]{0,78}/auto/[a-z][a-z0-9-]{0,39}$`)
	itemRule     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_/.-]*\(([A-Za-z0-9][A-Za-z0-9-]*-[0-9]{1,18})(, *[A-Za-z0-9][A-Za-z0-9-]*-[0-9]{1,18})*\)!?: .*`)
	worktreeRule = regexp.MustCompile(`^(/[A-Za-z0-9_-][A-Za-z0-9._-]*)+/auto/[A-Za-z0-9_-][A-Za-z0-9._-]{0,99}$`)
)

// Rules are what one kind may commit at one fold: the allowlist, and the
// gitlinks it may set. The service derives them and hands them to both steps
// through the environment.
type Rules struct {
	Kind string
	// Paths are globs (dsl.MatchGlob) of the files it may write.
	Paths []string
	// Gitlinks are the paths whose gitlink it may move, and to what; only
	// these.
	Gitlinks map[string]string
	// Bump: the subject is bump(<item>): N dependencies, from the run's
	// applied list, not chore(<item>): update <kind>.
	Bump bool
}

// The environment of the two commands.
const (
	EnvKind     = "QITS_AUTOMATION_KIND"
	EnvPaths    = "QITS_AUTOMATION_PATHS"
	EnvGitlinks = "QITS_AUTOMATION_GITLINKS"
	EnvBump     = "QITS_AUTOMATION_BUMP"
	EnvCommit   = "QITS_AUTOMATION_COMMIT"
	EnvRef      = "QITS_AUTOMATION_REF"
)

// Env is the rules as the steps' environment.
func (r Rules) Env() map[string]string {
	env := map[string]string{EnvKind: r.Kind, EnvPaths: strings.Join(r.Paths, "\n")}
	var links []string
	for p, sha := range r.Gitlinks {
		links = append(links, p+" "+sha)
	}
	sort.Strings(links)
	env[EnvGitlinks] = strings.Join(links, "\n")
	if r.Bump {
		env[EnvBump] = "true"
	}
	return env
}

// rulesFrom reads the rules from the environment, refusing anything a rule
// above does not take.
func rulesFrom(getenv func(string) string) (Rules, error) {
	r := Rules{Kind: getenv(EnvKind), Gitlinks: map[string]string{}, Bump: getenv(EnvBump) == "true"}
	if !kindRule.MatchString(r.Kind) {
		return r, fmt.Errorf("%s is not an automation kind", EnvKind)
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
		if !ok || !pathRule.MatchString(p) || strings.Contains(p, "..") || strings.HasPrefix(p, "/") || !shaRule.MatchString(sha) {
			return r, fmt.Errorf("%s holds %q, which is no `<path> <commit>` line", EnvGitlinks, line)
		}
		r.Gitlinks[p] = sha
	}
	if len(r.Paths) == 0 && len(r.Gitlinks) == 0 {
		return r, fmt.Errorf("%s and %s name nothing the kind may commit", EnvPaths, EnvGitlinks)
	}
	return r, nil
}

// allowed says whether a file path is in the allowlist.
func (r Rules) allowed(p string) bool {
	for _, g := range r.Paths {
		if dsl.MatchGlob(g, p) {
			return true
		}
	}
	return false
}

// change is one entry of a diff of the index or a commit against the fold.
type change struct {
	oldMode, newMode, newSha, status, path string
}

// readRaw parses `git diff --raw -z --no-renames` output.
func readRaw(out []byte) ([]change, error) {
	var changes []change
	fields := bytes.Split(out, []byte{0})
	for i := 0; i+1 < len(fields); i += 2 {
		head := strings.Fields(strings.TrimPrefix(string(fields[i]), ":"))
		if len(head) != 5 {
			return nil, fmt.Errorf("git answered a diff line it does not write: %q", fields[i])
		}
		changes = append(changes, change{oldMode: head[0], newMode: head[1], newSha: head[3], status: head[4], path: string(fields[i+1])})
	}
	return changes, nil
}

// check holds the changes to the rules: each path in the allowlist (or a
// gitlink it was asked to set, to the commit it was asked for), no link, no
// file over the bound, not too many. It answers the changed paths, sorted.
func (r Rules) check(repo *repo, changes []change) ([]string, error) {
	if len(changes) > maxFiles {
		return nil, fmt.Errorf("the run changed %d paths; an automation commits at most %d", len(changes), maxFiles)
	}
	var paths []string
	var total int64
	for _, c := range changes {
		p := c.path
		switch {
		case !pathRule.MatchString(p) || strings.Contains(p, "..") || strings.HasPrefix(p, "/"):
			return nil, fmt.Errorf("the run changed %q, a path no automation commits", p)
		case c.newMode == "120000" || c.oldMode == "120000":
			return nil, fmt.Errorf("the run made %s a link; an automation never commits a link", p)
		case c.newMode == "160000" || c.oldMode == "160000" && c.status != "D":
			want, ok := r.Gitlinks[p]
			if !ok {
				return nil, fmt.Errorf("the run moved the gitlink %s, which %s does not set", p, r.Kind)
			}
			if c.newSha != want {
				return nil, fmt.Errorf("the run moved the gitlink %s to %s, not to %s", p, c.newSha, want)
			}
		case c.oldMode == "160000":
			return nil, fmt.Errorf("the run removed the gitlink %s; an automation never removes one", p)
		case !r.allowed(p):
			return nil, fmt.Errorf("the run changed %s, which is outside what %s may commit (%s)", p, r.Kind, strings.Join(r.Paths, ", "))
		case c.status == "D":
		case c.newMode != "100644" && c.newMode != "100755":
			return nil, fmt.Errorf("the run left %s as mode %s; an automation commits only files", p, c.newMode)
		default:
			out, err := repo.git(nil, "cat-file", "-s", c.newSha)
			if err != nil {
				return nil, err
			}
			size, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("git answered no size for %s", p)
			}
			if size > maxFileBytes {
				return nil, fmt.Errorf("the run left %s at %d bytes; an automation commits files of at most %d", p, size, maxFileBytes)
			}
			total += size
			if total > maxTotalBytes {
				return nil, fmt.Errorf("the run changed more than %d bytes; an automation commits no more", maxTotalBytes)
			}
		}
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths, nil
}

// itemOf is the work item of the commit subject: the newest one the fold's
// newest 200 subjects name, the first of a scope, else "platform" (Java's
// prelude and postlude).
func itemOf(repo *repo, base string) string {
	out, err := repo.git(nil, "log", "-n", "200", "--format=%s", base)
	if err != nil {
		return "platform"
	}
	for _, line := range strings.Split(string(out), "\n") {
		if m := itemRule.FindStringSubmatch(line); m != nil {
			return m[1]
		}
	}
	return "platform"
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

// The files a bump kind's run leaves beside its worktree (in the volume's
// state), as Java's script left them in /tmp: what it applied, one
// `<ecosystem><TAB><name>` per line, and the body of the message.
const (
	BumpApplied = "bump-applied.tsv"
	BumpBody    = "bump-body.txt"
)

// OutputDir is where a kind's run leaves what is not committed, for the
// commit step: the volume's state, per worktree.
func OutputDir(volume, worktreeName string) string {
	return filepath.Join(volume, "state", "auto", worktreeName)
}

// message is the commit message of the kind: the chore subject, or for a
// bump the subject from the applied list and the body the run wrote, both
// read through an os.Root of the output directory: no link is followed.
func message(r Rules, item, outDir string) (string, error) {
	if !r.Bump {
		return Subject(r.Kind, item) + "\n", nil
	}
	root, err := os.OpenRoot(outDir)
	if err != nil {
		return "", fmt.Errorf("the run left no %s and %s: %v", BumpApplied, BumpBody, err)
	}
	defer root.Close()
	read := func(name string) (string, error) {
		f, err := root.Open(name)
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			return "", fmt.Errorf("%s is no file", name)
		}
		b, err := io.ReadAll(io.LimitReader(f, int64(maxBodyBytes)+1))
		if err != nil {
			return "", err
		}
		if len(b) > maxBodyBytes || bytes.IndexByte(b, 0) >= 0 || !utf8Valid(b) {
			return "", fmt.Errorf("%s is no text of at most %d bytes", name, maxBodyBytes)
		}
		return string(b), nil
	}
	applied, err := read(BumpApplied)
	if err != nil {
		return "", err
	}
	n := 0
	for _, line := range strings.Split(applied, "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	if n == 0 {
		return "", fmt.Errorf("the run changed files but wrote no %s naming what it applied", BumpApplied)
	}
	body, err := read(BumpBody)
	if err != nil {
		return "", err
	}
	msg := BumpSubject(item, n) + "\n"
	if body = strings.TrimRight(body, "\n"); body != "" {
		msg += "\n" + body + "\n"
	}
	return msg, nil
}

func utf8Valid(b []byte) bool { return strings.ToValidUTF8(string(b), "\x00") == string(b) }

// volumeOf is the volume a worktree is in: the parent of auto/.
func volumeOf(worktree string) string { return path.Dir(path.Dir(worktree)) }

// CommitMain is the commit step: stage, check, commit, store, print.
func CommitMain(getenv func(string) string, stdout, stderr io.Writer) int {
	wt, base := getenv("QITS_WORKTREE"), getenv("QITS_CI_SHA")
	if !worktreeRule.MatchString(wt) || filepath.Clean(wt) != wt || !shaRule.MatchString(base) {
		fmt.Fprintln(stderr, "qits-release: QITS_WORKTREE is no automation worktree, or QITS_CI_SHA no commit")
		return 2
	}
	rules, err := rulesFrom(getenv)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: "+err.Error())
		return 2
	}
	volume := volumeOf(wt)
	if info, err := os.Lstat(wt); err != nil || !info.IsDir() {
		fmt.Fprintln(stderr, "qits-release: the worktree is no directory")
		return 1
	}
	repo, err := newRepo(os.TempDir(), filepath.Join(volume, "git"))
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: "+err.Error())
		return 1
	}
	defer repo.close()
	summary, err := commit(repo, rules, wt, base, OutputDir(volume, filepath.Base(wt)))
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: "+rules.Kind+" is refused: "+err.Error())
		return 1
	}
	if summary.Commit == nil {
		fmt.Fprintf(stdout, "unchanged at fold %s: the %s regeneration changed nothing under the commit paths\n", base[:12], rules.Kind)
	} else {
		if err := storeObjects(repo, filepath.Join(volume, "git", "objects", "pack")); err != nil {
			fmt.Fprintln(stderr, "qits-release: the commit could not be stored on the volume: "+err.Error())
			return 1
		}
		fmt.Fprintf(stdout, "committed %s at fold %s: %d path(s)\n", *summary.Commit, base[:12], len(summary.Paths))
	}
	b, _ := json.Marshal(summary)
	fmt.Fprintln(stdout, SummaryPrefix+string(b))
	return 0
}

// commit stages the worktree against base, checks it and commits it.
func commit(repo *repo, rules Rules, wt, base, outDir string) (Summary, error) {
	summary := Summary{Kind: rules.Kind, Paths: []string{}}
	repo.env = []string{"GIT_WORK_TREE=" + wt, "GIT_INDEX_FILE=" + filepath.Join(repo.dir, "index")}
	if _, err := repo.git(nil, "cat-file", "-e", base+"^{commit}"); err != nil {
		return summary, fmt.Errorf("the object store lacks the fold %s", base)
	}
	if _, err := repo.git(nil, "read-tree", base); err != nil {
		return summary, err
	}
	if len(rules.Paths) > 0 {
		// Every change, so a path outside the allowlist is seen and refused.
		if _, err := repo.git(nil, "add", "--all", "--", "."); err != nil {
			return summary, err
		}
	}
	for p, sha := range rules.Gitlinks {
		if _, err := repo.git(nil, "update-index", "--add", "--cacheinfo", "160000,"+sha+","+p); err != nil {
			return summary, err
		}
	}
	out, err := repo.git(nil, "diff-index", "--cached", "--raw", "-z", "--no-renames", "--ignore-submodules=none", base)
	if err != nil {
		return summary, err
	}
	changes, err := readRaw(out)
	if err != nil {
		return summary, err
	}
	if summary.Paths, err = rules.check(repo, changes); err != nil {
		return summary, err
	}
	if len(summary.Paths) == 0 {
		return summary, nil
	}
	tree, err := repo.git(nil, "write-tree")
	if err != nil {
		return summary, err
	}
	msg, err := message(rules, itemOf(repo, base), outDir)
	if err != nil {
		return summary, err
	}
	repo.env = append(repo.env, identity()...)
	sha, err := repo.git([]byte(msg), "commit-tree", strings.TrimSpace(string(tree)), "-p", base, "-F", "-")
	if err != nil {
		return summary, err
	}
	c := strings.TrimSpace(string(sha))
	// A ref of this repository, so that the repack takes the commit in.
	if _, err := repo.git(nil, "update-ref", "refs/heads/automation", c); err != nil {
		return summary, err
	}
	summary.Commit = &c
	return summary, nil
}

func identity() []string {
	return []string{"GIT_AUTHOR_NAME=" + AuthorName, "GIT_AUTHOR_EMAIL=" + AuthorEmail,
		"GIT_COMMITTER_NAME=" + AuthorName, "GIT_COMMITTER_EMAIL=" + AuthorEmail}
}

// storeObjects packs the repository's own objects (not the alternate's) and
// copies the pack into the volume's store, the index last, through an
// os.Root so that no planted link takes a write elsewhere.
func storeObjects(repo *repo, packDir string) error {
	if _, err := repo.git(nil, "repack", "-a", "-d", "-l", "-q"); err != nil {
		return err
	}
	into, err := os.OpenRoot(packDir)
	if err != nil {
		return err
	}
	defer into.Close()
	packs, err := filepath.Glob(filepath.Join(repo.dir, "objects", "pack", "pack-*.idx"))
	if err != nil {
		return err
	}
	for _, idx := range packs {
		base := strings.TrimSuffix(filepath.Base(idx), ".idx")
		for _, ext := range []string{".pack", ".idx"} {
			if err := copyInto(into, filepath.Join(filepath.Dir(idx), base+ext), base+ext); err != nil {
				return err
			}
		}
	}
	return nil
}

// copyInto copies src to name in root, by a temporary name and a rename.
func copyInto(root *os.Root, src, name string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := "." + name + "." + strconv.Itoa(os.Getpid())
	out, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o444)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return root.Rename(tmp, name)
}

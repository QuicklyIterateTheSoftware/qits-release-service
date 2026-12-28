package automations

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// The stage of the publish step that reads the volume (feature qits-3378).
// It runs as a child of the publish step with a cleared environment: no
// token reaches it. It reads the automation's worktree only as files,
// never as a git repository: no object, ref, index, config, hook, replace
// ref, graft or alternate of the worktree is read. It compares the files
// with the fold's tree, which the publish step fetched from the githost
// into the request's object store (qits-3545), and builds the commit there:
//
//   - every file the fold tracks is read and hashed here (git's blob id),
//     so a change outside the kind's allowlist is seen and refused, named;
//   - a new file counts only where the allowlist admits it and git would
//     not ignore it: the fold's own .gitignore files (ignore.go), read from
//     the fold's tree, never from the worktree; nested repositories and
//     every .git are skipped, any commit a tool step made included;
//   - only regular files are taken, at most maxFileBytes each, with mode
//     644 or 755; a link or a directory at an allowlisted path is refused.
//
// The commit is the fold's tree with exactly those files, the gitlinks the
// service named, Java's author and subject. The stage prints the summary.

// StageCommand is the stage's command name; the publish step runs it.
const StageCommand = "automation-stage"

// entry is one path of the fold's tree.
type entry struct{ mode, id string }

// change is one path the stage commits: a file's new content (a copy in the
// stage's own directory of /tmp), or its removal.
type change struct {
	path, mode, copy string
	removed          bool
}

// StageMain is the stage: read, compare, build the commit, print.
func StageMain(getenv func(string) string, stdout, stderr io.Writer) int {
	wt, base, dir := getenv("QITS_WORKTREE"), getenv("QITS_CI_SHA"), getenv(envRepo)
	if !worktreeRule.MatchString(wt) || filepath.Clean(wt) != wt || !shaRule.MatchString(base) || dir != storeOf(wt) {
		fmt.Fprintln(stderr, "qits-release: the stage was given no automation worktree, fold commit or the request's object store")
		return 2
	}
	rules, err := rulesFrom(getenv)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: "+err.Error())
		return 2
	}
	work, err := os.MkdirTemp("", "qits-stage-")
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: "+err.Error())
		return 1
	}
	defer os.RemoveAll(work)
	r := &repo{dir: dir, work: work, timeout: 10 * time.Minute}
	summary, err := stage(r, rules, wt, base, getenv(envBaselineDir))
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: "+rules.Kind+" is refused: "+err.Error())
		return 1
	}
	// The publish step reads only the commit and keeps 1 MiB of this output:
	// a screenshot run of 7579 changed paths (1.2 MB) lost its line.
	printSummary(stdout, "", summary)
	return 0
}

func stage(r *repo, rules Rules, wt, base, baselineDir string) (Summary, error) {
	summary := Summary{Kind: rules.Kind, Paths: []string{}}
	info, err := os.Lstat(wt)
	if err != nil || !info.IsDir() {
		return summary, fmt.Errorf("the worktree %s is no directory", wt)
	}
	tree, err := treeOf(r, base)
	if err != nil {
		return summary, err
	}
	// From the volume's root: this runs in the target's preparer, which
	// shows every request's directory, and a link the repository's code put
	// on the way to the worktree would lead into another's (qits-4252).
	root, err := tool.OpenWorktree(wt)
	if err != nil {
		return summary, err
	}
	defer root.Close()
	useBaselines := len(baselineGlobs(rules.Kind)) > 0 && hasBaselinesDir(tree)
	changes, modifiedRefs, err := compare(root, rules, tree, useBaselines)
	if err != nil {
		return summary, err
	}
	ignore, err := foldIgnores(r, tree)
	if err != nil {
		return summary, err
	}
	news, err := untracked(root, rules, tree, ignore, false, useBaselines)
	if err != nil {
		return summary, err
	}
	changes = append(changes, news...)
	var stagedBaselines []StagedBaseline
	if useBaselines {
		var refChanges []change
		var handled map[string]bool
		stagedBaselines, refChanges, handled, err = scanBaselines(r, root, rules, tree, baselineDir)
		if err != nil {
			return summary, err
		}
		for _, p := range modifiedRefs {
			if !handled[p] {
				return summary, fmt.Errorf("the run changed %s without rendering its baseline file", p)
			}
		}
		changes = append(changes, refChanges...)
		if rules.ChangedOnly {
			if err := unchangedFreezes(root, rules.Kind, tree, handled); err != nil {
				return summary, err
			}
		}
		changes = append(changes, orphanFreezes(rules.Kind, tree, handled, changes)...)
	}
	if rules.Bump {
		if changes, err = bumpManifests(r, rules, tree, root, changes); err != nil {
			return summary, err
		}
	}
	if rules.Kind == MemoryLimitKind {
		if changes, err = memoryEdits(r, rules, tree, changes); err != nil {
			return summary, err
		}
	}
	if len(changes) > maxFiles {
		return summary, fmt.Errorf("the run changed %d paths; an automation commits at most %d", len(changes), maxFiles)
	}
	var total int64
	for i := range changes {
		if changes[i].removed || changes[i].copy != "" {
			continue
		}
		n, err := copyOut(root, r.work, &changes[i], i)
		if err != nil {
			return summary, err
		}
		if total += n; total > maxTotalBytes {
			return summary, fmt.Errorf("the run changed more than %d bytes; an automation commits no more", maxTotalBytes)
		}
	}
	commit, paths, err := build(r, rules, base, tree, changes)
	if err != nil {
		return summary, err
	}
	if len(stagedBaselines) > 0 {
		if err := writeBaselineManifest(baselineDir, stagedBaselines); err != nil {
			return summary, err
		}
	}
	summary.Commit, summary.Paths = commit, paths
	return summary, nil
}

// treeOf lists the fold's tree from the step's own repository.
func treeOf(r *repo, base string) (map[string]entry, error) {
	if _, err := r.git(nil, "cat-file", "-e", base+"^{commit}"); err != nil {
		return nil, fmt.Errorf("the repository of the step lacks the fold %s", base)
	}
	out, err := r.git(nil, "ls-tree", "-r", "-z", "--full-tree", base)
	if err != nil {
		return nil, err
	}
	tree := map[string]entry{}
	for _, line := range bytes.Split(out, []byte{0}) {
		if len(line) == 0 {
			continue
		}
		head, p, ok := strings.Cut(string(line), "\t")
		f := strings.Fields(head)
		if !ok || len(f) != 3 {
			return nil, fmt.Errorf("git listed a tree line it does not write: %q", line)
		}
		tree[p] = entry{mode: f[0], id: f[2]}
	}
	return tree, nil
}

// blobID is git's id of a blob of content (SHA-1 repositories).
func blobID(content io.Reader, size int64) (string, error) {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", size)
	n, err := io.Copy(h, content)
	if err != nil {
		return "", err
	}
	if n != size {
		return "", errors.New("the file changed while it was read")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// state is what the worktree holds at p: its blob id and mode, "" when it
// is gone, or kind "dir"/"other".
func state(root *os.Root, p string) (id, mode, kind string, err error) {
	info, err := root.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return "", "", "", nil
	}
	if err != nil {
		return "", "", "", err
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := root.Readlink(p)
		if err != nil {
			return "", "", "", err
		}
		id, err := blobID(strings.NewReader(target), int64(len(target)))
		return id, "120000", "link", err
	case info.IsDir():
		return "", "", "dir", nil
	case !info.Mode().IsRegular():
		return "", "", "other", nil
	}
	f, info, err := openFile(root, p)
	if err != nil {
		return "", "", "", err
	}
	defer f.Close()
	id, err = blobID(f, info.Size())
	mode = "100644"
	if info.Mode()&0o111 != 0 {
		mode = "100755"
	}
	return id, mode, "file", err
}

// readers is how many files states reads at once. The time goes into waiting
// for the disk: the 13000 files of qits-landing-app took up to 34 s one by one.
const readers = 16

// held is what state answers for one path.
type held struct {
	id, mode, kind string
	err            error
}

// states is state of each of paths, in their order.
func states(root *os.Root, paths []string) []held {
	out := make([]held, len(paths))
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(readers, len(paths)) {
		wg.Go(func() {
			for i := int(next.Add(1)) - 1; i < len(paths); i = int(next.Add(1)) - 1 {
				h := &out[i]
				h.id, h.mode, h.kind, h.err = state(root, paths[i])
			}
		})
	}
	wg.Wait()
	return out
}

// compare reads every path the fold tracks. One outside the allowlist that
// differs fails the run, named; one inside it that differs is a change.
// When useBaselines is true, a tracked baseline .ref modified in the worktree
// is returned in modifiedRefs rather than staged directly, so scanBaselines
// must back it with a rendered file on disk before it may change.
func compare(root *os.Root, rules Rules, tree map[string]entry, useBaselines bool) ([]change, []string, error) {
	paths := make([]string, 0, len(tree))
	for p := range tree {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	// A submodule's checkout is git state, not a file: the gitlinks are the
	// service's (Rules.Gitlinks), never read here.
	paths = slices.DeleteFunc(paths, func(p string) bool { return tree[p].mode == "160000" })
	held := states(root, paths)
	var changes []change
	var modifiedRefs []string
	for i, p := range paths {
		e := tree[p]
		id, mode, kind, err := held[i].id, held[i].mode, held[i].kind, held[i].err
		if err != nil {
			return nil, nil, fmt.Errorf("%s cannot be read: %v", p, err)
		}
		same := id == e.id && (e.mode == "120000") == (kind == "link")
		if rules.allowed(p) {
			same = same && (kind == "link" || mode == e.mode)
		}
		if same {
			continue
		}
		if !rules.allowed(p) {
			return nil, nil, fmt.Errorf("the run changed %s, which is outside what %s may commit (%s)", p, rules.Kind, strings.Join(rules.Paths, ", "))
		}
		switch kind {
		case "":
			changes = append(changes, change{path: p, removed: true})
		case "file":
			if useBaselines && isBaselineRefPath(rules.Kind, p) {
				modifiedRefs = append(modifiedRefs, p)
				continue
			}
			changes = append(changes, change{path: p, mode: mode})
		case "link":
			return nil, nil, fmt.Errorf("the run made %s a link; an automation never commits a link", p)
		default:
			return nil, nil, fmt.Errorf("the run left %s as no file (a %s); an automation commits only files", p, kind)
		}
	}
	return changes, modifiedRefs, nil
}

// untracked finds the new files the allowlist admits. A nested repository
// is skipped, as git skips it, unless strict (the QA check): there a new
// output inside one is still found, so a planted .git hides nothing.
func untracked(root *os.Root, rules Rules, tree map[string]entry, ignore ignoreRules, strict, useBaselines bool) ([]change, error) {
	if len(rules.Paths) == 0 {
		return nil, nil
	}
	tracked := map[string]bool{}
	for p := range tree {
		for d := path.Dir(p); d != "."; d = path.Dir(d) {
			tracked[d] = true
		}
	}
	var changes []change
	seen := 0
	err := fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if seen++; seen > maxWalk {
			return fmt.Errorf("the worktree holds more than %d entries", maxWalk)
		}
		if p == "." {
			return nil
		}
		if d.IsDir() {
			if _, isGitlink := tree[p]; isGitlink || d.Name() == ".git" || ((rules.SkipBaselines || useBaselines) && p == baselinesDir) || !tracked[p] && ignore.ignored(p, true) || !strict && nested(root, p) {
				return fs.SkipDir
			}
			return nil
		}
		if useBaselines && matchesBaselinePath(rules.Kind, p) {
			return nil
		}
		if _, known := tree[p]; known || !rules.allowed(p) || ignore.ignored(p, false) {
			return nil
		}
		if !safePath(p) {
			return fmt.Errorf("the run left %q, a path no automation commits", p)
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("the run made %s a link; an automation never commits a link", p)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("the run left %s as no file; an automation commits only files", p)
		}
		_, mode, _, err := state(root, p)
		if err != nil {
			return err
		}
		changes = append(changes, change{path: p, mode: mode})
		return nil
	})
	return changes, err
}

// nested says whether a directory is another repository's checkout.
func nested(root *os.Root, dir string) bool {
	_, err := root.Lstat(dir + "/.git")
	return err == nil
}

// copyOut copies a changed file into the step's own repository directory,
// as data, at most maxFileBytes. It answers its size.
func copyOut(root *os.Root, dir string, c *change, i int) (int64, error) {
	in, info, err := openFile(root, c.path)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	if info.Size() > maxFileBytes {
		return 0, fmt.Errorf("the run left %s at %d bytes; an automation commits files of at most %d", c.path, info.Size(), maxFileBytes)
	}
	c.copy = filepath.Join(dir, "copy-"+strconv.Itoa(i))
	out, err := os.OpenFile(c.copy, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(out, io.LimitReader(in, maxFileBytes+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > maxFileBytes {
		err = fmt.Errorf("the run left %s over %d bytes", c.path, maxFileBytes)
	}
	return n, err
}

// build writes the changes onto the fold's tree and commits it, or answers
// no commit when the tree is the fold's.
func build(r *repo, rules Rules, base string, tree map[string]entry, changes []change) (*string, []string, error) {
	r.env = []string{"GIT_INDEX_FILE=" + filepath.Join(r.work, "automation-index")}
	if _, err := r.git(nil, "read-tree", base); err != nil {
		return nil, nil, err
	}
	var copies bytes.Buffer
	for _, c := range changes {
		if !c.removed {
			copies.WriteString(c.copy + "\n")
		}
	}
	ids, err := r.git(copies.Bytes(), "hash-object", "-w", "--no-filters", "--stdin-paths")
	if err != nil {
		return nil, nil, err
	}
	idList := strings.Fields(string(ids))
	var info bytes.Buffer
	paths := []string{}
	k := 0
	for _, c := range changes {
		paths = append(paths, c.path)
		if c.removed {
			fmt.Fprintf(&info, "0 %s\t%s\x00", strings.Repeat("0", 40), c.path)
			continue
		}
		fmt.Fprintf(&info, "%s %s\t%s\x00", c.mode, idList[k], c.path)
		k++
	}
	for p, sha := range rules.Gitlinks {
		if e, ok := tree[p]; ok && e.mode == "160000" && e.id == sha {
			continue
		}
		if e, ok := tree[p]; ok && e.mode != "160000" {
			return nil, nil, fmt.Errorf("the gitlink %s is a file at the fold", p)
		}
		fmt.Fprintf(&info, "160000 %s\t%s\x00", sha, p)
		paths = append(paths, p)
	}
	if info.Len() == 0 {
		return nil, paths, nil
	}
	if _, err := r.git(info.Bytes(), "update-index", "-z", "--index-info"); err != nil {
		return nil, nil, err
	}
	written, err := r.git(nil, "write-tree")
	if err != nil {
		return nil, nil, err
	}
	msg := message(rules)
	r.env = append(r.env, identity()...)
	sha, err := r.git([]byte(msg), "commit-tree", strings.TrimSpace(string(written)), "-p", base, "-F", "-")
	if err != nil {
		return nil, nil, err
	}
	c := strings.TrimSpace(string(sha))
	sort.Strings(paths)
	return &c, paths, nil
}

func identity() []string {
	return []string{"GIT_AUTHOR_NAME=" + AuthorName, "GIT_AUTHOR_EMAIL=" + AuthorEmail,
		"GIT_COMMITTER_NAME=" + AuthorName, "GIT_COMMITTER_EMAIL=" + AuthorEmail}
}

// message is the commit message of the kind: the one the service composed
// (rulesFrom holds a bump to having one), else the chore subject.
func message(r Rules) string {
	if r.Message != "" {
		return r.Message
	}
	return Subject(r.Kind, r.Item) + "\n"
}

// bumpManifests holds a bump's manifests to the plan (manifests.go), made
// again here from the fold's blobs in the step's own repository: a pom.xml,
// Gradle catalog or go.mod the plan edits is committed as the plan says (a
// pom or catalog the run left as the fold had it too, since the run edits
// neither), a
// package.json must be the fold's with only the planned specifiers set,
// and no other manifest may change, apart from the poms a pact adopt edits.
func bumpManifests(r *repo, rules Rules, tree map[string]entry, root *os.Root, changes []change) ([]change, error) {
	var poms []string
	for p, e := range tree {
		if path.Base(p) == "pom.xml" && e.mode != "160000" {
			poms = append(poms, p)
		}
	}
	sort.Strings(poms)
	read := func(p string) ([]byte, error) {
		e, ok := tree[p]
		if !ok || e.mode == "160000" || e.mode == "120000" {
			return nil, refusef("refusing the bump: the fold holds no file %s", p)
		}
		return r.git(nil, "cat-file", "blob", e.id)
	}
	plan, err := planManifests(rules.Changes, poms, read)
	if err != nil {
		return nil, err
	}
	at := map[string]int{}
	for i, c := range changes {
		at[c.path] = i
		if !isManifest(c.path) {
			continue
		}
		_, exact := plan.exact[c.path]
		_, npm := plan.npm[c.path]
		switch {
		case c.removed:
			return nil, manifestErr(c.path, "removed")
		case !exact && !npm:
			return nil, manifestErr(c.path, "changed, and no planned edit touches it")
		}
	}
	paths := make([]string, 0, len(plan.exact))
	for p := range plan.exact {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for n, p := range paths {
		want := plan.exact[p]
		fold, err := read(p)
		if err != nil {
			return nil, err
		}
		commitBytes := want
		i, changed := at[p]
		if changed {
			left, err := readWorktree(root, p)
			if err != nil {
				return nil, err
			}
			switch {
			case bytes.Equal(left, want):
			case serviceEdits(p) && bytes.Equal(left, fold):
			case path.Base(p) == "go.mod" && goModLeft(want, left, plan.goBumps[p]):
				commitBytes = left
			default:
				return nil, manifestErr(p, "with other content than the planned edit")
			}
		} else if !serviceEdits(p) && !bytes.Equal(want, fold) {
			return nil, manifestErr(p, "as the fold had it, though the bump edits it")
		}
		if bytes.Equal(commitBytes, fold) {
			// Nothing to commit; a run that changed the file was refused above.
			continue
		}
		c := change{path: p, mode: tree[p].mode, copy: filepath.Join(r.work, "manifest-"+strconv.Itoa(n))}
		if err := os.WriteFile(c.copy, commitBytes, 0o600); err != nil {
			return nil, err
		}
		if changed {
			changes[i] = c
		} else {
			changes = append(changes, c)
			at[p] = len(changes) - 1
		}
	}
	for p, specs := range plan.npm {
		fold, err := read(p)
		if err != nil {
			return nil, err
		}
		i, changed := at[p]
		if !changed {
			if npmLeft(fold, fold, specs) {
				continue
			}
			return nil, manifestErr(p, "as the fold had it, though the bump moves "+specs[0].name)
		}
		left, err := readWorktree(root, changes[i].path)
		if err != nil {
			return nil, err
		}
		if !npmLeft(fold, left, specs) {
			return nil, manifestErr(p, "with other changes than the planned specifiers")
		}
	}
	return changes, nil
}

// readWorktree reads a file of the worktree as data, at most
// maxManifestBytes, never through a link.
func readWorktree(root *os.Root, p string) ([]byte, error) {
	f, _, err := openFile(root, p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxManifestBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%s cannot be read: %v", p, err)
	}
	if len(b) > maxManifestBytes {
		return nil, manifestErr(p, fmt.Sprintf("over %d bytes", maxManifestBytes))
	}
	return b, nil
}

// openFile opens a regular file of the worktree, never through a link:
// os.Root follows a link that stays inside the root, O_NOFOLLOW or not, so
// the opened file must be the very file Lstat finds at p, and no link.
func openFile(root *os.Root, p string) (*os.File, fs.FileInfo, error) {
	f, err := root.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|tool.NoBlock, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("%s cannot be read: %v", p, err)
	}
	info, err := f.Stat()
	at, lerr := root.Lstat(p)
	if err != nil || lerr != nil || !info.Mode().IsRegular() || !os.SameFile(info, at) {
		f.Close()
		return nil, nil, fmt.Errorf("the run left %s as no file; an automation commits only files", p)
	}
	return f, info, nil
}

// foldIgnores reads the fold's .gitignore files from the step's own
// repository.
func foldIgnores(r *repo, tree map[string]entry) (ignoreRules, error) {
	rules := ignoreRules{}
	for p, e := range tree {
		if path.Base(p) != ".gitignore" || e.mode != "100644" && e.mode != "100755" {
			continue
		}
		content, err := r.git(nil, "cat-file", "blob", e.id)
		if err != nil {
			return nil, err
		}
		rules.add(p, string(content))
	}
	return rules, nil
}

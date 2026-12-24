package automations

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	rel "qits.wohlben.eu/qits-release-service/internal/release"
)

// The release commit step (qits-3545, pipeline runner): the release
// commit is made in the request's object store and pushed from there, in
// place of the githost's commits API. It is a platform step of the tools
// image in the checkout phase (the preparer, where the store is, one store
// writer at a time) with a token whose only git ref is the fold branch:
//
//  1. With the token, it fetches the fold branch into the store, never the
//     whole history into an empty one (fetchFold).
//  2. The branch must stand at the fold, or at a release commit on it (one
//     parent, the fold, a release( subject). One with this release's
//     message is this release's own, written by an earlier run whose answer
//     was lost: it is taken as it is, and nothing is pushed again.
//  3. It makes the plan's edits again from the fold's tree in the store
//     (release.Bump) and refuses unless each file's size and SHA-256 are
//     the plan's, writes the commit with the release author, and pushes it
//     with a lease on what the branch stood at, so two runs never stack two
//     commits. The store keeps the fold branch at it.
//
// The service then checks the branch at the githost (parent, paths,
// content) as it checks a commit the githost wrote.

// ReleaseCommitCommand is the release commit step's command.
const ReleaseCommitCommand = "release-commit"

// What the release commit step is told beyond any step's.
const (
	// EnvReleaseEdits is the plan's edits as JSON: [{path, bytes, sha256}].
	EnvReleaseEdits = "QITS_RELEASE_EDITS"
	// EnvReleaseRequest is the request's qualified id, for the message.
	EnvReleaseRequest = "QITS_RELEASE_REQUEST"
)

var (
	releaseWorktreeRule = regexp.MustCompile(`^(/[A-Za-z0-9_-][A-Za-z0-9._-]*)+/rel/[A-Za-z0-9_-][A-Za-z0-9._-]{0,99}$`)
	qualifiedRule       = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,78}-rr-[0-9]{1,18}$`)
)

// maxEdits bounds the plan's edits a step takes.
const maxEdits = 200

// ReleaseCommitMain is the release commit step.
func ReleaseCommitMain(getenv func(string) string, stdout, stderr io.Writer) int {
	wt, fold, branch := getenv("QITS_WORKTREE"), getenv("QITS_CI_SHA"), getenv("QITS_CI_BRANCH")
	version, qid := getenv("QITS_VERSION"), getenv(EnvReleaseRequest)
	if ca := getenv("GIT_SSL_CAINFO"); ca != "" && filepath.IsAbs(ca) && filepath.Clean(ca) == ca && !strings.HasPrefix(ca, volumeOf(wt)) {
		caFile = ca
	}
	refuse := func(format string, args ...any) int {
		fmt.Fprintf(stderr, "qits-release: "+format+"\n", args...)
		return 2
	}
	var edits []rel.Edit
	switch {
	case !releaseWorktreeRule.MatchString(wt) || filepath.Clean(wt) != wt:
		return refuse("QITS_WORKTREE is no release worktree")
	case !shaRule.MatchString(fold):
		return refuse("QITS_CI_SHA is no commit")
	case !foldRule.MatchString(branch):
		return refuse("QITS_CI_BRANCH is no fold branch rel/<request>/fold")
	case !qualifiedRule.MatchString(qid):
		return refuse("%s is no request's qualified id", EnvReleaseRequest)
	case json.Unmarshal([]byte(getenv(EnvReleaseEdits)), &edits) != nil || len(edits) == 0 || len(edits) > maxEdits:
		return refuse("%s names no edits of a release commit", EnvReleaseEdits)
	}
	if _, ok := rel.TimeOf(version); !ok {
		return refuse("QITS_VERSION is no release version")
	}
	remote, header, err := remoteOf(getenv)
	if err != nil {
		return refuse("%s", err.Error())
	}
	r := &repo{dir: storeOf(wt), timeout: 10 * time.Minute}
	// The fold's checkout made the store; a volume made anew has none yet.
	if _, err := os.Stat(filepath.Join(r.dir, "HEAD")); err != nil {
		if err := os.MkdirAll(r.dir, 0o755); err != nil {
			fmt.Fprintln(stderr, "qits-release: the request's object store could not be made: "+err.Error())
			return 1
		}
		if _, err := r.git(nil, "init", "--quiet", "--bare", "--template=", r.dir); err != nil {
			fmt.Fprintln(stderr, "qits-release: the request's object store could not be made: "+err.Error())
			return 1
		}
	}
	withToken := tokenEnv(remote, header)
	msg := rel.Message(version, qid)
	ref := "refs/heads/" + branch

	// 1. The fold branch, from the githost, into the store.
	const foldRef = "refs/qits/release/fold"
	if err := r.fetchFold(getenv, withToken, remote, ref, foldRef, stderr); err != nil {
		fmt.Fprintln(stderr, "qits-release: the fold branch could not be fetched from the githost: "+redact(err.Error()))
		return ExitPushRefused
	}
	out, err := r.git(nil, "rev-parse", "--verify", foldRef+"^{commit}")
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: "+err.Error())
		return 1
	}
	head := strings.TrimSpace(string(out))

	// 2. Where it stands.
	if head != fold {
		parents, subject, err := commitOf(r, head)
		if err != nil || !slices.Equal(parents, []string{fold}) || !strings.HasPrefix(subject, "release(") {
			fmt.Fprintf(stderr, "qits-release: superseded: %s stands at %s, neither the fold %s nor a release commit on it\n", branch, short12(head), short12(fold))
			return ExitSuperseded
		}
		if subject == msg {
			if _, err := r.git(nil, "update-ref", ref, head); err != nil {
				fmt.Fprintln(stderr, "qits-release: "+err.Error())
				return 1
			}
			fmt.Fprintf(stdout, "qits-release: %s already stands at this release's commit %s; nothing is pushed\n", branch, head)
			return 0
		}
	}

	// 3. The commit, and the push.
	commit, err := buildRelease(r, fold, version, msg, edits)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: the release commit is refused: "+err.Error())
		return 1
	}
	if _, err := r.gitWith(withToken, "push", "--quiet", "--no-verify", "--force-with-lease="+ref+":"+head, remote, commit+":"+ref); err != nil {
		fmt.Fprintln(stderr, "qits-release: the githost did not take the push of "+commit+" to "+branch+": "+redact(err.Error()))
		return ExitPushRefused
	}
	if _, err := r.git(nil, "update-ref", ref, commit); err != nil {
		fmt.Fprintln(stderr, "qits-release: "+err.Error())
		return 1
	}
	fmt.Fprintf(stdout, "qits-release: pushed the release commit %s of %s to %s (fold %s)\n", commit, version, branch, short12(fold))
	return 0
}

// commitOf reads a commit's parents and its message's first line.
func commitOf(r *repo, sha string) ([]string, string, error) {
	raw, err := r.git(nil, "cat-file", "commit", sha)
	if err != nil {
		return nil, "", err
	}
	head, msg, _ := strings.Cut(string(raw), "\n\n")
	var parents []string
	for _, line := range strings.Split(head, "\n") {
		if p, ok := strings.CutPrefix(line, "parent "); ok {
			parents = append(parents, p)
		}
	}
	subject, _, _ := strings.Cut(msg, "\n")
	return parents, subject, nil
}

// buildRelease makes the plan's edits from the fold's tree in the store,
// checks them against the plan, and commits them onto the fold.
func buildRelease(r *repo, fold, version, msg string, want []rel.Edit) (string, error) {
	out, err := r.git(nil, "ls-tree", "-r", "-z", "--full-tree", fold)
	if err != nil {
		return "", fmt.Errorf("the store lacks the fold %s", short12(fold))
	}
	modes := map[string]string{}
	var paths []string
	for _, line := range bytes.Split(out, []byte{0}) {
		head, p, ok := strings.Cut(string(line), "\t")
		if f := strings.Fields(head); ok && len(f) == 3 {
			modes[p] = f[0]
			paths = append(paths, p)
		}
	}
	read := func(p string) ([]byte, error) {
		if _, ok := modes[p]; !ok {
			return nil, fmt.Errorf("the fold has no %s", p)
		}
		return r.git(nil, "cat-file", "blob", fold+":"+p)
	}
	content, err := rel.Bump(paths, read, version)
	if err != nil {
		return "", err
	}
	sort.Slice(want, func(i, j int) bool { return want[i].Path < want[j].Path })
	if got := rel.Edits(content); !slices.Equal(got, want) {
		return "", fmt.Errorf("the fold's manifests read differently than the plan: %d file(s) made, %d planned", len(got), len(want))
	}
	work, err := os.MkdirTemp("", "qits-release-commit-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)
	r.env = []string{"GIT_INDEX_FILE=" + filepath.Join(work, "index")}
	defer func() { r.env = nil }()
	if _, err := r.git(nil, "read-tree", fold); err != nil {
		return "", err
	}
	var info bytes.Buffer
	for _, e := range want {
		mode := modes[e.Path]
		if mode != "100644" && mode != "100755" {
			return "", fmt.Errorf("%s is no file of the fold", e.Path)
		}
		id, err := r.git(content[e.Path], "hash-object", "-w", "--no-filters", "--stdin")
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&info, "%s %s\t%s\x00", mode, strings.TrimSpace(string(id)), e.Path)
	}
	if _, err := r.git(info.Bytes(), "update-index", "-z", "--index-info"); err != nil {
		return "", err
	}
	tree, err := r.git(nil, "write-tree")
	if err != nil {
		return "", err
	}
	a := rel.Author
	r.env = append(r.env, "GIT_AUTHOR_NAME="+a.Name, "GIT_AUTHOR_EMAIL="+a.Email, "GIT_COMMITTER_NAME="+a.Name, "GIT_COMMITTER_EMAIL="+a.Email)
	sha, err := r.git([]byte(msg+"\n"), "commit-tree", strings.TrimSpace(string(tree)), "-p", fold, "-F", "-")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(sha)), nil
}

func short12(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

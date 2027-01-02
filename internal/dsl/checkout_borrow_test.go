package dsl

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/workspacefill"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// The project and repository of the borrow tests: the node mirror keeps the
// repository at NodeGitObjects(borrowProject, "qits-x").
const borrowProject = "0b6c1f2e-4d3a-4b5c-8d9e-0f1a2b3c4d5e"

// nodeGit is a node git mirror on disk, as the runner mounts it read-only at
// NodeGitDir: <dir>/<project id>/<name>.git, a mirror clone, repacked.
type nodeGit struct {
	t   *testing.T
	dir string
}

// newNodeGit mirrors repo as the node mirror holds it now and makes the
// whole mirror unwritable; the test ends with it writable again.
func newNodeGit(t *testing.T, repo *gitserver.Repo) *nodeGit {
	t.Helper()
	return newNodeGitAs(t, "qits-x", repo)
}

// newNodeGitAs mirrors repo under borrowProject/<name>.git and makes the whole
// mirror unwritable; the test ends with it writable again.
func newNodeGitAs(t *testing.T, name string, repo *gitserver.Repo) *nodeGit {
	t.Helper()
	n := &nodeGit{t: t, dir: t.TempDir()}
	n.syncRepo(name, repo)
	t.Cleanup(func() { n.writable(true) })
	return n
}

// repo is the mirror's repository directory.
func (n *nodeGit) repo() string {
	return filepath.Join(n.dir, borrowProject, "qits-x.git")
}

// objects is the line the store's alternates file holds.
func (n *nodeGit) objects() string {
	return strings.Replace(NodeGitObjects(borrowProject, "qits-x"), NodeGitDir, n.dir, 1)
}

// sync makes the mirror what repo is now, and unwritable.
func (n *nodeGit) sync(repo *gitserver.Repo) {
	n.t.Helper()
	n.syncRepo("qits-x", repo)
}

// syncRepo mirrors repo at borrowProject/<name>.git and makes the mirror unwritable.
func (n *nodeGit) syncRepo(name string, repo *gitserver.Repo) {
	n.t.Helper()
	n.writable(true)
	at := filepath.Join(n.dir, borrowProject, name+".git")
	if err := os.RemoveAll(at); err != nil {
		n.t.Fatal(err)
	}
	gitserver.Git(n.t, "", "clone", "--quiet", "--mirror", "--", repo.Bare(), at)
	gitserver.Git(n.t, at, "repack", "-a", "-d", "-q")
	n.writable(false)
}

// writable adds or takes away every write permission under the mirror.
func (n *nodeGit) writable(add bool) {
	_ = filepath.WalkDir(n.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		mode := info.Mode().Perm() &^ 0o222
		if add {
			mode |= 0o200
		}
		return os.Chmod(p, mode)
	})
}

// borrowing makes v's steps see the mirror at NodeGitDir.
func (v *volume) borrowing(n *nodeGit) *volume {
	if v.edits == nil {
		v.edits = map[string]string{}
	}
	v.edits[NodeGitDir] = n.dir
	return v
}

// checkoutOf runs the checkout step of the borrow tests' repository.
func (v *volume) checkoutOf(url, branch, sha, worktree string) (string, int) {
	v.t.Helper()
	step := platformFileStep(Checkout, "checkout", "checkout.sh", checkoutTimeout)
	return v.run(step, map[string]string{"QITS_CI_REPOSITORY_URL": url, "QITS_CI_BRANCH": branch, "QITS_CI_SHA": sha,
		"QITS_WORKTREE": worktree, "QITS_CI_PROJECT_ID": borrowProject, "QITS_CI_REPO_NAME": "qits-x"})
}

// ownBytes is the size of the store's own packs: what it does not borrow.
func (v *volume) ownBytes() int64 {
	v.t.Helper()
	var total int64
	matches, _ := filepath.Glob(v.root + "/git/objects/pack/*.pack")
	for _, m := range matches {
		fi, err := os.Stat(m)
		if err != nil {
			v.t.Fatal(err)
		}
		total += fi.Size()
	}
	return total
}

// hardlinkFrom populates v's bare git store from n using workspacefill.BareCommand,
// exactly as the keeper's makeScript does (qits-5405).
func (v *volume) hardlinkFrom(n *nodeGit) *volume {
	v.t.Helper()
	argv, err := workspacefill.BareCommand(borrowProject, "qits-x", v.root+"/git", "")
	if err != nil {
		v.t.Fatal(err)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), "QITS_FILL_MIRROR="+n.dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		v.t.Fatalf("bare link failed: %v\n%s", err, out)
	}
	return v
}

// A checkout on a hardlinked store that already holds the commit skips
// fetching the branch from both mirror and githost (qits-5405). A release
// checkout (QITS_VERSION) still fetches refs/heads/main for migration checks.
func TestHardlinkedCheckoutSkipsFetchWhenCommitPresent(t *testing.T) {
	t.Parallel()
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	big(t, repo, "main", "blob1")
	sha := repo.Commit(fold, "f", "1\n")
	node := newNodeGit(t, repo)
	before := treeHash(t, node.dir)

	v := newVolume(t, srv).hardlinkFrom(node).borrowing(node)
	served := len(srv.Served())
	out, code := v.checkoutOf(repo.URL, fold, sha, "/workspace/fold")
	if code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if got := len(srv.Served()) - served; got != 0 {
		t.Fatalf("githost served %d requests when commit was already in hardlinked store, want 0", got)
	}
	if v.git("/workspace/fold", "rev-parse", "HEAD") != sha {
		t.Fatal("not at the expected commit")
	}
	if _, err := os.Lstat(v.root + "/git/objects/info/alternates"); err == nil {
		t.Fatal("hardlinked checkout wrote objects/info/alternates")
	}
	if treeHash(t, node.dir) != before {
		t.Fatal("the node mirror was written")
	}

	// Release checkout still refreshes refs/heads/main even when sha is already present.
	newMain := repo.Commit("main", "migrations/V2.sql", "select 2;\n")
	if out, code := v.releaseCheckout(repo.URL, sha); code != 0 {
		t.Fatalf("release checkout (%d):\n%s", code, out)
	}
	if got := v.git("/workspace/git", "rev-parse", "refs/qits/migration-check-main"); got != newMain {
		t.Fatalf("migration-check-main = %s, want %s", got, newMain)
	}
	v.noToken()
}

// When a newer commit has landed in the node mirror after the store was
// linked, checkout fetches it from /qits-node-git first without hitting the
// githost, leaving the unwritable mirror untouched and writing no alternates.
func TestHardlinkedCheckoutFetchesLocalMirrorFirst(t *testing.T) {
	t.Parallel()
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	big(t, repo, "main", "blob1")
	node := newNodeGit(t, repo)
	v := newVolume(t, srv).hardlinkFrom(node).borrowing(node)

	big(t, repo, fold, "blob2")
	sha := repo.Commit(fold, "f", "1\n")
	node.sync(repo)
	before := treeHash(t, node.dir)

	served := len(srv.Served())
	out, code := v.checkoutOf(repo.URL, fold, sha, "/workspace/fold")
	if code != 0 || !strings.Contains(out, "fetched "+sha+" from the node mirror") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if got := len(srv.Served()) - served; got != 0 {
		t.Fatalf("githost served %d requests when commit was in the local mirror, want 0", got)
	}
	if v.git("/workspace/fold", "rev-parse", "HEAD") != sha {
		t.Fatal("not at the mirror's commit")
	}
	if _, err := os.Lstat(v.root + "/git/objects/info/alternates"); err == nil {
		t.Fatal("checkout wrote objects/info/alternates")
	}
	v.git("/workspace/git", "fsck", "--no-progress", "--no-dangling")
	v.noToken()
	if treeHash(t, node.dir) != before {
		t.Fatal("the node mirror was written")
	}
}

// When the mirror is behind and lacks the target commit, checkout falls back
// to the githost, which sends only the delta because the hardlinked store
// already holds the repository's packs and refs. A commit, a derived branch
// made and reset, and a push leave the unwritable mirror untouched.
func TestHardlinkedCheckoutFallsBackToGithostForDelta(t *testing.T) {
	t.Parallel()
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	big(t, repo, "main", "blob1")
	node := newNodeGit(t, repo)
	before := treeHash(t, node.dir)
	big(t, repo, fold, "blob2")
	sha := repo.Commit(fold, "f", "1\n")

	plain := newVolume(t, srv)
	n := len(srv.Served())
	if out, code := plain.checkoutOf(repo.URL, fold, sha, "/workspace/fold"); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	full := bytesSince(srv, n)
	if _, err := os.Stat(plain.root + "/git/objects/info/alternates"); err == nil {
		t.Fatal("a store without a mirror names an alternate")
	}

	v := newVolume(t, srv).hardlinkFrom(node).borrowing(node)
	n = len(srv.Served())
	out, code := v.checkoutOf(repo.URL, fold, sha, "/workspace/fold")
	if code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	got := bytesSince(srv, n)
	t.Logf("the githost sent %d bytes without the linked store, %d with it", full, got)
	// Two incompressible MiB of history, one of them already hardlinked in the
	// store: the githost sends about half.
	if full < 2<<20 || got < 1<<20 || got*10 > full*6 {
		t.Fatalf("the githost sent %d bytes with the linked store (%d without); want about the one new MiB", got, full)
	}
	if v.git("/workspace/fold", "rev-parse", "HEAD") != sha {
		t.Fatal("not at the githost's commit")
	}
	if _, err := os.Lstat(v.root + "/git/objects/info/alternates"); err == nil {
		t.Fatal("checkout wrote objects/info/alternates")
	}
	v.git("/workspace/git", "fsck", "--no-progress", "--no-dangling")
	v.noToken()

	// The next move fetches only its own commit.
	n = len(srv.Served())
	next := repo.Commit(fold, "f", "2\n")
	if out, code := v.checkoutOf(repo.URL, fold, next, "/workspace/fold"); code != 0 || bytesSince(srv, n) > 4<<10 {
		t.Fatalf("the next move (%d, %d bytes):\n%s", code, bytesSince(srv, n), out)
	}

	// A commit, a derived branch made and reset, and a push, all from the store.
	wt := v.root + "/fold"
	write(t, wt+"/f", "automation output\n", 0o644)
	v.git("/workspace/fold", "commit", "--quiet", "-am", "an automation commit")
	v.git("/workspace/fold", "branch", "rel/x-rr-1/auto", "HEAD")
	write(t, wt+"/g", "release\n", 0o644)
	v.git("/workspace/fold", "add", "g")
	v.git("/workspace/fold", "commit", "--quiet", "-m", "the release commit")
	release := v.git("/workspace/fold", "rev-parse", "HEAD")
	v.git("/workspace/fold", "reset", "--quiet", "--hard", "rel/x-rr-1/auto")
	v.git("/workspace/fold", "branch", "-f", "rel/x-rr-1/auto", release)
	v.git("/workspace/fold", "push", "--quiet", repo.Bare(), "rel/x-rr-1/auto:refs/heads/rel/x-rr-1/auto")
	if repo.Head("rel/x-rr-1/auto") != v.git("/workspace/fold", "rev-parse", "rel/x-rr-1/auto") {
		t.Fatal("the push did not land")
	}
	v.git("/workspace/git", "fsck", "--no-progress", "--no-dangling")
	if treeHash(t, node.dir) != before {
		t.Fatal("the node mirror was written")
	}
}

// Because the store's objects are hardlinked rather than borrowed via
// alternates, deleting or resetting the node mirror between steps never
// breaks the store or triggers a refetch.
func TestHardlinkedCheckoutSurvivesMirrorDeletionBetweenSteps(t *testing.T) {
	t.Parallel()
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	big(t, repo, "main", "blob1")
	sha1 := repo.Commit(fold, "f", "1\n")
	node := newNodeGit(t, repo)

	v := newVolume(t, srv).hardlinkFrom(node).borrowing(node)
	if out, code := v.checkoutOf(repo.URL, fold, sha1, "/workspace/fold"); code != 0 {
		t.Fatalf("step 1 (%d):\n%s", code, out)
	}

	// Delete the entire mirror between steps (mirror reset).
	node.writable(true)
	if err := os.RemoveAll(node.dir); err != nil {
		t.Fatal(err)
	}

	// Step 2 at the same commit needs zero githost requests.
	served := len(srv.Served())
	out, code := v.checkoutOf(repo.URL, fold, sha1, "/workspace/auto/check")
	if code != 0 || strings.Contains(out, "fetches what it borrowed") {
		t.Fatalf("step 2 after mirror delete (%d):\n%s", code, out)
	}
	if len(srv.Served()) != served {
		t.Fatalf("step 2 hit githost %d times after mirror delete, want 0", len(srv.Served())-served)
	}

	// Step 3 at a new commit fetches only the small delta from githost.
	sha2 := repo.Commit(fold, "f", "2\n")
	n := len(srv.Served())
	out, code = v.checkoutOf(repo.URL, fold, sha2, "/workspace/fold")
	if code != 0 || strings.Contains(out, "fetches what it borrowed") {
		t.Fatalf("step 3 after mirror delete (%d):\n%s", code, out)
	}
	if got := bytesSince(srv, n); got > 16<<10 {
		t.Fatalf("step 3 downloaded %d bytes after mirror delete, want only the small delta", got)
	}
	if got := v.git("/workspace/fold", "cat-file", "-t", sha2+":blob1"); got != "blob" {
		t.Fatalf("blob1 missing after mirror delete: %s", got)
	}
	v.git("/workspace/git", "fsck", "--no-progress", "--no-dangling")
}

// Malformed project ids and repository names ignore the mirror: the step
// fetches from the githost and writes no alternate.
func TestABorrowNeedsAProjectIDAndARepositoryName(t *testing.T) {
	t.Parallel()
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	sha := repo.Commit(fold, "f", "1\n")
	node := newNodeGit(t, repo)
	step := platformFileStep(Checkout, "checkout", "checkout.sh", checkoutTimeout)
	for name, env := range map[string]map[string]string{
		"no project":    {"QITS_CI_REPO_NAME": "qits-x"},
		"a slug":        {"QITS_CI_PROJECT_ID": "qits", "QITS_CI_REPO_NAME": "qits-x"},
		"a traversal":   {"QITS_CI_PROJECT_ID": borrowProject, "QITS_CI_REPO_NAME": "../" + borrowProject + "/qits-x"},
		"a dot name":    {"QITS_CI_PROJECT_ID": borrowProject, "QITS_CI_REPO_NAME": ".qits-x"},
		"a long name":   {"QITS_CI_PROJECT_ID": borrowProject, "QITS_CI_REPO_NAME": strings.Repeat("x", 101)},
		"another repo":  {"QITS_CI_PROJECT_ID": borrowProject, "QITS_CI_REPO_NAME": "qits-y"},
		"an upper uuid": {"QITS_CI_PROJECT_ID": strings.ToUpper(borrowProject), "QITS_CI_REPO_NAME": "qits-x"},
	} {
		v := newVolume(t, srv).borrowing(node)
		env["QITS_CI_REPOSITORY_URL"], env["QITS_CI_BRANCH"], env["QITS_CI_SHA"], env["QITS_WORKTREE"] = repo.URL, fold, sha, "/workspace/fold"
		out, code := v.run(step, env)
		if code != 0 || strings.Contains(out, "from the node mirror") {
			t.Fatalf("%s (%d):\n%s", name, code, out)
		}
		if _, err := os.Lstat(v.root + "/git/objects/info/alternates"); err == nil {
			t.Fatalf("%s: the store names an alternate", name)
		}
	}
}

// A pre-cutover store that borrowed via alternates, checked out where the
// mirror is not mounted, still drops its line and fetches what the commit
// needs from the githost during Stage 2.
func TestAStoreDropsItsLineWhereTheMirrorIsNotMounted(t *testing.T) {
	t.Parallel()
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	big(t, repo, "main", "blob1")
	sha := repo.Commit(fold, "f", "1\n")
	node := newNodeGit(t, repo)
	v := newVolume(t, srv).borrowing(node)
	v.git("", "init", "--quiet", "--bare", "--template=", v.root+"/git")
	write(t, v.root+"/git/objects/info/alternates", node.objects()+"\n", 0o644)
	if out, code := v.checkoutOf(repo.URL, fold, sha, "/workspace/fold"); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if own := v.ownBytes(); own > 100<<10 {
		t.Fatalf("the store holds %d bytes of its own", own)
	}
	node.writable(true)
	if err := os.Rename(node.dir, node.dir+".unmounted"); err != nil {
		t.Fatal(err)
	}
	next := repo.Commit(fold, "f", "2\n")
	out, code := v.checkoutOf(repo.URL, fold, next, "/workspace/fold")
	if code != 0 || !strings.Contains(out, "the node mirror's objects are not mounted here") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if _, err := os.Lstat(v.root + "/git/objects/info/alternates"); err == nil {
		t.Fatal("the store still names the mirror")
	}
	if got := v.git("/workspace/fold", "cat-file", "-t", next+":blob1"); got != "blob" {
		t.Fatalf("the store lacks a file of the commit: %s", got)
	}
}

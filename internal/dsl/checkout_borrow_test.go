package dsl

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	n := &nodeGit{t: t, dir: t.TempDir()}
	n.sync(repo)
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
	n.writable(true)
	if err := os.RemoveAll(n.repo()); err != nil {
		n.t.Fatal(err)
	}
	gitserver.Git(n.t, "", "clone", "--quiet", "--mirror", "--", repo.Bare(), n.repo())
	gitserver.Git(n.t, n.repo(), "repack", "-a", "-d", "-q")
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

// A checkout of a repository the node mirror holds transfers only the fold
// and what the mirror lacks: the githost sends the new MiB and not the old
// one, which the store borrows and does not hold. Its one alternate is the
// mirror's objects. A commit, a derived branch made and reset, and a push
// from the store then leave the unwritable mirror byte for byte as it was.
func TestACheckoutBorrowsTheNodeMirrorsObjects(t *testing.T) {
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

	v := newVolume(t, srv).borrowing(node)
	n = len(srv.Served())
	out, code := v.checkoutOf(repo.URL, fold, sha, "/workspace/fold")
	if code != 0 || !strings.Contains(out, "borrowing the node mirror's objects of qits-x; the git host sends only what the mirror lacks") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	got := bytesSince(srv, n)
	t.Logf("the githost sent %d bytes without the mirror, %d with it", full, got)
	if full < 2<<20 || got < 1<<20 || got > 1<<20+100<<10 {
		t.Fatalf("the githost sent %d bytes with the mirror (%d without); want the one new MiB", got, full)
	}
	if v.git("/workspace/fold", "rev-parse", "HEAD") != sha {
		t.Fatal("not at the githost's commit")
	}
	if b, err := os.ReadFile(v.root + "/git/objects/info/alternates"); err != nil || string(b) != node.objects()+"\n" {
		t.Fatalf("alternates = %q (%v), want the mirror's objects", b, err)
	}
	if own := v.ownBytes(); own > 1<<20+100<<10 {
		t.Fatalf("the store holds %d bytes of its own; want only the new MiB", own)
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

// Where the mirror's refs are not mounted (a request's lease sees its
// objects alone), the store still borrows them, and copies what the commit
// needs into its own packs, as no tip says what the mirror keeps. The
// githost decides: a commit it does not lead to is fetched from it alone,
// and one it does not have is refused, even where the mirror has it.
func TestABorrowWithoutTheMirrorsRefs(t *testing.T) {
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	big(t, repo, "main", "blob1")
	sha := repo.Commit(fold, "f", "1\n")
	node := newNodeGit(t, repo)
	node.writable(true)
	for _, p := range []string{"HEAD", "packed-refs", "refs", "config"} {
		if err := os.RemoveAll(filepath.Join(node.repo(), p)); err != nil {
			t.Fatal(err)
		}
	}
	node.writable(false)

	v := newVolume(t, srv).borrowing(node)
	out, code := v.checkoutOf(repo.URL, fold, sha, "/workspace/fold")
	if code != 0 || !strings.Contains(out, "borrowing the node mirror's objects of qits-x\n") ||
		!strings.Contains(out, "objects into the store that no tip of the node mirror keeps") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	// The store holds the commit's objects on its own: the mirror may go.
	v.git("/workspace/git", "-c", "core.alternateRefsCommand=true", "fsck", "--no-progress", "--no-dangling")
	node.writable(true)
	moved := node.dir + ".gone"
	if err := os.Rename(node.dir, moved); err != nil {
		t.Fatal(err)
	}
	if got := v.git("/workspace/fold", "cat-file", "-t", sha+":blob1"); got != "blob" {
		t.Fatalf("the store lost a borrowed object: %s", got)
	}
	if err := os.Rename(moved, node.dir); err != nil {
		t.Fatal(err)
	}
	node.writable(false)

	// The branch is rewritten: the mirror still has the old commit, the
	// githost's branch no longer leads to it, another branch keeps it.
	gitserver.Git(t, repo.Bare(), "update-ref", "refs/heads/keep", sha)
	gitserver.Git(t, repo.Bare(), "update-ref", "refs/heads/"+fold, gitserver.Git(t, repo.Bare(), "rev-parse", "main"))
	v2 := newVolume(t, srv).borrowing(node)
	out, code = v2.checkoutOf(repo.URL, fold, sha, "/workspace/fold")
	if code != 0 || !strings.Contains(out, "it is fetched from the git host alone") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	// Now the githost has it no more: refused, though the mirror has it.
	gitserver.Git(t, repo.Bare(), "update-ref", "-d", "refs/heads/keep")
	gitserver.Git(t, repo.Bare(), "reflog", "expire", "--expire=now", "--all")
	gitserver.Git(t, repo.Bare(), "gc", "--quiet", "--prune=now")
	v3 := newVolume(t, srv).borrowing(node)
	if out, code := v3.checkoutOf(repo.URL, fold, sha, "/workspace/fold"); code == 0 || !strings.Contains(out, "the githost no longer has") {
		t.Fatalf("a commit only the mirror has was checked out (%d):\n%s", code, out)
	}
}

// The trust check allows the store one alternates line, exactly the node
// mirror's objects of this repository. A changed line, a planted one, a
// line with a tail, or any line while nothing is borrowed, is taken away:
// the step stops once (exit 3), and the next one puts the right line back.
func TestAChangedOrPlantedAlternatesLineIsRefused(t *testing.T) {
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	sha := repo.Commit(fold, "f", "1\n")
	node := newNodeGit(t, repo)
	elsewhere := t.TempDir()
	gitserver.Git(t, "", "init", "--quiet", "--bare", elsewhere)
	alternates := "/git/objects/info/alternates"

	v := newVolume(t, srv).borrowing(node)
	if out, code := v.checkoutOf(repo.URL, fold, sha, "/workspace/fold"); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	for name, line := range map[string]string{
		"another store":     elsewhere + "/objects\n",
		"a second line":     node.objects() + "\n" + elsewhere + "/objects\n",
		"a tail":            node.objects() + strings.Repeat("\n", 5000) + elsewhere + "/objects\n",
		"a relative path":   "../../fold/objects\n",
		"another repo name": strings.Replace(node.objects(), "qits-x.git", "qits-y.git", 1) + "\n",
	} {
		write(t, v.root+alternates, line, 0o644)
		out, code := v.checkoutOf(repo.URL, fold, sha, "/workspace/fold")
		if code != 3 || !strings.Contains(out, "objects/info/alternates; it is put back") {
			t.Fatalf("%s (%d):\n%s", name, code, out)
		}
		if out, code := v.checkoutOf(repo.URL, fold, sha, "/workspace/fold"); code != 0 {
			t.Fatalf("after %s (%d):\n%s", name, code, out)
		}
		if b, _ := os.ReadFile(v.root + alternates); string(b) != node.objects()+"\n" {
			t.Fatalf("after %s: alternates = %q", name, b)
		}
	}
	if err := os.Symlink(elsewhere+"/objects", v.root+alternates+".tmp"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(v.root+alternates+".tmp", v.root+alternates); err != nil {
		t.Fatal(err)
	}
	if out, code := v.checkoutOf(repo.URL, fold, sha, "/workspace/fold"); code != 3 {
		t.Fatalf("a link (%d):\n%s", code, out)
	}

	// Planted in a store that borrows nothing: refused the same way.
	plain := newVolume(t, srv)
	if out, code := plain.checkoutOf(repo.URL, fold, sha, "/workspace/fold"); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	write(t, plain.root+alternates, node.objects()+"\n", 0o644)
	if out, code := plain.checkoutOf(repo.URL, fold, sha, "/workspace/fold"); code != 3 {
		t.Fatalf("a line in a store that borrows nothing (%d):\n%s", code, out)
	}
	if _, err := os.Lstat(plain.root + alternates); err == nil {
		t.Fatal("the planted line stayed")
	}
}

// Malformed project ids and repository names borrow nothing: the step
// fetches everything from the githost and the store names no alternate.
func TestABorrowNeedsAProjectIDAndARepositoryName(t *testing.T) {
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
		if code != 0 || strings.Contains(out, "borrowing") {
			t.Fatalf("%s (%d):\n%s", name, code, out)
		}
		if _, err := os.Lstat(v.root + "/git/objects/info/alternates"); err == nil {
			t.Fatalf("%s: the store names an alternate", name)
		}
	}
}

// A store that borrowed, checked out where the mirror is not mounted (a
// node without it, a lease made before the mirror held the repository),
// drops its line and fetches what the commit needs from the githost.
func TestAStoreDropsItsLineWhereTheMirrorIsNotMounted(t *testing.T) {
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	big(t, repo, "main", "blob1")
	sha := repo.Commit(fold, "f", "1\n")
	node := newNodeGit(t, repo)
	v := newVolume(t, srv).borrowing(node)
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
	if code != 0 || !strings.Contains(out, "names an alternate this step does not borrow") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if _, err := os.Lstat(v.root + "/git/objects/info/alternates"); err == nil {
		t.Fatal("the store still names the mirror")
	}
	if got := v.git("/workspace/fold", "cat-file", "-t", next+":blob1"); got != "blob" {
		t.Fatalf("the store lacks a file of the commit: %s", got)
	}
}

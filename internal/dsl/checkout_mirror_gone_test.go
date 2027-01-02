package dsl

import (
	"os"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// goneMirror is a store that borrowed from a node mirror which is then not
// mounted any more (qits-5090): the fold is checked out, and what the store
// needs of the history is in the mirror alone.
type goneMirror struct {
	*volume
	repo *gitserver.Repo
	node *nodeGit
}

const (
	srcA   = "/workspace/src/a"
	foldWT = "/workspace/fold"
	aRef   = "refs/qits/worktrees/src/a"
)

// borrowed makes the store; with release, by the checkout of a release,
// which fetches main too, after main moved past the fold.
func borrowed(t *testing.T, release bool) *goneMirror {
	t.Helper()
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	big(t, repo, "main", "blob1")
	repo.Commit(fold, "f", "1\n")
	if release {
		repo.Commit("main", "other", "ahead\n")
	}
	node := newNodeGit(t, repo)
	g := &goneMirror{volume: newVolume(t, srv).borrowing(node), repo: repo, node: node}
	// Pre-cutover borrowing store: bare store with objects/info/alternates pointing at the mirror.
	g.git("", "init", "--quiet", "--bare", "--template=", g.root+"/git")
	write(t, g.root+"/git/objects/info/alternates", node.objects()+"\n", 0o644)
	if release {
		g.ok(g.releaseCheckout(repo.URL, repo.Head(fold)))
	} else {
		g.ok(g.checkoutOf(repo.URL, fold, repo.Head(fold), foldWT))
	}
	return g
}

// withA adds the worktree src/a at ticket/a's head, a commit only the mirror
// holds; with ownTip the store holds the head itself, and the mirror alone
// its parent. It answers the head.
func (g *goneMirror) withA(ownTip bool) string {
	g.t.Helper()
	sha := big(g.t, g.repo, "ticket/a", "blob2")
	g.node.sync(g.repo)
	if ownTip {
		sha = g.repo.Commit("ticket/a", "a", "2\n")
	}
	g.ok(g.checkoutOf(g.repo.URL, "ticket/a", sha, srcA))
	return sha
}

func (g *goneMirror) unmount() {
	g.t.Helper()
	g.node.writable(true)
	if err := os.Rename(g.node.dir, g.node.dir+".unmounted"); err != nil {
		g.t.Fatal(err)
	}
}

func (g *goneMirror) mount() {
	g.t.Helper()
	if err := os.Rename(g.node.dir+".unmounted", g.node.dir); err != nil {
		g.t.Fatal(err)
	}
	g.node.writable(false)
}

// nextFold checks the fold out at a new commit.
func (g *goneMirror) nextFold(content string) (string, int) {
	g.t.Helper()
	return g.checkoutOf(g.repo.URL, fold, g.repo.Commit(fold, "f", content), foldWT)
}

func (g *goneMirror) ok(out string, code int) string {
	g.t.Helper()
	if code != 0 {
		g.t.Fatalf("(%d):\n%s", code, out)
	}
	return out
}

// repaired fails unless the store is whole on its own and keeps nothing of
// the repair.
func (g *goneMirror) repaired(out string, code int) {
	g.t.Helper()
	g.unborrowed(out, code)
	g.git("/workspace/git", "fsck", "--connectivity-only")
}

// unborrowed is repaired but for fsck, which also reads the log of a HEAD
// whose old commit nobody has any more; no fetch does.
func (g *goneMirror) unborrowed(out string, code int) {
	g.t.Helper()
	g.ok(out, code)
	if strings.Contains(out, "unable to normalize") {
		g.t.Errorf("git's word on the kept line is in the log:\n%s", out)
	}
	g.settled()
	if _, err := os.Lstat(g.root + "/git/objects/info/alternates"); err == nil {
		g.t.Error("the store still names the mirror")
	}
	g.git("/workspace/git", "rev-list", "--objects", "--quiet", "--all")
	g.noToken()
}

// settled fails when a repair left something behind.
func (g *goneMirror) settled() {
	g.t.Helper()
	for _, p := range []string{"qits-lost", "qits-lost.new", "worktrees/a/HEAD.lock", aRef + ".lock"} {
		if _, err := os.Lstat(g.root + "/git/" + p); err == nil {
			g.t.Errorf("the store still holds %s", p)
		}
	}
}

func (g *goneMirror) head() string {
	g.t.Helper()
	b, err := os.ReadFile(g.root + "/git/worktrees/a/HEAD")
	if err != nil {
		g.t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

// aAt fails unless src/a's ref and HEAD are both at sha.
func (g *goneMirror) aAt(sha string) {
	g.t.Helper()
	if ref, head := g.git("/workspace/git", "rev-parse", "--verify", "--quiet", aRef), g.head(); ref != sha || head != sha {
		g.t.Fatalf("src/a has the ref %q and the HEAD %q, want %s", ref, head, sha)
	}
}

// without removes branch and its commits from the githost.
func (g *goneMirror) without(branch string) {
	g.t.Helper()
	g.git(g.repo.Bare(), "update-ref", "-d", "refs/heads/"+branch)
	g.git(g.repo.Bare(), "gc", "--quiet", "--prune=now")
}

// main moved past the fold before the mirror went: the release's checkout
// and the fold's both work, in every shell a step runs in.
func TestMirrorGoneWithMainAhead(t *testing.T) {
	t.Parallel()
	for _, shell := range shells {
		t.Run(shell+"/release", func(t *testing.T) {
			g := borrowed(t, true)
			g.shell = shell
			g.unmount()
			g.repaired(g.releaseCheckout(g.repo.URL, g.repo.Head(fold)))
			if got := g.git("/workspace/git", "rev-parse", "refs/qits/migration-check-main"); got != g.repo.Head("main") {
				t.Fatalf("main is at %s", got)
			}
		})
		t.Run(shell+"/fold", func(t *testing.T) {
			g := borrowed(t, true)
			g.shell = shell
			g.unmount()
			g.repaired(g.nextFold("2\n"))
		})
	}
}

// Another worktree's commit went with the mirror: its ref and HEAD are there
// again after the fold's checkout, and whole.
func TestMirrorGoneWithAnotherWorktreesCommit(t *testing.T) {
	t.Parallel()
	for _, shell := range shells {
		t.Run(shell, func(t *testing.T) {
			g := borrowed(t, false)
			g.shell = shell
			sha := g.withA(false)
			g.unmount()
			g.repaired(g.nextFold("2\n"))
			g.aAt(sha)
			g.git(srcA, "status", "--porcelain")
		})
	}
}

// The same where only the worktree's HEAD names the commit.
func TestMirrorGoneWithAnotherWorktreesHeadAlone(t *testing.T) {
	t.Parallel()
	g := borrowed(t, false)
	sha := g.withA(false)
	g.git("/workspace/git", "update-ref", "-d", aRef)
	g.unmount()
	g.repaired(g.nextFold("2\n"))
	if g.head() != sha {
		t.Fatalf("src/a's HEAD is %q", g.head())
	}
	g.repaired(g.checkoutOf(g.repo.URL, "ticket/a", sha, srcA))
	g.aAt(sha)
}

// The store holds a branch's head, and its parent went with the mirror. The
// store is whole after the next checkout, of any branch, and stays so.
func TestMirrorGoneWithAHeadsParent(t *testing.T) {
	t.Parallel()
	g := borrowed(t, false)
	sha := g.withA(true)
	g.unmount()
	g.repaired(g.nextFold("2\n"))
	g.aAt(sha)
	next := g.repo.Commit("ticket/a", "a", "3\n")
	g.repaired(g.checkoutOf(g.repo.URL, "ticket/a", next, srcA))
	g.aAt(next)
}

// The same where the branch then left the commit that is asked for: the
// commit is in the store, but it is fetched, as it is not whole.
func TestMirrorGoneWithTheParentOfACommitTheBranchLeft(t *testing.T) {
	t.Parallel()
	g := borrowed(t, false)
	sha := g.withA(true)
	g.unmount()
	g.git(g.repo.Bare(), "update-ref", "refs/heads/ticket/a", g.repo.Head("main"))
	g.repaired(g.checkoutOf(g.repo.URL, "ticket/a", sha, srcA))
	g.aAt(sha)
}

// A rerun at the same commit is no move, though the worktree's own HEAD was
// taken out meanwhile: what was built stays.
func TestMirrorGoneAtARerun(t *testing.T) {
	t.Parallel()
	g := borrowed(t, false)
	g.unmount()
	write(t, g.root+"/fold/target/built", "x\n", 0o644)
	out, code := g.checkoutOf(g.repo.URL, fold, g.repo.Head(fold), foldWT)
	g.repaired(out, code)
	if _, err := os.Stat(g.root + "/fold/target/built"); err != nil || strings.Contains(out, "moved from") {
		t.Fatalf("a rerun cleaned the worktree (%v):\n%s", err, out)
	}
}

// A commit made in the store is on no githost. It comes back once the commit
// it stands on does.
func TestMirrorGoneWithACommitOfTheStoresOwn(t *testing.T) {
	t.Parallel()
	g := borrowed(t, false)
	g.withA(false)
	g.git(srcA, "commit", "--quiet", "--allow-empty", "-m", "an automation commit")
	own := g.git(srcA, "rev-parse", "HEAD")
	g.git("/workspace/git", "update-ref", "refs/heads/rel/x-rr-1/auto", own)
	g.unmount()
	out, code := g.nextFold("2\n")
	g.repaired(out, code)
	if got := g.git("/workspace/git", "rev-parse", "--verify", "--quiet", "refs/heads/rel/x-rr-1/auto"); got != own || g.head() != own {
		t.Fatalf("the store's own commit %s: branch %q, HEAD %q", own, got, g.head())
	}
	if strings.Contains(out, "no longer has") {
		t.Fatalf("logged as lost:\n%s", out)
	}
}

// A githost that is away while the branch, or a commit that was taken out,
// is fetched fails the step. The next try repairs all of it.
func TestMirrorGoneAndAFetchThatFails(t *testing.T) {
	t.Parallel()
	for name, fail := range map[string]func(g *goneMirror) (string, int){
		"the branch": func(g *goneMirror) (string, int) {
			g.srv.Unavailable(100)
			defer g.srv.Unavailable(0)
			return g.checkoutOf(g.repo.URL, fold, g.repo.Head(fold), foldWT)
		},
		"a commit": func(g *goneMirror) (string, int) {
			return g.edited(`-- "$url" "$o"`, `-- https://127.0.0.1:1/git/qits/qits-x "$o"`)
		},
	} {
		for at, ownTip := range map[string]bool{"in the mirror": false, "with its parent in the mirror": true} {
			t.Run(name+"/"+at, func(t *testing.T) {
				g := borrowed(t, false)
				sha := g.withA(ownTip)
				g.unmount()
				out, code := fail(g)
				if code == 0 || !strings.Contains(out, "trying again") && name == "the branch" || strings.Contains(out, "no longer has") {
					t.Fatalf("(%d):\n%s", code, out)
				}
				if _, err := os.Stat(g.root + "/git/objects/info/alternates"); err != nil {
					t.Fatal("the line went before the store was whole: ", err)
				}
				if b, err := os.ReadFile(g.root + "/git/qits-lost"); err != nil ||
					!strings.Contains(string(b), sha+" "+aRef+"\n") || !strings.Contains(string(b), sha+" worktrees/a/HEAD\n") {
					t.Fatalf("qits-lost = %q (%v)", b, err)
				}
				g.repaired(g.nextFold("2\n"))
				g.aAt(sha)
			})
		}
	}
}

// edited runs the fold's checkout with one text of the step replaced.
func (g *goneMirror) edited(from, to string) (string, int) {
	g.t.Helper()
	g.edits[from] = to
	defer delete(g.edits, from)
	return g.checkoutOf(g.repo.URL, fold, g.repo.Head(fold), foldWT)
}

// A checkout killed anywhere in the repair loses nothing: the next one
// repairs the store without the mirror, or finds it all in the mirror.
func TestMirrorGoneAndAKilledCheckout(t *testing.T) {
	t.Parallel()
	kill := "kill -9 $$\n"
	for name, at := range map[string][2]string{
		"before the record":        {`  mv -f -- "$lost.new" "$lost" || exit 1`, kill},
		"with the record written":  {`  mv -f -- "$lost.new" "$lost" || exit 1`, `  mv -f -- "$lost.new" "$lost"; ` + kill},
		"with the refs taken out":  {`      *) qits_set "$r" "ref: refs/qits/lost" || exit 1 ;;`, `      *) ` + kill + ` ;;`},
		"in the middle of a write": {`      *) qits_set "$r" "ref: refs/qits/lost" || exit 1 ;;`, `      *) : > "$git_dir/$r.lock"; ` + kill + ` ;;`},
		"before the fetch":         {`# --- A shallow store (qits-5087). ---`, kill},
		"before the commits":       {`  : > "$QITS_STEP_TMP/missing"`, kill},
		"with a ref put back":      {`    qits_put_back "$o" "$r" || exit 1` + "\n  done < \"$lost\"\n  while", `    qits_put_back "$o" "$r"; ` + kill + "  done < \"$lost\"\n  while"},
		"before the record goes":   {`  rm -f -- "$lost" && rm`, kill + `  rm -f -- "$lost" && rm`},
		"before the line goes":     {`  rm -f -- "$lost" && rm`, `  rm -f -- "$lost"; ` + kill + `  rm`},
	} {
		for _, mounted := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "/gone", true: "/mounted again"}[mounted], func(t *testing.T) {
				t.Parallel()
				g := borrowed(t, false)
				sha := g.withA(false)
				g.unmount()
				if out, code := g.edited(at[0], at[1]); code != -1 {
					t.Fatalf("not killed (%d):\n%s", code, out)
				}
				if mounted {
					g.mount()
					g.ok(g.nextFold("2\n"))
					g.settled()
					g.git("/workspace/git", "fsck", "--connectivity-only")
				} else {
					g.repaired(g.nextFold("2\n"))
				}
				g.aAt(sha)
				g.ok(g.checkoutOf(g.repo.URL, "ticket/a", sha, srcA))
			})
		}
	}
}

// A commit the githost has no more is logged and left out. Its worktree is
// checked out later as one of an unknown commit, and keeps its packages.
func TestMirrorGoneWithACommitTheGithostHasNoMore(t *testing.T) {
	t.Parallel()
	g := borrowed(t, false)
	sha := g.withA(false)
	write(t, g.root+"/src/a/node_modules/p/index.js", "x\n", 0o644)
	g.unmount()
	g.without("ticket/a")
	out, code := g.nextFold("2\n")
	g.unborrowed(out, code)
	for _, name := range []string{aRef, "worktrees/a/HEAD"} {
		if !strings.Contains(out, "qits-release: the githost no longer has "+sha+" ("+name+")") {
			t.Errorf("%s is not logged:\n%s", name, out)
		}
	}
	if got := g.git("/workspace/git", "rev-parse", "--verify", "--quiet", aRef); got != "" || g.head() != "ref: refs/qits/lost" {
		t.Fatalf("src/a has the ref %q and the HEAD %q", got, g.head())
	}

	next := g.repo.Commit("ticket/b", "b", "1\n")
	out, code = g.checkoutOf(g.repo.URL, "ticket/b", next, srcA)
	g.unborrowed(out, code)
	g.aAt(next)
	if !strings.Contains(out, "moved from an unknown commit") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if _, err := os.Stat(g.root + "/src/a/node_modules/p/index.js"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(g.root + "/src/a/blob2"); err == nil {
		t.Fatal("a file of the lost commit is still there")
	}
}

// The record puts back no line that is not a commit and a name of the store,
// and nothing over what was written since.
func TestMirrorGoneRecordIsChecked(t *testing.T) {
	t.Parallel()
	g := borrowed(t, false)
	sha := g.withA(false)
	other := g.repo.Head("main")
	write(t, g.root+"/git/qits-lost", other+" "+aRef+"\n", 0o644)
	for _, line := range []string{
		other + " worktrees/a/HEAD",
		other + " refs/../planted",
		other + " worktrees/../HEAD",
		other + " worktrees/a/b/HEAD",
		other + " worktrees/none/HEAD",
		other + " config",
		"abc refs/qits/planted",
		other + "  refs/qits/two words",
	} {
		appendTo(t, g.root+"/git/qits-lost", line+"\n")
	}
	g.ok(g.nextFold("2\n"))
	g.settled()
	g.aAt(sha)
	for _, p := range []string{"planted", "refs/qits/planted", "refs/qits/two words", "refs/qits/two", "worktrees/none"} {
		if _, err := os.Lstat(g.root + "/git/" + p); err == nil {
			t.Errorf("%s was written", p)
		}
	}
	if got := g.git("/workspace/git", "symbolic-ref", "HEAD"); !strings.HasPrefix(got, "refs/heads/") {
		t.Errorf("the store's HEAD is %q", got)
	}
}

// An ordinary checkout, with the mirror or without one, walks no history.
func TestAnOrdinaryCheckoutWalksNoHistory(t *testing.T) {
	t.Parallel()
	g := borrowed(t, false)
	g.edits["rev-list --objects --quiet --stdin"] = "no-such-command"
	g.edits["qits_whole() {\n"] = "qits_whole() {\n  echo WALKED\n"
	if out := g.ok(g.nextFold("2\n")); strings.Contains(out, "WALKED") {
		t.Fatal(out)
	}
	g.unmount()
	if out, _ := g.nextFold("3\n"); !strings.Contains(out, "WALKED") {
		t.Fatalf("the edit shows nothing:\n%s", out)
	}
}

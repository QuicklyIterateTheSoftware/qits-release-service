package dsl

import (
	"crypto/rand"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// The node mirror's git base for a mirror server, as the runner sets it.
func nodeGitURL(m *gitserver.Server) string { return m.URL + "/git/" }

// checkoutVia runs the platform's checkout step with QITS_NODE_GIT_URL.
func (v *volume) checkoutVia(mirror, url, branch, sha, worktree string) (string, int) {
	v.t.Helper()
	step := platformFileStep(Checkout, "checkout", "checkout.sh", checkoutTimeout)
	return v.run(step, map[string]string{"QITS_CI_REPOSITORY_URL": url, "QITS_CI_BRANCH": branch, "QITS_CI_SHA": sha,
		"QITS_WORKTREE": worktree, "QITS_NODE_GIT_URL": mirror})
}

// bytesSince is what the server sent in its answers from request n on.
func bytesSince(s *gitserver.Server, n int) int {
	total := 0
	for _, r := range s.Served()[n:] {
		total += r.Bytes
	}
	return total
}

// noCredential fails when any request to the mirror carried a credential or
// the token.
func noCredential(t *testing.T, m *gitserver.Server) {
	t.Helper()
	for _, s := range m.Served() {
		if s.Credential || strings.Contains(s.Path, gitserver.Token) {
			t.Fatalf("a credential reached the mirror: %+v", s)
		}
	}
}

// big commits 1 MiB that does not compress, so a full download shows.
func big(t *testing.T, repo *gitserver.Repo, branch, path string) string {
	t.Helper()
	b := make([]byte, 1<<20)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return repo.Commit(branch, path, fmt.Sprintf("%x", b))
}

const fold = "rel/x-rr-1/fold"

// With a complete node mirror the githost sends only what the mirror lacks:
// its ref advertisement and nothing of the history. Without one, the same
// checkout downloads it all. The mirror sees no credential, the worktree is
// at the githost's commit, and the step says how much each side sent.
func TestCheckoutFetchesTheBulkFromTheNodeMirror(t *testing.T) {
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	big(t, repo, "main", "blob1")
	sha := repo.Commit(fold, "f", "1\n")
	mirror := gitserver.NewMirror(t)
	mirror.Mirror(t, repo, "qits", "qits-x")

	plain := newVolume(t, srv)
	n := len(srv.Served())
	start := time.Now()
	if out, code := plain.checkout(repo.URL, fold, sha, "/workspace/fold"); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	full, fullTime := bytesSince(srv, n), time.Since(start)

	v := newVolume(t, srv)
	n = len(srv.Served())
	start = time.Now()
	out, code := v.checkoutVia(nodeGitURL(mirror), repo.URL, fold, sha, "/workspace/fold")
	if code != 0 || !strings.Contains(out, "objects from the node mirror, then 0 from the git host") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	got := bytesSince(srv, n)
	t.Logf("githost sent %d bytes in %v without the mirror, %d bytes in %v with it", full, fullTime, got, time.Since(start))
	if full < 1<<20 || got > 20<<10 {
		t.Fatalf("the githost sent %d bytes with the mirror, %d without", got, full)
	}
	if v.git("/workspace/fold", "rev-parse", "HEAD") != sha {
		t.Fatal("not at the githost's commit")
	}
	noCredential(t, mirror)
	v.noToken()
	// The mirror's packs are in the store: the next move fetches only its own commit.
	n = len(srv.Served())
	next := repo.Commit(fold, "f", "2\n")
	if out, code := v.checkout(repo.URL, fold, next, "/workspace/fold"); code != 0 || bytesSince(srv, n) > 4<<10 {
		t.Fatalf("the next move (%d, %d bytes):\n%s", code, bytesSince(srv, n), out)
	}
	if _, err := os.Stat(v.tmp + "/1/qits-mirror"); err == nil {
		t.Fatal("the mirror's repository was left behind")
	}
}

// A mirror that lacks the newest commits still serves the rest; the githost
// sends the newest, and the worktree is at the githost's commit.
func TestCheckoutFromAStaleNodeMirror(t *testing.T) {
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	big(t, repo, "main", "blob1")
	repo.Commit(fold, "f", "1\n")
	mirror := gitserver.NewMirror(t)
	mirror.Mirror(t, repo, "qits", "qits-x")
	big(t, repo, fold, "blob2")
	sha := repo.Commit(fold, "f", "3\n")

	v := newVolume(t, srv)
	n := len(srv.Served())
	out, code := v.checkoutVia(nodeGitURL(mirror), repo.URL, fold, sha, "/workspace/fold")
	if code != 0 || !strings.Contains(out, "from the node mirror") || v.git("/workspace/fold", "rev-parse", "HEAD") != sha {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if got := bytesSince(srv, n); got < 1<<20 || got > 2<<20+200<<10 {
		t.Fatalf("the githost sent %d bytes; want about the one new MiB", got)
	}
	// A ticket branch the mirror does not know reads its default branch.
	ticket := repo.Commit("ticket/qits-9", "g", "1\n")
	out, code = v.checkoutVia(nodeGitURL(mirror), repo.URL, "ticket/qits-9", ticket, "/workspace/src/ticket-qits-9-1")
	if code != 0 || v.git("/workspace/src/ticket-qits-9-1", "rev-parse", "HEAD") != ticket {
		t.Fatalf("(%d):\n%s", code, out)
	}
	noCredential(t, mirror)
}

// A mirror that is down, stalls, lacks the repository or answers garbage
// costs only time: the checkout falls back to the githost and passes.
func TestCheckoutFallsBackWhenTheNodeMirrorFails(t *testing.T) {
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	sha := repo.Commit(fold, "f", "1\n")

	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	down := "http://" + closed.Addr().String() + "/git/"
	closed.Close()

	stall, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var held []net.Conn
	var mu sync.Mutex
	go func() {
		for {
			c, err := stall.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		stall.Close()
		mu.Lock()
		for _, c := range held {
			c.Close()
		}
		mu.Unlock()
	})

	empty := gitserver.NewMirror(t)
	junk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		_, _ = w.Write([]byte("0010not a packet\nPACKgarbage"))
	}))
	t.Cleanup(junk.Close)
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("a credential reached the mirror: %s", r.Header.Get("Authorization"))
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="mirror"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(auth.Close)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, repo.URL+"/info/refs?service=git-upload-pack", http.StatusFound)
	}))
	t.Cleanup(redirect.Close)

	cases := map[string]struct{ url, says string }{
		"down":              {down, "did not answer"},
		"stalls":            {"http://" + stall.Addr().String() + "/git/", "did not answer"},
		"lacks it":          {nodeGitURL(empty), "did not answer"},
		"answers garbage":   {junk.URL + "/git/", "did not answer"},
		"asks a credential": {auth.URL + "/git/", "did not answer"},
		"redirects":         {redirect.URL + "/git/", "did not answer"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			v := newVolume(t, srv)
			v.edits = map[string]string{"qits_mirror_seconds=120": "qits_mirror_seconds=4", "qits_mirror_stall=10": "qits_mirror_stall=2"}
			start := time.Now()
			out, code := v.checkoutVia(c.url, repo.URL, fold, sha, "/workspace/fold")
			if code != 0 || !strings.Contains(out, c.says) || !strings.Contains(out, "fetching from the git host alone") ||
				v.git("/workspace/fold", "rev-parse", "HEAD") != sha {
				t.Fatalf("(%d):\n%s", code, out)
			}
			if time.Since(start) > 20*time.Second {
				t.Fatalf("the mirror held the step %v", time.Since(start))
			}
			if strings.Contains(out, gitserver.Token) {
				t.Fatal("the token is in the output")
			}
			v.noToken()
		})
	}
}

// A mirror whose branch holds another history, or a commit that fails
// git's checks, cannot change what is checked out: the worktree is exactly
// the githost's commit with the githost's content.
func TestAWrongNodeMirrorCannotChangeTheCheckout(t *testing.T) {
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	sha := repo.Commit(fold, "f", "genuine\n")

	other := gitserver.NewMirror(t)
	forged := srv.Repo(t, "elsewhere", "forged")
	forged.Commit(fold, "f", "forged\n")
	other.Mirror(t, forged, "qits", "qits-x")

	corrupt := gitserver.NewMirror(t)
	dir := corrupt.Mirror(t, repo, "qits", "qits-x")
	tree := gitserver.Git(t, dir, "mktree")
	cmd := fmt.Sprintf("tree %s\nauthor t <t@t> 1 +99999999\ncommitter t <t@t> 1 +0000\n\nbad\n", tree)
	f := filepath.Join(t.TempDir(), "c")
	if err := os.WriteFile(f, []byte(cmd), 0o644); err != nil {
		t.Fatal(err)
	}
	bad := gitserver.Git(t, dir, "hash-object", "-t", "commit", "--literally", "-w", f)
	gitserver.Git(t, dir, "update-ref", "refs/heads/"+fold, bad)

	for name, m := range map[string]*gitserver.Server{"another history": other, "a corrupt commit": corrupt} {
		t.Run(name, func(t *testing.T) {
			v := newVolume(t, srv)
			out, code := v.checkoutVia(nodeGitURL(m), repo.URL, fold, sha, "/workspace/fold")
			if code != 0 || v.git("/workspace/fold", "rev-parse", "HEAD") != sha {
				t.Fatalf("(%d):\n%s", code, out)
			}
			if b, err := os.ReadFile(v.root + "/fold/f"); err != nil || string(b) != "genuine\n" {
				t.Fatalf("the worktree holds %q", b)
			}
			if v.git("/workspace/git", "rev-parse", "--verify", "--quiet", bad+"^{object}") != "" {
				t.Fatal("the corrupt commit reached the store")
			}
		})
	}
}

// A commit only the mirror offers — the githost's branch no longer leads to
// it, and the githost does not serve it — is never checked out.
func TestACommitOnlyTheNodeMirrorHasIsRefused(t *testing.T) {
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	repo.Commit("ticket/qits-1", "f", "1\n")
	// The mirror's ticket/qits-1 holds a commit the githost never had.
	forged := srv.Repo(t, "elsewhere", "forged")
	old := forged.Commit("ticket/qits-1", "f", "only on the mirror\n")
	mirror := gitserver.NewMirror(t)
	mirror.Mirror(t, forged, "qits", "qits-x")

	v := newVolume(t, srv)
	out, code := v.checkoutVia(nodeGitURL(mirror), repo.URL, "ticket/qits-1", old, "/workspace/src/t-1")
	if code == 0 || !strings.Contains(out, "not in the history the git host names") || !strings.Contains(out, "no longer has") {
		t.Fatalf("a commit only the mirror has was checked out (%d):\n%s", code, out)
	}
	if v.git("/workspace/git", "rev-parse", "--verify", "--quiet", old+"^{object}") != "" {
		t.Fatal("the mirror's commit reached the store")
	}
}

// QITS_NODE_GIT_URL is used only as the runner writes it: anything else is
// ignored, asks nothing of anyone, and the checkout passes from the githost.
func TestAMalformedNodeGitURLIsIgnored(t *testing.T) {
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	sha := repo.Commit(fold, "f", "1\n")
	mirror := gitserver.NewMirror(t)
	mirror.Mirror(t, repo, "qits", "qits-x")
	pwned := filepath.Join(t.TempDir(), "pwned")
	host := strings.TrimPrefix(mirror.URL, "http://")
	for _, bad := range []string{"https://" + host + "/git/", "http://localhost:1/git/", "http://" + host + "/git/x/",
		"http://" + host + "/evil/", "http://" + host + "/git/\nhttp://" + host + "/git/", "ext::sh -c touch% " + pwned,
		"file:///etc", "http://user@" + host + "/git/", "http://" + host + "/git/;touch " + pwned, "$(touch " + pwned + ")",
		"http://" + host, "--upload-pack=touch " + pwned} {
		v := newVolume(t, srv)
		out, code := v.checkoutVia(bad, repo.URL, fold, sha, "/workspace/fold")
		if code != 0 || !strings.Contains(out, "is no node mirror address") || v.git("/workspace/fold", "rev-parse", "HEAD") != sha {
			t.Fatalf("%q (%d):\n%s", bad, code, out)
		}
	}
	if len(mirror.Served()) != 0 {
		t.Fatalf("a malformed address reached the mirror: %+v", mirror.Served())
	}
	if _, err := os.Stat(pwned); err == nil {
		t.Fatal("a value ran what it carried")
	}
}

// The script takes no lock on the volume: qits-release orders the steps that
// write a request's store (internal/checkout). A lock path planted there, as
// a file, a link, a FIFO or a directory, is neither opened nor changed, and
// a checkout beside it neither waits nor fails.
func TestACheckoutOpensNoLockOnTheVolume(t *testing.T) {
	if script := platformScript("checkout.sh"); strings.Contains(script, "flock") || strings.Contains(script, ".store.") {
		t.Fatal("checkout.sh names a lock on the volume")
	}
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	sha := repo.Commit(fold, "f", "1\n")
	for name, plant := range map[string]func(path string) error{
		"file": func(p string) error { return os.WriteFile(p, []byte("held\n"), 0o644) },
		"link": func(p string) error { return os.Symlink("/nonexistent/qits-lock", p) },
		"fifo": func(p string) error { return syscall.Mkfifo(p, 0o644) },
		"dir":  func(p string) error { return os.Mkdir(p, 0o755) },
	} {
		t.Run(name, func(t *testing.T) {
			v := newVolume(t, srv)
			var planted []string
			for _, lock := range []string{"/.store.flock", "/.store.lock"} {
				if err := plant(v.root + lock); err != nil {
					t.Fatal(err)
				}
				planted = append(planted, v.root+lock)
			}
			before := map[string]os.FileInfo{}
			for _, p := range planted {
				fi, err := os.Lstat(p)
				if err != nil {
					t.Fatal(err)
				}
				before[p] = fi
			}
			start := time.Now()
			out, code := v.checkout(repo.URL, fold, sha, "/workspace/fold")
			if code != 0 || time.Since(start) > 10*time.Second {
				t.Fatalf("(%d, %v):\n%s", code, time.Since(start), out)
			}
			for _, p := range planted {
				fi, err := os.Lstat(p)
				if err != nil || fi.Mode() != before[p].Mode() || fi.Size() != before[p].Size() || !fi.ModTime().Equal(before[p].ModTime()) {
					t.Fatalf("%s was changed: %v", p, err)
				}
			}
			if _, err := os.Lstat("/nonexistent/qits-lock"); err == nil {
				t.Fatal("a lock link was followed")
			}
		})
	}
}

// A planted store must not hold the step or be written through: config
// and HEAD that are FIFOs or links are replaced, never opened for writing
// or read without bound, and the step stops once (exit 3) and passes next.
func TestAPlantedFIFOOrLinkInTheStoreIsReplacedNotOpened(t *testing.T) {
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	sha := repo.Commit(fold, "f", "1\n")
	v := newVolume(t, srv)
	if out, code := v.checkout(repo.URL, fold, sha, "/workspace/fold"); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	target := filepath.Join(t.TempDir(), "elsewhere")
	write(t, target, "untouched\n", 0o644)
	for _, p := range []string{"/git/config", "/git/HEAD"} {
		if err := os.Remove(v.root + p); err != nil {
			t.Fatal(err)
		}
	}
	if err := syscall.Mkfifo(v.root+"/git/config", 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, v.root+"/git/HEAD"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(v.root + "/fold/.git"); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(v.root+"/fold/.git", 0o644); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	out, code := v.checkout(repo.URL, fold, sha, "/workspace/fold")
	if code != 3 || time.Since(start) > 20*time.Second {
		t.Fatalf("(%d, %v):\n%s", code, time.Since(start), out)
	}
	if got, _ := os.ReadFile(target); string(got) != "untouched\n" {
		t.Fatalf("written through the link: %q", got)
	}
	for _, p := range []string{"/git/config", "/git/HEAD"} {
		if fi, err := os.Lstat(v.root + p); err != nil || !fi.Mode().IsRegular() {
			t.Fatalf("%s is not put back as a file: %v", p, err)
		}
	}
	if out, code := v.checkout(repo.URL, fold, sha, "/workspace/fold"); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
}

// A store file that starts as expected and carries more is changed: newlines
// a shell strips, or text past the 4 KiB the check reads, hide nothing.
func TestAStoreFileWithATailIsPutBack(t *testing.T) {
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	sha := repo.Commit(fold, "f", "1\n")
	v := newVolume(t, srv)
	if out, code := v.checkout(repo.URL, fold, sha, "/workspace/fold"); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	tail := strings.Repeat("\n", 5000) + "[core]\n\thooksPath = /workspace/fold/hooks\n"
	for _, p := range []string{"/git/config", "/git/HEAD", "/fold/.git", "/git/worktrees/fold/gitdir", "/git/worktrees/fold/commondir"} {
		want, err := os.ReadFile(v.root + p)
		if err != nil {
			t.Fatal(err)
		}
		write(t, v.root+p, string(want)+tail, 0o644)
		out, code := v.checkout(repo.URL, fold, sha, "/workspace/fold")
		if code != 3 {
			t.Fatalf("%s with a tail (%d):\n%s", p, code, out)
		}
		if got, _ := os.ReadFile(v.root + p); strings.Contains(string(got), "hooksPath") {
			t.Fatalf("%s kept its tail", p)
		}
		if out, code := v.checkout(repo.URL, fold, sha, "/workspace/fold"); code != 0 {
			t.Fatalf("after %s (%d):\n%s", p, code, out)
		}
		if got, _ := os.ReadFile(v.root + p); string(got) != string(want) {
			t.Fatalf("%s = %q, want %q", p, got, want)
		}
	}
}

// With the token in reach the script writes nothing to the store: run up to
// the end of stage 1, a fresh volume holds no store and a store's files are
// as they were, while the fetch and the mirror fetch ran.
func TestTheTokenStageWritesNothingToTheStore(t *testing.T) {
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	mirrors := gitserver.NewMirror(t)
	sha := repo.Commit(fold, "f", "1\n")
	mirrors.Mirror(t, repo, "qits", "qits-x")
	stop := map[string]string{"exec env -i PATH=": "exit 0; exec env -i PATH="}

	v := newVolume(t, srv)
	v.edits = stop
	if out, code := v.checkoutVia(nodeGitURL(mirrors), repo.URL, fold, sha, "/workspace/fold"); code != 0 ||
		!strings.Contains(out, "making the request's object store") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if _, err := os.Lstat(v.root + "/git"); err == nil {
		t.Fatal("stage 1 made the store")
	}

	v.edits = nil
	if out, code := v.checkout(repo.URL, fold, sha, "/workspace/fold"); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	before := treeHash(t, v.root+"/git")
	next := repo.Commit(fold, "f", "2\n")
	v.edits = stop
	if out, code := v.checkoutVia(nodeGitURL(mirrors), repo.URL, fold, next, "/workspace/fold"); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if treeHash(t, v.root+"/git") != before {
		t.Fatal("stage 1 wrote to the store")
	}
}

// git's own lock files, which a step beside a checkout makes while it runs
// git in its worktree (an automation's commit), are data: the checkout's
// check of the store leaves them and does not stop.
func TestTheStoreCheckLeavesGitsOwnLockFiles(t *testing.T) {
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	sha := repo.Commit(fold, "f", "1\n")
	v := newVolume(t, srv)
	for _, wt := range []string{"/workspace/fold", "/workspace/auto/version-bump-1"} {
		if out, code := v.checkout(repo.URL, fold, sha, wt); code != 0 {
			t.Fatalf("(%d):\n%s", code, out)
		}
	}
	locks := []string{"/git/worktrees/version-bump-1/index.lock", "/git/worktrees/version-bump-1/HEAD.lock",
		"/git/worktrees/version-bump-1/locked", "/git/packed-refs.lock"}
	for _, l := range locks {
		write(t, v.root+l, "", 0o644)
	}
	next := repo.Commit(fold, "f", "2\n")
	if out, code := v.checkout(repo.URL, fold, next, "/workspace/fold"); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	for _, l := range locks {
		if _, err := os.Stat(v.root + l); err != nil {
			t.Fatalf("%s went", l)
		}
	}
	// A lock name that is a link is not git's: it goes, and the step stops once.
	if err := os.Symlink("/etc/passwd", v.root+"/git/worktrees/version-bump-1/evil.lock"); err != nil {
		t.Fatal(err)
	}
	if out, code := v.checkout(repo.URL, fold, next, "/workspace/fold"); code != 3 {
		t.Fatalf("(%d):\n%s", code, out)
	}
}

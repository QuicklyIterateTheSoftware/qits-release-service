package automations

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

const testProject = "0b6c1f2e-4d3a-4b5c-8d9e-0f1a2b3c4d5e"

// history is a release fixture whose fold has ten more commits below it and
// whose volume holds no store, as one made anew. No pause of a fetch waits.
func history(t *testing.T) *releaseFixture {
	t.Helper()
	was := fetchPauses
	fetchPauses = []time.Duration{0, 0, 0}
	t.Cleanup(func() { fetchPauses = was })
	f := newReleaseFixture(t)
	for i := range 10 {
		f.fold = f.remote.Commit(foldBranch, "f", strconv.Itoa(i))
	}
	f.env["QITS_CI_SHA"] = f.fold
	if err := os.RemoveAll(f.store); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *releaseFixture) commits(dir, ref string) int {
	f.t.Helper()
	n, err := strconv.Atoi(gitserver.Git(f.t, dir, "rev-list", "--count", ref))
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *releaseFixture) isShallow() bool {
	return gitserver.Git(f.t, f.store, "rev-parse", "--is-shallow-repository") == "true"
}

// Into an empty store come the fold and its parent alone, and the githost
// takes the push from it: the release commit stands on the fold there, with
// the whole history. An earlier attempt's commit is replaced from the
// shallow store too, and a new fold comes as shallow. Also where a killed
// fetch left the store made, empty and locked.
func TestAnEmptyStoreGetsTheFoldAlone(t *testing.T) {
	f := history(t)
	gitserver.Git(t, "", "init", "--quiet", "--bare", "--template=", f.store)
	if err := os.WriteFile(filepath.Join(f.store, "shallow.lock"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if code := f.run(); code != 0 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	if got := f.commits(f.store, f.fold); got != 2 || !f.isShallow() {
		t.Fatalf("the store holds %d commits of the fold, want 2", got)
	}
	onTheFold := func() string {
		t.Helper()
		head := f.remote.Head(foldBranch)
		if gitserver.Git(t, f.remote.Bare(), "rev-parse", head+"^") != f.fold ||
			f.commits(f.remote.Bare(), head) != f.commits(f.remote.Bare(), f.fold)+1 {
			t.Fatalf("the githost's branch stands at %s", head)
		}
		if _, err := os.Stat(filepath.Join(f.remote.Bare(), "shallow")); err == nil {
			t.Fatal("the push made the githost's repository shallow")
		}
		gitserver.Git(t, f.remote.Bare(), "fsck", "--connectivity-only")
		return head
	}
	first := onTheFold()

	if code := f.run(); code != 0 || !strings.Contains(f.stdout.String(), "nothing is pushed") {
		t.Fatalf("a repeat: %d %s %s", code, f.stdout.String(), f.stderr.String())
	}
	f.env["QITS_VERSION"] = "2026.1209.130000"
	f.env[EnvReleaseEdits] = editsAt(t, f, "2026.1209.130000")
	if code := f.run(); code != 0 || onTheFold() == first {
		t.Fatalf("another version: %d %s", code, f.stderr.String())
	}

	// The fold is made anew, three commits on.
	for i := range 3 {
		f.fold = f.remote.Commit(foldBranch, "g", strconv.Itoa(i))
	}
	f.env["QITS_CI_SHA"] = f.fold
	if code := f.run(); code != 0 || f.commits(f.store, f.fold) != 2 {
		t.Fatalf("a new fold: %d %s", code, f.stderr.String())
	}
	onTheFold()
}

// A volume made anew where no run was yet, in a second version's worktree:
// the branch stands at an earlier attempt's commit, whose parent, the fold,
// is the last the store gets.
func TestAnEmptyStoreGetsTheFoldBelowAReleaseCommit(t *testing.T) {
	f := history(t)
	if code := f.run(); code != 0 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	if err := os.RemoveAll(f.store); err != nil {
		t.Fatal(err)
	}
	f.env["QITS_VERSION"] = "2026.1209.130000"
	f.env[EnvReleaseEdits] = editsAt(t, f, "2026.1209.130000")
	if code := f.run(); code != 0 || gitserver.Git(t, f.remote.Bare(), "rev-parse", foldBranch+"^") != f.fold {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	if got := f.commits(f.store, f.fold); got != 1 {
		t.Fatalf("the store holds %d commits of the fold, want the fold alone", got)
	}
}

// Where the node mirror is mounted, an empty store borrows it as the
// checkout does: it has the whole history, is not shallow, and the githost
// sends only what the mirror lacks.
func TestAnEmptyStoreBorrowsTheNodeMirror(t *testing.T) {
	f := history(t)
	dir := t.TempDir()
	was := nodeGitDir
	nodeGitDir = dir
	t.Cleanup(func() { nodeGitDir = was })
	f.env["QITS_CI_PROJECT_ID"], f.env["QITS_CI_REPO_NAME"] = testProject, "x"
	mirror := filepath.Join(dir, testProject, "x.git")
	gitserver.Git(t, "", "clone", "--quiet", "--mirror", "--", f.remote.Bare(), mirror)
	f.fold = f.remote.Commit(foldBranch, "f", "newer than the mirror")
	f.env["QITS_CI_SHA"] = f.fold
	before := tree(t, mirror)
	if code := f.run(); code != 0 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	if f.isShallow() || f.commits(f.store, f.fold) != f.commits(f.remote.Bare(), f.fold) {
		t.Fatal("the store lacks history")
	}
	if b, _ := os.ReadFile(filepath.Join(f.store, "objects", "info", "alternates")); string(b) != mirror+"/objects\n" {
		t.Fatalf("alternates: %q", b)
	}
	if err := os.Remove(filepath.Join(f.store, "objects", "info", "alternates")); err != nil {
		t.Fatal(err)
	}
	// Of its own: two commits (the new fold, the release's), and their two
	// trees and files.
	if out := gitserver.Git(t, f.store, "count-objects", "-v"); !strings.Contains(out, "count: 6\n") || !strings.Contains(out, "in-pack: 0\n") {
		t.Fatalf("the store holds more than the mirror lacks:\n%s", out)
	}
	if tree(t, mirror) != before {
		t.Fatal("the node mirror was written")
	}
	for _, bad := range [][2]string{{"../x", "x"}, {testProject, "../x"}, {testProject, "a..b"}, {testProject, "gone"}, {"", ""}} {
		env := map[string]string{"QITS_CI_PROJECT_ID": bad[0], "QITS_CI_REPO_NAME": bad[1]}
		if got := mirrorOf(func(k string) string { return env[k] }); got != "" {
			t.Fatalf("%v names the mirror %s", bad, got)
		}
	}
}

// A store with history is fetched into as before: it stays whole, and only
// the new commit comes.
func TestAFilledStoreStaysWhole(t *testing.T) {
	f := history(t)
	gitserver.Git(t, "", "clone", "--quiet", "--mirror", "--", f.remote.Bare(), f.store)
	gitserver.Git(t, f.store, "repack", "-a", "-d", "-q")
	f.fold = f.remote.Commit(foldBranch, "f", "new")
	f.env["QITS_CI_SHA"] = f.fold
	if code := f.run(); code != 0 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	if f.isShallow() || f.commits(f.store, f.fold) != f.commits(f.remote.Bare(), f.fold) {
		t.Fatal("the store was cut")
	}
	// The new fold's three objects and the release commit's three.
	if out := gitserver.Git(t, f.store, "count-objects", "-v"); !strings.Contains(out, "count: 6\n") {
		t.Fatalf("more came than the store lacked:\n%s", out)
	}
}

// front stands before the fixture's githost and answers the posts of its
// packs: after the first pass of them, cut are cut off within the pack, and
// every request gets status where it is not 0. It counts the requests.
type front struct {
	pass, cut, status, seen atomic.Int32
}

func (f *releaseFixture) behind() *front {
	f.t.Helper()
	target, err := url.Parse(f.env["QITS_CI_REPOSITORY_URL"])
	if err != nil {
		f.t.Fatal(err)
	}
	fr := &front{}
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: target.Scheme, Host: target.Host})
	// Every TLS server of httptest has one certificate.
	pool := x509.NewCertPool()
	ca, err := os.ReadFile(caFile)
	if err != nil || !pool.AppendCertsFromPEM(ca) {
		f.t.Fatal("no certificate ", err)
	}
	proxy.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}
	proxy.ErrorLog = log.New(io.Discard, "", 0)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fr.seen.Add(1)
		if s := fr.status.Load(); s != 0 {
			w.WriteHeader(int(s))
			return
		}
		out := &recorder{ResponseWriter: w}
		// The post that asks for the pack, not the one that lists the refs.
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if bytes.Contains(body, []byte("command=fetch")) && fr.pass.Add(-1) < 0 && fr.cut.Add(-1) >= 0 {
			out.limit = 300
		}
		proxy.ServeHTTP(out, r)
	}))
	f.t.Cleanup(srv.Close)
	f.env["QITS_CI_REPOSITORY_URL"] = srv.URL + target.Path
	return fr
}

// recorder passes at most limit bytes on, then cuts the connection.
type recorder struct {
	http.ResponseWriter
	limit, n int
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.limit > 0 && r.n+len(b) > r.limit {
		_, _ = r.ResponseWriter.Write(b[:r.limit-r.n])
		_ = http.NewResponseController(r.ResponseWriter).Flush()
		panic(http.ErrAbortHandler)
	}
	r.n += len(b)
	return r.ResponseWriter.Write(b)
}

// A fetch cut off in the middle of its pack runs again in the step and
// passes; one cut off every time ends as before, after the last try.
func TestAFetchCutOffIsTriedAgain(t *testing.T) {
	f := history(t)
	fr := f.behind()
	fr.cut.Store(1)
	if code := f.run(); code != 0 || strings.Count(f.stderr.String(), "trying again") != 1 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	if f.commits(f.store, f.fold) != 2 || gitserver.Git(t, f.remote.Bare(), "rev-parse", foldBranch+"^") != f.fold {
		t.Fatal("the release commit is not on the fold")
	}

	f = history(t)
	fr = f.behind()
	fr.cut.Store(100)
	if code := f.run(); code != ExitPushRefused || strings.Count(f.stderr.String(), "trying again") != 3 ||
		!strings.Contains(f.stderr.String(), "\nqits-release: the fold branch could not be fetched from the githost: git fetch: exit status 128: ") {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	fr.cut.Store(0)
	fr.status.Store(http.StatusServiceUnavailable)
	if code := f.run(); code != ExitPushRefused || strings.Count(f.stderr.String(), "trying again") != 3 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	// No try starts that the step's time does not hold.
	fetchPauses = []time.Duration{time.Hour}
	if code := f.run(); code != ExitPushRefused || strings.Contains(f.stderr.String(), "trying again") {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
}

// A refusal is no cut-off: one try.
func TestARefusedFetchIsNotTriedAgain(t *testing.T) {
	f := history(t)
	fr := f.behind()
	for _, status := range []int32{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		fr.status.Store(status)
		fr.seen.Store(0)
		if code := f.run(); code != ExitPushRefused || strings.Contains(f.stderr.String(), "trying again") || fr.seen.Load() > 2 {
			t.Fatalf("%d: %d after %d requests: %s", status, code, fr.seen.Load(), f.stderr.String())
		}
	}
	fr.status.Store(0)
	f.env["QITS_CI_BRANCH"] = "rel/x-rr-9/fold"
	if code := f.run(); code != ExitPushRefused || strings.Contains(f.stderr.String(), "trying again") {
		t.Fatalf("a missing branch: %d %s", code, f.stderr.String())
	}
}

func TestWhatIsACutOff(t *testing.T) {
	for says, want := range map[string]bool{
		"fatal: early EOF\nfatal: fetch-pack: invalid index-pack output":                                               true,
		"error: RPC failed; curl 56 Recv failure: Connection reset by peer":                                            true,
		"fatal: unable to access 'https://x/': The requested URL returned error: 503":                                  true,
		"fatal: unable to access 'https://x/': The requested URL returned error: 403":                                  false,
		"error: RPC failed; HTTP 403 curl 22 The requested URL returned error: 403\nfatal: early EOF":                  false,
		"fatal: couldn't find remote ref refs/heads/x":                                                                 false,
		"fatal: write error: No space left on device\nfatal: fetch-pack: invalid index-pack output":                    false,
		"fatal: Authentication failed for 'https://x/'":                                                                false,
		"fatal: remote error: upload-pack: not our ref 12\nfatal: the remote end hung up unexpectedly":                 false,
		"error: RPC failed; HTTP 429 curl 22 The requested URL returned error: 429\nfatal: expected 'acknowledgments'": true,
	} {
		if got := cutOff(&gitError{"git fetch: exit status 128", says}); got != want {
			t.Errorf("%q: %t", says, got)
		}
	}
	if cutOff(errors.New("early EOF")) {
		t.Error("another error is a cut-off")
	}
}

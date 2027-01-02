package automations

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	rel "qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/reports"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

const releaseVersion = "2026.1209.120000"

// releaseFixture is a githost whose fold holds an npm package, and a
// volume whose object store is hardlinked from a read-only node mirror.
type releaseFixture struct {
	t              *testing.T
	remote         *gitserver.Repo
	store, mirror  string
	fold           string
	content        map[string][]byte
	env            map[string]string
	stdout, stderr bytes.Buffer
}

func newReleaseFixture(t *testing.T) *releaseFixture {
	t.Helper()
	srv := gitserver.New(t)
	caFile = srv.CAFile
	t.Cleanup(func() { caFile = "" })
	f := &releaseFixture{t: t, remote: srv.Repo(t, "p", "x")}
	gitserver.Git(t, f.remote.Bare(), "config", "http.receivepack", "true")
	f.remote.Commit(foldBranch, "package.json", "{\n  \"name\": \"x\",\n  \"version\": \"0.0.0\"\n}\n")
	f.fold = f.remote.CommitMode(foldBranch, "run.sh", "#!/bin/sh\n", 0o755)
	// The node mirror holds the fold, read-only; the store is hardlinked from it.
	f.mirror = filepath.Join(t.TempDir(), "x.git")
	gitserver.Git(t, "", "clone", "--quiet", "--mirror", "--", f.remote.Bare(), f.mirror)
	volume := t.TempDir()
	f.store = filepath.Join(volume, "git")
	gitserver.Git(t, "", "clone", "--quiet", "--bare", "--local", "--", f.mirror, f.store)
	setWritable(t, f.mirror, false)
	t.Cleanup(func() { setWritable(t, f.mirror, true) })

	read := func(p string) ([]byte, error) { return fileAt(f.remote.Bare(), f.fold, p) }
	content, err := rel.Bump([]string{"package.json", "run.sh"}, read, releaseVersion)
	if err != nil {
		t.Fatal(err)
	}
	f.content = content
	edits, _ := json.Marshal(rel.Edits(content))
	f.env = map[string]string{
		"QITS_WORKTREE": filepath.Join(volume, "rel", releaseVersion+"-commit"), "QITS_CI_SHA": f.fold, "QITS_CI_BRANCH": foldBranch,
		"QITS_VERSION": releaseVersion, EnvReleaseRequest: "x-rr-1", EnvReleaseEdits: string(edits),
		"QITS_CI_REPOSITORY_URL": f.remote.URL, "QITS_TOKEN": gitserver.Token, "QITS_TOKEN_SUBJECT": "ci-run-1",
	}
	return f
}

func (f *releaseFixture) run() int {
	f.stdout.Reset()
	f.stderr.Reset()
	code := ReleaseCommitMain(func(k string) string { return f.env[k] }, &f.stdout, &f.stderr)
	if strings.Contains(f.stdout.String()+f.stderr.String(), gitserver.Token) {
		f.t.Fatal("the token is in the output")
	}
	return code
}

// The step makes the release commit in the store, onto the fold, with the
// plan's edits, the release author and message, and pushes it to the fold
// branch; the store keeps the branch at it, and the mirror is unchanged.
// A repeat finds this release's own commit and pushes nothing.
func TestTheReleaseCommitIsMadeInTheStore(t *testing.T) {
	f := newReleaseFixture(t)
	before := tree(t, f.mirror)
	if code := f.run(); code != 0 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	commit := f.remote.Head(foldBranch)
	if commit == f.fold || gitserver.Git(t, f.remote.Bare(), "rev-parse", commit+"^") != f.fold {
		t.Fatalf("the fold branch stands at %s", commit)
	}
	if got := gitserver.Git(t, f.remote.Bare(), "log", "-1", "--format=%an <%ae>|%cn <%ce>|%s", commit); got !=
		"qits-release <qits-release@qits.internal>|qits-release <qits-release@qits.internal>|"+rel.Message(releaseVersion, "x-rr-1") {
		t.Fatalf("the commit: %s", got)
	}
	if got := gitserver.Git(t, f.remote.Bare(), "diff-tree", "-r", "--name-only", "--no-commit-id", f.fold, commit); got != "package.json" {
		t.Fatalf("it changes %q", got)
	}
	if got := gitserver.Git(t, f.remote.Bare(), "show", commit+":package.json"); got+"\n" != string(f.content["package.json"]) {
		t.Fatalf("package.json = %q", got)
	}
	if got := gitserver.Git(t, f.remote.Bare(), "ls-tree", commit, "run.sh"); !strings.HasPrefix(got, "100755 ") {
		t.Fatalf("the mode went: %s", got)
	}
	if got := gitserver.Git(t, f.store, "rev-parse", "refs/heads/"+foldBranch); got != commit {
		t.Fatalf("the store's branch is at %s", got)
	}
	if tree(t, f.mirror) != before {
		t.Fatal("the node mirror was written")
	}

	if code := f.run(); code != 0 || !strings.Contains(f.stdout.String(), "nothing is pushed") || f.remote.Head(foldBranch) != commit {
		t.Fatalf("a repeat: %d %s %s", code, f.stdout.String(), f.stderr.String())
	}
}

// An earlier attempt's release commit (another version) is replaced: the
// push's lease names the commit the branch stood at.
func TestAnEarlierAttemptsReleaseCommitIsReplaced(t *testing.T) {
	f := newReleaseFixture(t)
	f.env["QITS_VERSION"] = "2026.1209.110000"
	f.env[EnvReleaseEdits] = editsAt(t, f, "2026.1209.110000")
	if code := f.run(); code != 0 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	earlier := f.remote.Head(foldBranch)
	f.env["QITS_VERSION"] = releaseVersion
	f.env[EnvReleaseEdits] = editsAt(t, f, releaseVersion)
	if code := f.run(); code != 0 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	now := f.remote.Head(foldBranch)
	if now == earlier || gitserver.Git(t, f.remote.Bare(), "rev-parse", now+"^") != f.fold {
		t.Fatalf("the branch stands at %s", now)
	}
}

// fileAt is a file of a commit, byte for byte.
func fileAt(dir, commit, path string) ([]byte, error) {
	return exec.Command("git", "-C", dir, "cat-file", "blob", commit+":"+path).Output()
}

func editsAt(t *testing.T, f *releaseFixture, version string) string {
	t.Helper()
	read := func(p string) ([]byte, error) { return fileAt(f.remote.Bare(), f.fold, p) }
	content, err := rel.Bump([]string{"package.json", "run.sh"}, read, version)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(rel.Edits(content))
	return string(b)
}

// What the step refuses: a branch moved past the fold, edits the fold does
// not make, a githost that takes no push, and an environment it was not
// meant to get. None of them pushes.
func TestWhatTheReleaseCommitRefuses(t *testing.T) {
	f := newReleaseFixture(t)
	f.env[EnvReleaseEdits] = `[{"path":"package.json","bytes":1,"sha256":"00"}]`
	if code := f.run(); code != 1 || !strings.Contains(f.stderr.String(), "differ from the plan") {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	f.env[EnvReleaseEdits] = `[{"path":"run.sh","bytes":1,"sha256":"00"}]`
	if code := f.run(); code != 1 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	f.env[EnvReleaseEdits] = editsAt(t, f, releaseVersion)
	f.env["QITS_CI_SHA"] = strings.Repeat("ab", 20)
	if code := f.run(); code != ExitSuperseded || !strings.Contains(f.stderr.String(), "superseded") {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	f.env["QITS_CI_SHA"] = f.fold
	gitserver.Git(t, f.remote.Bare(), "config", "http.receivepack", "false")
	if code := f.run(); code != ExitPushRefused || !strings.Contains(f.stderr.String(), "did not take the push") {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	if f.remote.Head(foldBranch) != f.fold {
		t.Fatal("a refused run pushed")
	}
	f.env["QITS_CI_REPOSITORY_URL"] = f.remote.URL + "-gone"
	if code := f.run(); code != ExitPushRefused || !strings.Contains(f.stderr.String(), "could not be fetched") {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	f.env["QITS_CI_REPOSITORY_URL"] = f.remote.URL

	good := f.env
	for name, c := range map[string][2]string{
		"worktree":  {"QITS_WORKTREE", "/workspace/auto/x"},
		"sha":       {"QITS_CI_SHA", "HEAD"},
		"branch":    {"QITS_CI_BRANCH", "main"},
		"request":   {EnvReleaseRequest, "x"},
		"edits":     {EnvReleaseEdits, "[]"},
		"bad edits": {EnvReleaseEdits, "{"},
		"version":   {"QITS_VERSION", "1.0.0"},
		"url":       {"QITS_CI_REPOSITORY_URL", "http://x/y"},
		"no token":  {"QITS_TOKEN", ""},
	} {
		f.env = map[string]string{}
		for k, v := range good {
			f.env[k] = v
		}
		f.env[c[0]] = c[1]
		if code := f.run(); code != 2 {
			t.Fatalf("%s: %d %s", name, code, f.stderr.String())
		}
	}
	f.env = good
}

// A store that lacks the fold (it was never fetched) refuses the commit,
// and the fold's manifests failing to stamp refuse it too.
func TestBuildReleaseRefusals(t *testing.T) {
	f := newReleaseFixture(t)
	r := &repo{dir: f.store, timeout: time.Minute}
	if _, err := buildRelease(r, strings.Repeat("ab", 20), releaseVersion, "m", nil, "", ""); err == nil || !strings.Contains(err.Error(), "lacks the fold") {
		t.Fatalf("%v", err)
	}
	gitserver.Git(t, f.store, "fetch", "--quiet", f.remote.Bare(), "+refs/heads/"+foldBranch+":refs/qits/x")
	if _, err := buildRelease(r, f.fold, "x", "m", nil, "", ""); err == nil {
		t.Fatal("a bad version was stamped")
	}
	if _, _, err := commitOf(r, strings.Repeat("ab", 20)); err == nil {
		t.Fatal("a missing commit was read")
	}
	if short12("abc") != "abc" {
		t.Fatal("short12")
	}
}

// A volume with no object store yet gets one: the step still commits.
func TestTheReleaseCommitMakesAMissingStore(t *testing.T) {
	f := newReleaseFixture(t)
	if err := os.RemoveAll(f.store); err != nil {
		t.Fatal(err)
	}
	if code := f.run(); code != 0 || f.remote.Head(foldBranch) == f.fold {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
}

// ReleaseCommitMain fetches generated docs/release-notes/<version>/* files
// over nonce-authenticated HTTP (with gzip and transient retry), validates
// paths and digests, and creates new 100644 blobs — including for repositories
// with zero manifest edits (qits-6230).
func TestReleaseCommitFetchesGeneratedReleaseNotesFiles(t *testing.T) {
	prevPause := releaseFilesRetryPause
	releaseFilesRetryPause = time.Millisecond
	t.Cleanup(func() { releaseFilesRetryPause = prevPause })

	nonce := strings.Repeat("ab", 16)
	prefix := rel.ReleaseNotesPrefix(releaseVersion)
	genFiles := map[string]string{
		prefix + "CHANGELOG.md": "# x " + releaseVersion + "\n\n_Initial release._\n\nassociated tickets:\n",
		prefix + "meta.json":    "{\n  \"schemaVersion\": 1\n}\n",
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(reports.NonceHeader) != nonce {
			http.Error(w, `{"message":"bad nonce"}`, http.StatusForbidden)
			return
		}
		if calls.Add(1) == 1 {
			http.Error(w, `{"message":"transient"}`, http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		gz := gzip.NewWriter(w)
		_ = json.NewEncoder(gz).Encode(map[string]any{"version": releaseVersion, "files": genFiles})
		_ = gz.Close()
	}))
	t.Cleanup(srv.Close)

	// 1. Repository with manifest edit + generated release notes.
	f := newReleaseFixture(t)
	merged := map[string][]byte{"package.json": f.content["package.json"]}
	for k, v := range genFiles {
		merged[k] = []byte(v)
	}
	edits, _ := json.Marshal(rel.Edits(merged))
	f.env[EnvReleaseEdits] = string(edits)
	f.env[EnvReleaseFilesURL] = srv.URL
	f.env[tool.EnvNonce] = nonce
	if code := f.run(); code != 0 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	commit := f.remote.Head(foldBranch)
	for path, want := range genFiles {
		got, err := fileAt(f.remote.Bare(), commit, path)
		if err != nil || string(got) != want {
			t.Fatalf("%s: got %q (%v), want %q", path, got, err, want)
		}
		if mode := gitserver.Git(t, f.remote.Bare(), "ls-tree", commit, path); !strings.HasPrefix(mode, "100644 ") {
			t.Fatalf("%s mode: %s", path, mode)
		}
	}

	// 2. Repository with ZERO manifest edits (only generated release notes).
	g := gitserver.New(t)
	caFile = g.CAFile
	zeroRepo := g.Repo(t, "p", "z")
	gitserver.Git(t, zeroRepo.Bare(), "config", "http.receivepack", "true")
	zeroFold := zeroRepo.Commit(foldBranch, "go.mod", "module qits.example.test/z\n")
	vol := t.TempDir()
	zeroEdits, _ := json.Marshal(rel.Edits(map[string][]byte{
		prefix + "CHANGELOG.md": []byte(genFiles[prefix+"CHANGELOG.md"]),
		prefix + "meta.json":    []byte(genFiles[prefix+"meta.json"]),
	}))
	env := map[string]string{
		"QITS_WORKTREE":          filepath.Join(vol, "rel", releaseVersion+"-commit"),
		"QITS_CI_SHA":            zeroFold,
		"QITS_CI_BRANCH":         foldBranch,
		"QITS_VERSION":           releaseVersion,
		EnvReleaseRequest:        "z-rr-1",
		EnvReleaseEdits:          string(zeroEdits),
		EnvReleaseFilesURL:       srv.URL,
		tool.EnvNonce:            nonce,
		"QITS_CI_REPOSITORY_URL": zeroRepo.URL,
		"QITS_TOKEN":             gitserver.Token,
		"QITS_TOKEN_SUBJECT":     "ci-run-1",
	}
	var out, errBuf bytes.Buffer
	if code := ReleaseCommitMain(func(k string) string { return env[k] }, &out, &errBuf); code != 0 {
		t.Fatalf("zero-edit commit: %d %s", code, errBuf.String())
	}
	zCommit := zeroRepo.Head(foldBranch)
	if zCommit == zeroFold || gitserver.Git(t, zeroRepo.Bare(), "rev-parse", zCommit+"^") != zeroFold {
		t.Fatalf("zero-edit commit head=%s fold=%s", zCommit, zeroFold)
	}
	if changed := gitserver.Git(t, zeroRepo.Bare(), "diff-tree", "-r", "--name-only", "--no-commit-id", zeroFold, zCommit); !strings.Contains(changed, prefix+"CHANGELOG.md") || !strings.Contains(changed, prefix+"meta.json") {
		t.Fatalf("zero-edit changed=%q", changed)
	}

	// 3. Refuses path traversal or collision in fetched files.
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version": releaseVersion,
			"files":   map[string]string{"docs/release-notes/" + releaseVersion + "/../evil.txt": "bad"},
		})
	}))
	t.Cleanup(badSrv.Close)
	f2 := newReleaseFixture(t)
	f2.env[EnvReleaseEdits] = string(edits)
	f2.env[EnvReleaseFilesURL] = badSrv.URL
	f2.env[tool.EnvNonce] = nonce
	if code := f2.run(); code != 1 || !strings.Contains(f2.stderr.String(), "is not under") {
		t.Fatalf("traversal: %d %s", code, f2.stderr.String())
	}
}

package gitserver_test

import (
	"os/exec"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// The server serves its repositories over HTTPS to a client with the
// token, and refuses one without it; every request is counted.
func TestTheServerServesWithTheTokenOnly(t *testing.T) {
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	main := repo.Head("main")
	b := repo.Commit("ticket/qits-1", "a/f", "1\n")
	again := repo.Commit("ticket/qits-1", "a/f", "2\n")
	repo.Tag("v1")
	if repo.Head("ticket/qits-1") != again || b == again || repo.Head("main") != main || repo.Bare() == "" {
		t.Fatalf("main %s, branch %s", repo.Head("main"), repo.Head("ticket/qits-1"))
	}
	if repo.Commit("main", "g", "1\n") == main {
		t.Fatal("a commit on main did not move it")
	}
	x := repo.CommitMode("main", "run.sh", "#!/bin/sh\n", 0o755)
	if got := gitserver.Git(t, repo.Bare(), "ls-tree", x, "run.sh"); !strings.HasPrefix(got, "100755 ") {
		t.Fatalf("an executable committed as %q", got)
	}
	ls := func(url string) (string, error) {
		cmd := exec.Command("git", "-c", "http.sslCAInfo="+srv.CAFile, "ls-remote", url)
		cmd.Env = gitserver.Env(t)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := ls(repo.URL); err == nil || !strings.Contains(out, "Authentication failed") && !strings.Contains(out, "could not read Username") {
		t.Fatalf("without the token: %v\n%s", err, out)
	}
	authed := strings.Replace(repo.URL, "https://", "https://x:"+gitserver.Token+"@", 1)
	out, err := ls(authed)
	if err != nil || !strings.Contains(out, again+"\trefs/heads/ticket/qits-1") || !strings.Contains(out, "refs/tags/v1") {
		t.Fatalf("with the token: %v\n%s", err, out)
	}
	var refused, served bool
	for _, s := range srv.Served() {
		refused = refused || !s.Authorized
		served = served || s.Authorized && s.Bytes > 0
	}
	if !refused || !served {
		t.Fatalf("%+v", srv.Served())
	}
	if gitserver.Git(t, repo.Bare(), "rev-parse", "--verify", "--quiet", "refs/heads/none") != "" {
		t.Fatal("a branch that is not there")
	}
}

// recorder keeps the first failure instead of ending the test.
type recorder struct {
	testing.TB
	failed string
}

func (r *recorder) Helper() {}

func (r *recorder) Fatal(args ...any) {
	if r.failed == "" {
		r.failed = toString(args)
	}
}

func (r *recorder) Fatalf(format string, args ...any) { r.Fatal(format) }

func toString(args []any) string {
	var b strings.Builder
	for _, a := range args {
		if s, ok := a.(string); ok {
			b.WriteString(s)
		} else if e, ok := a.(error); ok {
			b.WriteString(e.Error())
		}
	}
	return b.String()
}

// A git call that fails, and a file that cannot be written, fail the test
// that asked.
func TestFailuresFailTheTest(t *testing.T) {
	rec := &recorder{TB: t}
	gitserver.Git(rec, t.TempDir(), "no-such-command")
	if !strings.Contains(rec.failed, "git %s") {
		t.Fatalf("a failed git call: %q", rec.failed)
	}
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	rec = &recorder{TB: t}
	gitserver.SetT(repo, rec)
	repo.Commit("main", "README.md/x", "1")
	if rec.failed == "" {
		t.Fatal("a file under a file was written")
	}
}

// A mirror serves its copies over plain HTTP to anyone, refuses a push, and
// records whether a request carried a credential.
func TestTheMirrorServesWithoutACredentialAndTakesNoPush(t *testing.T) {
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	sha := repo.Commit("rel/x/fold", "f", "1\n")
	m := gitserver.NewMirror(t)
	if m.CAFile != "" || !strings.HasPrefix(m.URL, "http://") {
		t.Fatalf("%+v", m)
	}
	dir := m.Mirror(t, repo, "qits", "qits-x")
	m.Mirror(t, repo, "qits", "qits-x")
	if gitserver.Git(t, dir, "rev-parse", "refs/heads/rel/x/fold") != sha {
		t.Fatal("the mirror lacks the branch")
	}
	git := func(args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Env = gitserver.Env(t)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	out, err := git("ls-remote", m.URL+"/git/qits/qits-x")
	if err != nil || !strings.Contains(out, sha+"\trefs/heads/rel/x/fold") {
		t.Fatalf("%v\n%s", err, out)
	}
	work := t.TempDir()
	gitserver.Git(t, work, "init", "-q", "-b", "main", ".")
	gitserver.Git(t, work, "commit", "-q", "--allow-empty", "-m", "x")
	if out, err := git("-C", work, "push", m.URL+"/git/qits/qits-x", "HEAD:refs/heads/evil"); err == nil {
		t.Fatalf("a push was taken:\n%s", out)
	}
	if _, err := git("-c", "http.extraHeader=Authorization: Basic eDp5", "ls-remote", m.URL+"/git/qits/qits-x"); err != nil {
		t.Fatal(err)
	}
	var credential bool
	for _, s := range m.Served() {
		credential = credential || s.Credential
	}
	if !credential {
		t.Fatal("a credential went unrecorded")
	}
}

// A bound token reaches its own repository and no other; a gitlink commit
// pins a path to a commit.
func TestABoundTokenAndAGitlink(t *testing.T) {
	srv := gitserver.New(t)
	own := srv.Repo(t, "qits", "own")
	other := srv.Repo(t, "qits", "other")
	srv.Bind("bound", "qits", "own")
	ls := func(url string) error {
		cmd := exec.Command("git", "-c", "http.sslCAInfo="+srv.CAFile, "ls-remote", strings.Replace(url, "https://", "https://x:bound@", 1))
		cmd.Env = gitserver.Env(t)
		return cmd.Run()
	}
	if ls(own.URL) != nil || ls(other.URL) == nil {
		t.Fatal("the bound token reached the wrong repository")
	}
	pin := other.Head("main")
	own.Commit("ticket/a", "f", "1\n")
	for _, branch := range []string{"ticket/a", "ticket/b"} {
		sha := own.Gitlink(branch, "sub", pin)
		if got := gitserver.Git(t, own.Bare(), "ls-tree", sha, "sub"); !strings.HasPrefix(got, "160000 commit "+pin) {
			t.Fatalf("%s: %q", branch, got)
		}
	}
}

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

package automations

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

const autoRef = "refs/heads/rel/x-rr-1/auto/entity-diagram"

// pushFixture is a committed run and a githost that takes pushes.
func pushFixture(t *testing.T) (*fixture, *gitserver.Repo, string) {
	t.Helper()
	srv := gitserver.New(t)
	caFile = srv.CAFile
	t.Cleanup(func() { caFile = "" })
	remote := srv.Repo(t, "p", "x")
	gitserver.Git(t, remote.Bare(), "config", "http.receivepack", "true")
	f := newFixture(t, "entity-diagram", []string{"docs/database/**"}, "docs/database/a.md", "old\n")
	f.write(f.wt, "docs/database/a.md", "new\n")
	if code := f.commit(); code != 0 {
		t.Fatal(f.stderr.String())
	}
	commit := *f.summary().Commit
	f.env[EnvCommit] = commit
	f.env[EnvRef] = autoRef
	f.env["QITS_CI_REPOSITORY_URL"] = remote.URL
	f.env["QITS_TOKEN"] = gitserver.Token
	f.env["QITS_TOKEN_SUBJECT"] = "ci-run-1"
	return f, remote, commit
}

func (f *fixture) push() int {
	f.stdout.Reset()
	f.stderr.Reset()
	return PushMain(f.getenv, &f.stdout, &f.stderr)
}

// The commit the commit step made is pushed to the kind's own branch, and
// only there.
func TestThePushReachesTheKindsBranch(t *testing.T) {
	f, remote, commit := pushFixture(t)
	if code := f.push(); code != 0 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	if remote.Head("rel/x-rr-1/auto/entity-diagram") != commit {
		t.Fatal("not pushed")
	}
	if remote.Head("main") == commit {
		t.Fatal("main moved")
	}
	if !strings.Contains(f.stdout.String(), "pushed "+commit+" to rel/x-rr-1/auto/entity-diagram") {
		t.Fatal(f.stdout.String())
	}
	// Again: the same commit, nothing new.
	if code := f.push(); code != 0 {
		t.Fatal(f.stderr.String())
	}
}

// A githost that refuses the push answers exit 4, and the token appears in
// no output.
func TestARefusedPush(t *testing.T) {
	f, _, _ := pushFixture(t)
	f.env["QITS_TOKEN"] = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ3cm9uZyJ9.c2lnbmF0dXJl"
	if code := f.push(); code != ExitPushRefused || !strings.Contains(f.stderr.String(), "the githost did not take the push") {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	if strings.Contains(f.stderr.String()+f.stdout.String(), f.env["QITS_TOKEN"]) {
		t.Fatal("the token leaked")
	}
}

// Only a commit as the commit step makes it is pushed: anything else in the
// store, written by the run, is refused before the push.
func TestThePushChecksTheCommitAgain(t *testing.T) {
	f, remote, commit := pushFixture(t)
	store := filepath.Join(f.volume, "git")
	tree := f.store("rev-parse", commit+"^{tree}")
	forge := func(env []string, msg string, parents ...string) string {
		args := []string{"--git-dir=" + store, "commit-tree", tree}
		for _, p := range parents {
			args = append(args, "-p", p)
		}
		args = append(args, "-m", msg)
		return gitWith(t, env, args...)
	}
	java := []string{"GIT_AUTHOR_NAME=" + AuthorName, "GIT_AUTHOR_EMAIL=" + AuthorEmail, "GIT_COMMITTER_NAME=" + AuthorName, "GIT_COMMITTER_EMAIL=" + AuthorEmail}
	for _, c := range []struct {
		name, commit, want string
	}{
		{"a stranger's author", forge(nil, "chore(qits-12): update entity diagram", f.base), "its author is not qits maintenance"},
		{"two parents", forge(java, "chore(qits-12): update entity diagram", f.base, f.store("rev-parse", f.base+"^")), "not the fold"},
		{"no parent", forge(java, "chore(qits-12): update entity diagram"), "not the fold"},
		{"a subject of its own", forge(java, "feat: hello", f.base), "is not one the commit step writes"},
		{"a bump subject for a chore kind", forge(java, "bump(qits-12): 1 dependencies", f.base), "is not one the commit step writes"},
		{"an unknown commit", strings.Repeat("f", 40), "lacks the commit"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f.env[EnvCommit] = c.commit
			if code := f.push(); code != 1 || !strings.Contains(f.stderr.String(), c.want) {
				t.Fatalf("%d %s", code, f.stderr.String())
			}
		})
	}
	// The same tree as the fold: nothing changed.
	baseTree := f.store("rev-parse", f.base+"^{tree}")
	empty := gitWith(t, java, "--git-dir="+store, "commit-tree", baseTree, "-p", f.base, "-m", "chore(qits-12): update entity diagram")
	f.env[EnvCommit] = empty
	if code := f.push(); code != 1 || !strings.Contains(f.stderr.String(), "it changes nothing") {
		t.Fatal(f.stderr.String())
	}
	// A path outside the allowlist, committed by the run itself.
	f.write(f.work, "src/Main.java", "x")
	gitserver.Git(t, f.work, "add", "-A")
	gitserver.Git(t, f.work, "commit", "--quiet", "-m", "x")
	evil := gitserver.Git(t, f.work, "rev-parse", "HEAD^{tree}")
	gitserver.Git(t, "", "--git-dir="+store, "fetch", "--quiet", f.work, "main")
	f.env[EnvCommit] = gitWith(t, java, "--git-dir="+store, "commit-tree", evil, "-p", f.base, "-m", "chore(qits-12): update entity diagram")
	if code := f.push(); code != 1 || !strings.Contains(f.stderr.String(), "the run changed src/Main.java") {
		t.Fatal(f.stderr.String())
	}
	// An extra header (a signature, an encoding).
	raw := f.store("cat-file", "commit", commit)
	raw = strings.Replace(raw, "\n\n", "\nencoding ISO-8859-1\n\n", 1)
	f.env[EnvCommit] = gitWithInput(t, raw+"\n", "--git-dir="+store, "hash-object", "-t", "commit", "-w", "--stdin")
	if code := f.push(); code != 1 || !strings.Contains(f.stderr.String(), `"encoding" header`) {
		t.Fatal(f.stderr.String())
	}
	if remote.Head("main") == commit {
		t.Fatal("main moved")
	}
}

func gitWith(t *testing.T, env []string, args ...string) string {
	t.Helper()
	return run(t, env, nil, args...)
}

func gitWithInput(t *testing.T, in string, args ...string) string {
	t.Helper()
	return run(t, nil, []byte(in), args...)
}

func run(t *testing.T, env []string, in []byte, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Env = append(gitserver.Env(t), env...)
	cmd.Stdin = bytes.NewReader(in)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// The environment of the push is checked before anything runs.
func TestThePushEnvironment(t *testing.T) {
	f, _, _ := pushFixture(t)
	for _, c := range []struct {
		key, value, want string
		code             int
	}{
		{"QITS_WORKTREE", "/workspace/fold", "QITS_WORKTREE is no automation worktree", 2},
		{EnvCommit, "HEAD", "is no commit", 2},
		{EnvRef, "refs/heads/main", "is no rel/<request>/auto/<kind> branch", 2},
		{EnvRef, "refs/heads/rel/x-rr-1/auto/cli-tapes", "is not the branch of entity-diagram", 2},
		{EnvKind, "", "is not an automation kind", 2},
		{"QITS_CI_REPOSITORY_URL", "http://githost/x", "no https address", 2},
		{"QITS_CI_REPOSITORY_URL", "https://u:p@githost/x", "no https address", 2},
		{"QITS_TOKEN", "", "given no token", 2},
		{"QITS_TOKEN", "a\nb", "a header cannot carry", 2},
		{"QITS_TOKEN_SUBJECT", "a:b", "a header cannot carry", 2},
	} {
		was := f.env[c.key]
		f.env[c.key] = c.value
		if code := f.push(); code != c.code || !strings.Contains(f.stderr.String(), c.want) {
			t.Fatalf("%s=%q: %d %s", c.key, c.value, code, f.stderr.String())
		}
		f.env[c.key] = was
	}
	f.env["QITS_TOKEN_SUBJECT"] = ""
	if _, header, err := remoteOf(f.getenv); err != nil || !strings.HasPrefix(header, "Authorization: Basic ") {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	if code := f.push(); code != 1 {
		t.Fatal("no temporary directory")
	}
}

// Redaction hides a token in git's words.
func TestRedact(t *testing.T) {
	for _, s := range []string{gitserver.Token, "qits_tok_abc", "Basic dXNlcjpwYXNz"} {
		if got := redact("x " + s + " y"); got != "x <redacted> y" {
			t.Fatal(got)
		}
	}
}

package automations

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/pgtest"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
	"qits.wohlben.eu/qits-release-service/internal/testkit/memtmp"
)

// TestMain runs the stage when the publish step under test starts it.
func TestMain(m *testing.M) {
	if os.Getenv("QITS_TEST_STAGE") == "1" {
		os.Exit(StageMain(os.Getenv, os.Stdout, os.Stderr))
	}
	execStage := stageRun
	stageRun = func(env []string, stdout, stderr io.Writer) (int, error) {
		vars := map[string]string{}
		for _, kv := range env {
			k, v, _ := strings.Cut(kv, "=")
			vars[k] = v
		}
		return StageMain(func(k string) string { return vars[k] }, stdout, stderr), nil
	}
	realStage = execStage
	remove := memtmp.Use()
	code := pgtest.Run(m)
	remove()
	os.Exit(code)
}

// realStage runs the stage as the step does: a process of its own.
var realStage func(env []string, stdout, stderr io.Writer) (int, error)

const (
	foldBranch = "rel/x-rr-1/fold"
	autoBranch = "rel/x-rr-1/auto/entity-diagram"
)

// fixture is a githost with the request's fold, and a volume as the
// checkout leaves it: an object store at git and the automation's worktree
// at auto/<kind>-abc, checked out at the fold.
type fixture struct {
	t              *testing.T
	remote         *gitserver.Repo
	volume, wt     string
	base           string
	env            map[string]string
	stdout, stderr bytes.Buffer
}

// newFixture commits files (path, content pairs) onto the fold.
func newFixture(t *testing.T, kind string, paths []string, files ...string) *fixture {
	t.Helper()
	srv := gitserver.New(t)
	caFile = srv.CAFile
	t.Cleanup(func() { caFile = "" })
	f := &fixture{t: t, remote: srv.Repo(t, "p", "x"), volume: t.TempDir()}
	gitserver.Git(t, f.remote.Bare(), "config", "http.receivepack", "true")
	f.base = f.remote.Commit(foldBranch, "docs/keep.txt", "kept\n")
	for i := 0; i+1 < len(files); i += 2 {
		// "+x <path>" commits an executable.
		if p, exec := strings.CutPrefix(files[i], "+x "); exec {
			f.base = f.remote.CommitMode(foldBranch, p, files[i+1], 0o755)
			continue
		}
		f.base = f.remote.Commit(foldBranch, files[i], files[i+1])
	}
	makeStore(t, filepath.Join(f.volume, "git"), f.remote.Bare(), foldBranch)
	f.wt = filepath.Join(f.volume, "auto", kind+"-abc")
	gitserver.Git(t, "", "clone", "--quiet", "--no-checkout", f.remote.Bare(), f.wt)
	gitserver.Git(t, f.wt, "checkout", "--quiet", "--detach", f.base)
	f.env = map[string]string{
		"QITS_WORKTREE": f.wt, "QITS_CI_SHA": f.base, "QITS_CI_BRANCH": foldBranch,
		EnvRef: "refs/heads/rel/x-rr-1/auto/" + kind, "QITS_CI_REPOSITORY_URL": f.remote.URL,
		"QITS_TOKEN": gitserver.Token, "QITS_TOKEN_SUBJECT": "ci-run-1", "QITS_DOMAIN": domain,
	}
	for k, v := range (Rules{Kind: kind, Paths: paths, Item: "qits-12"}).Env() {
		f.env[k] = v
	}
	return f
}

// makeStore makes a request's object store at dir as the checkout leaves
// it: the fold under refs/qits.
func makeStore(t *testing.T, dir, from, branch string) {
	t.Helper()
	gitserver.Git(t, "", "init", "--quiet", "--bare", "--template=", dir)
	gitserver.Git(t, dir, "fetch", "--quiet", "--no-tags", from, "+refs/heads/"+branch+":refs/qits/worktrees/fold")
}

// newRepo makes a bare repository in a new directory under tmp.
func newRepo(tmp string) (*repo, error) {
	dir, err := os.MkdirTemp(tmp, "qits-automation-")
	if err != nil {
		return nil, err
	}
	r := &repo{dir: dir, timeout: 10 * time.Minute}
	if _, err := r.git(nil, "init", "--quiet", "--bare", "--template=", dir); err != nil {
		return nil, err
	}
	return r, nil
}

func (f *fixture) write(dir, p, content string) {
	f.t.Helper()
	file := filepath.Join(dir, p)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) getenv(k string) string { return f.env[k] }

func (f *fixture) publish() int {
	f.stdout.Reset()
	f.stderr.Reset()
	return PublishMain(f.getenv, &f.stdout, &f.stderr)
}

// server runs git on the githost's repository.
func (f *fixture) server(args ...string) string {
	f.t.Helper()
	return gitserver.Git(f.t, f.remote.Bare(), args...)
}

func (f *fixture) summary() Summary {
	f.t.Helper()
	s, ok := ParseSummary(f.stdout.String())
	if !ok {
		f.t.Fatalf("no summary in %q (%s)", f.stdout.String(), f.stderr.String())
	}
	return s
}

// pushed checks the kind's branch holds a commit on the fold that changes
// exactly paths, and answers it.
func (f *fixture) pushed(kind string, paths ...string) string {
	f.t.Helper()
	commit := f.remote.Head("rel/x-rr-1/auto/" + kind)
	got := strings.Fields(f.server("diff-tree", "-r", "--name-only", "--no-commit-id", f.base, commit))
	if !slices.Equal(got, paths) {
		f.t.Fatalf("the pushed commit changes %v, not %v", got, paths)
	}
	if parent := f.server("rev-parse", commit+"^"); parent != f.base {
		f.t.Fatalf("its parent is %s", parent)
	}
	return commit
}

func (f *fixture) refused(code int, want string) {
	f.t.Helper()
	if got := f.publish(); got != code || !strings.Contains(f.stderr.String(), want) {
		f.t.Fatalf("%d %q, want %d %q", got, f.stderr.String(), code, want)
	}
	if f.server("for-each-ref", "refs/heads/rel/x-rr-1/auto/") != "" {
		f.t.Fatal("a refused run pushed")
	}
}

// The run's change inside the allowlist is committed by the step itself: one
// parent, the fold; Java's author and subject; pushed to the kind's branch
// and nowhere else.
func TestThePublishCommitsWithJavasIdentityAndSubject(t *testing.T) {
	f := newFixture(t, "entity-diagram", []string{"docs/database/**"}, "docs/database/a.md", "old\n", "docs/database/gone.md", "x\n",
		".gitignore", "target/\n")
	f.write(f.wt, "docs/database/a.md", "new\n")
	f.write(f.wt, "docs/database/b.md", "added\n")
	os.Remove(filepath.Join(f.wt, "docs/database/gone.md"))
	// Left by a build and ignored by the fold's .gitignore: never taken,
	// even where the allowlist would admit it.
	f.write(f.wt, "node_modules/x/docs/database/c.md", "x")
	f.write(f.wt, "docs/database/target/d.md", "x")
	f.write(f.wt, "src/untracked-junk.txt", "x")
	if code := f.publish(); code != 0 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	commit := f.pushed("entity-diagram", "docs/database/a.md", "docs/database/b.md", "docs/database/gone.md")
	got := f.server("log", "-1", "--format=%an <%ae>|%cn <%ce>|%B", commit)
	if got != "qits maintenance <maintenance@qits.local>|qits maintenance <maintenance@qits.local>|chore(qits-12): update entity diagram" {
		t.Fatal(got)
	}
	if s := f.summary(); s.Commit == nil || *s.Commit != commit || len(s.Paths) != 3 {
		t.Fatalf("%+v", s)
	}
	if f.remote.Head(foldBranch) != f.base || f.remote.Head("main") == commit {
		t.Fatal("another branch moved")
	}
	// Again: the same commit content, pushed again.
	if code := f.publish(); code != 0 {
		t.Fatal(f.stderr.String())
	}
}

// A run of thousands of paths keeps its summary line short: the service
// reads it from the step's kept log tail, 64 KB.
func TestABigRunsSummaryFitsTheLogTail(t *testing.T) {
	f := newFixture(t, "cli-tapes", []string{"tapes/golden/**"}, "tapes/golden/a.txt", "old\n")
	for i := range 3000 {
		f.write(f.wt, fmt.Sprintf("tapes/golden/route-[slug]/shot-%04d.txt", i), "new\n")
	}
	if code := f.publish(); code != 0 {
		t.Fatal(f.stderr.String())
	}
	out := f.stdout.String()
	tail := out[max(0, len(out)-64<<10):]
	s, ok := ParseSummary(tail)
	if !ok || s.Commit == nil || len(s.Paths) != 0 {
		t.Fatalf("summary in the tail: %v %+v", ok, s)
	}
	if !strings.Contains(out, "3000 path(s)") {
		t.Fatalf("the count of paths: %q", out[max(0, len(out)-500):])
	}
}

// A run whose paths fill more than the 1 MiB the publish step keeps of
// the stage's output still publishes: the stage's own line is short too.
func TestARunOfMoreThanAMebibyteOfPathsPublishes(t *testing.T) {
	f := newFixture(t, "cli-tapes", []string{"tapes/golden/**"}, "tapes/golden/a.txt", "old\n")
	dir := "tapes/golden/" + strings.Repeat("d", 150) + "/" + strings.Repeat("e", 150)
	for i := range 3500 {
		f.write(f.wt, fmt.Sprintf("%s/shot-%04d.txt", dir, i), "new\n")
	}
	if code := f.publish(); code != 0 {
		t.Fatal(f.stderr.String())
	}
	if !strings.Contains(f.stdout.String(), "3500 path(s)") {
		t.Fatal(f.stdout.String()[max(0, f.stdout.Len()-500):])
	}
}

// A run that changed nothing under the commit paths commits nothing, in
// Java's words, and pushes nothing.
func TestNothingChangedPushesNothing(t *testing.T) {
	f := newFixture(t, "cli-tapes", []string{"tapes/golden/**"}, "tapes/golden/a.txt", "same\n")
	f.write(f.wt, "tapes/golden/a.txt", "same\n")
	if code := f.publish(); code != 0 {
		t.Fatal(f.stderr.String())
	}
	if s := f.summary(); s.Commit != nil || len(s.Paths) != 0 {
		t.Fatalf("%+v", s)
	}
	if !strings.Contains(f.stdout.String(), "unchanged at fold "+f.base[:12]+": the cli-tapes regeneration changed nothing under the commit paths") {
		t.Fatal(f.stdout.String())
	}
	if f.server("for-each-ref", "refs/heads/rel/x-rr-1/auto/") != "" {
		t.Fatal("pushed")
	}
}

// What the rules refuse fails the automation with the path or reason named.
func TestWhatTheRulesRefuse(t *testing.T) {
	for _, c := range []struct {
		name, want string
		plant      func(f *fixture)
	}{
		{"a tracked file outside", "the run changed docs/keep.txt, which is outside what entity-diagram may commit", func(f *fixture) {
			f.write(f.wt, "docs/database/a.md", "new\n")
			f.write(f.wt, "docs/keep.txt", "changed\n")
		}},
		{"a tracked file outside removed", "the run changed docs/keep.txt", func(f *fixture) {
			os.Remove(filepath.Join(f.wt, "docs/keep.txt"))
		}},
		{"a link out of the worktree", "the run made docs/database/l.md a link", func(f *fixture) {
			os.Symlink("/etc/passwd", filepath.Join(f.wt, "docs/database/l.md"))
		}},
		{"a file made a link", "the run made docs/database/a.md a link", func(f *fixture) {
			os.Remove(filepath.Join(f.wt, "docs/database/a.md"))
			os.Symlink("../keep.txt", filepath.Join(f.wt, "docs/database/a.md"))
		}},
		{"a tracked file outside made a link", "the run changed docs/keep.txt", func(f *fixture) {
			os.Remove(filepath.Join(f.wt, "docs/keep.txt"))
			os.Symlink("database/a.md", filepath.Join(f.wt, "docs/keep.txt"))
		}},
		{"a file swapped for a directory", "the run left docs/database/a.md as no file (a dir)", func(f *fixture) {
			os.Remove(filepath.Join(f.wt, "docs/database/a.md"))
			f.write(f.wt, "docs/database/a.md/inner", "x")
		}},
		{"a directory swapped for a link out", "docs/database/a.md cannot be read", func(f *fixture) {
			os.RemoveAll(filepath.Join(f.wt, "docs/database"))
			os.Symlink("/etc", filepath.Join(f.wt, "docs/database"))
		}},
		{"a huge file", "the run left docs/database/big.md at 2048 bytes", func(f *fixture) {
			maxFileBytes = 1024
			f.write(f.wt, "docs/database/big.md", strings.Repeat("x", 2048))
		}},
		{"too large in all", "the run changed more than 1500 bytes", func(f *fixture) {
			maxTotalBytes = 1500
			f.write(f.wt, "docs/database/b.md", strings.Repeat("x", 1000))
			f.write(f.wt, "docs/database/c.md", strings.Repeat("x", 1000))
		}},
		{"too many", "the run changed 3 paths; an automation commits at most 2", func(f *fixture) {
			maxFiles = 2
			for _, n := range []string{"b", "c", "d"} {
				f.write(f.wt, "docs/database/"+n+".md", n)
			}
		}},
		{"a fifo", "the run left docs/database/p as no file", func(f *fixture) {
			if err := syscall.Mkfifo(filepath.Join(f.wt, "docs/database/p"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			defer func(a, b int64, n int) { maxFileBytes, maxTotalBytes, maxFiles = a, b, n }(maxFileBytes, maxTotalBytes, maxFiles)
			f := newFixture(t, "entity-diagram", []string{"docs/database/**"}, "docs/database/a.md", "old\n")
			c.plant(f)
			f.refused(1, "entity-diagram is refused: "+c.want)
			if strings.Contains(f.stdout.String(), SummaryPrefix) {
				t.Fatal("a refused run printed a summary")
			}
		})
	}
}

// The store borrows the node git mirror's objects (qits-3545): the publish
// fetches, commits and pushes from it, and the mirror, made unwritable, is
// byte for byte what it was.
func TestThePublishBorrowsTheNodeMirror(t *testing.T) {
	f := newFixture(t, "entity-diagram", []string{"docs/database/**"}, "docs/database/a.md", "old\n")
	mirror := filepath.Join(t.TempDir(), "x.git")
	gitserver.Git(t, "", "clone", "--quiet", "--mirror", "--", f.remote.Bare(), mirror)
	objects := filepath.Join(mirror, "objects")
	store := filepath.Join(f.volume, "git")
	// The store as a borrowing checkout leaves it: its own objects gone, the
	// mirror's named.
	for _, p := range []string{"objects", "refs"} {
		os.RemoveAll(filepath.Join(store, p))
		os.MkdirAll(filepath.Join(store, p), 0o755)
	}
	f.write(store, "objects/info/alternates", objects+"\n")
	setWritable(t, mirror, false)
	t.Cleanup(func() { setWritable(t, mirror, true) })
	before := tree(t, mirror)

	f.write(f.wt, "docs/database/a.md", "new\n")
	if code := f.publish(); code != 0 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	commit := f.pushed("entity-diagram", "docs/database/a.md")
	if got := gitserver.Git(t, store, "rev-parse", "refs/heads/"+autoBranch); got != commit {
		t.Fatalf("the store's branch is at %s", got)
	}
	gitserver.Git(t, store, "fsck", "--no-progress", "--no-dangling")
	if tree(t, mirror) != before {
		t.Fatal("the node mirror was written")
	}
}

// setWritable adds or takes away every write permission under dir.
func setWritable(t *testing.T, dir string, add bool) {
	t.Helper()
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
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

// tree is every path, mode and byte under dir, as one string.
func tree(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		b.WriteString(p + " " + info.Mode().String() + "\n")
		if info.Mode().IsRegular() {
			c, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			b.Write(c)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// The stage never sees the token: it runs with a cleared environment.
func TestTheStageGetsNoToken(t *testing.T) {
	f := newFixture(t, "entity-diagram", []string{"docs/database/**"})
	dump := filepath.Join(t.TempDir(), "env")
	was, wasRun := stageCommand, stageRun
	defer func() { stageCommand, stageRun = was, wasRun }()
	stageRun = realStage
	stageCommand = func() (*exec.Cmd, error) {
		cmd := exec.Command("/bin/sh", "-c", "env > "+dump+"; exit 1")
		return cmd, nil
	}
	t.Setenv("QITS_TOKEN", gitserver.Token)
	if code := f.publish(); code != 1 {
		t.Fatal(f.stderr.String())
	}
	env, err := os.ReadFile(dump)
	if err != nil || bytes.Contains(env, []byte(gitserver.Token)) || bytes.Contains(env, []byte("QITS_TOKEN")) ||
		!bytes.Contains(env, []byte("QITS_WORKTREE=")) {
		t.Fatalf("%v %s", err, env)
	}
	// A stage that cannot start, or prints no summary.
	stageCommand = func() (*exec.Cmd, error) { return nil, os.ErrNotExist }
	if code := f.publish(); code != 1 || !strings.Contains(f.stderr.String(), "the stage did not run: file does not exist") {
		t.Fatal(f.stderr.String())
	}
	stageCommand = func() (*exec.Cmd, error) { return exec.Command(filepath.Join(t.TempDir(), "missing")), nil }
	if code := f.publish(); code != 1 || !strings.Contains(f.stderr.String(), "the stage did not run") {
		t.Fatal(f.stderr.String())
	}
	stageCommand = func() (*exec.Cmd, error) { return exec.Command("/bin/sh", "-c", "echo hello"), nil }
	if code := f.publish(); code != 1 || !strings.Contains(f.stderr.String(), "the stage printed no summary") {
		t.Fatal(f.stderr.String())
	}
	// A stage that names a commit the step's repository lacks.
	stageCommand = func() (*exec.Cmd, error) {
		return exec.Command("/bin/sh", "-c", `echo '`+SummaryPrefix+`{"kind":"entity-diagram","commit":"`+strings.Repeat("a", 40)+`","paths":[]}'`), nil
	}
	if code := f.publish(); code != 1 || !strings.Contains(f.stderr.String(), "lacks the commit") {
		t.Fatal(f.stderr.String())
	}
}

// The estate pins set the gitlinks they were asked to and nothing else.
func TestGitlinks(t *testing.T) {
	sib := strings.Repeat("a", 40)
	f := newFixture(t, "estate-pins", nil)
	f.env[EnvGitlinks] = "components/x " + sib
	f.env[EnvPaths] = ""
	if code := f.publish(); code != 0 {
		t.Fatal(f.stderr.String())
	}
	commit := f.pushed("estate-pins", "components/x")
	if got := f.server("ls-tree", commit, "components/x"); got != "160000 commit "+sib+"\tcomponents/x" {
		t.Fatal(got)
	}
	if got := f.server("log", "-1", "--format=%s", commit); got != "chore(qits-12): update estate pins" {
		t.Fatal(got)
	}
	// The same pin again changes nothing.
	g := newFixture(t, "estate-pins", nil)
	g.env[EnvPaths] = ""
	g.env[EnvGitlinks] = "README.md " + sib
	g.refused(1, "the gitlink README.md is a file at the fold")
}

// The checks of the token stage refuse a commit the stage never makes.
func TestVerify(t *testing.T) {
	f := newFixture(t, "entity-diagram", []string{"docs/database/**"}, "docs/database/a.md", "old\n")
	r, err := newRepo(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.gitWith(tokenEnv(f.remote.URL, "Authorization: Basic "+b64("x:"+gitserver.Token)),
		"fetch", "--quiet", f.remote.URL, "+refs/heads/"+foldBranch+":refs/qits/fold"); err != nil {
		t.Fatal(err)
	}
	java := identity()
	first := f.server("rev-parse", f.base+"^")
	forgeTree := func(rev string, env []string, msg string, parents ...string) string {
		tree := strings.TrimSpace(string(must(r.git(nil, "rev-parse", rev+"^{tree}"))))
		args := []string{"commit-tree", tree}
		for _, p := range parents {
			args = append(args, "-p", p)
		}
		r.env = append([]string{"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t"}, env...)
		defer func() { r.env = nil }()
		return strings.TrimSpace(string(must(r.git([]byte(msg), append(args, "-F", "-")...))))
	}
	forge := func(env []string, msg string, parents ...string) string {
		return forgeTree(f.base, env, msg, parents...)
	}
	rules := Rules{Kind: "entity-diagram", Paths: []string{"docs/database/**"}}
	for _, c := range []struct{ commit, want string }{
		{forge(nil, "chore(qits-12): update entity diagram", f.base), "its author is not"},
		{forge(java, "chore(qits-12): update entity diagram", f.base, first), "not the fold"},
		{forge(java, "feat: hello", f.base), "is not one the stage writes"},
		{forge(java, "bump(qits-12): 1 dependencies", f.base), "is not one the stage writes"},
		{forge(java, "chore(qits-12): update entity diagram", f.base), "it changes nothing"},
	} {
		if _, err := verify(r, rules, f.base, c.commit); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: %v", c.want, err)
		}
	}
	// A tree the stage never writes: a path no automation commits, a link.
	planted := func(mode, p string) string {
		blob := strings.TrimSpace(string(must(r.git([]byte("x\n"), "hash-object", "-w", "--stdin"))))
		r.env = []string{"GIT_INDEX_FILE=" + filepath.Join(r.dir, "planted-index")}
		must(r.git(nil, "read-tree", f.base))
		must(r.git([]byte(mode+" "+blob+"\t"+p+"\x00"), "update-index", "-z", "--index-info"))
		tree := strings.TrimSpace(string(must(r.git(nil, "write-tree"))))
		r.env = java
		defer func() { r.env = nil }()
		return strings.TrimSpace(string(must(r.git([]byte("chore(qits-12): update entity diagram\n"), "commit-tree", tree, "-p", f.base, "-F", "-"))))
	}
	for _, c := range []struct{ commit, want string }{
		{planted("100644", "docs/database/a b.md"), `it changes "docs/database/a b.md", a path no automation commits`},
		{planted("120000", "docs/database/l.md"), "it leaves docs/database/l.md as mode 120000"},
		{planted("160000", "docs/database/m"), "it moves the gitlink docs/database/m"},
	} {
		if _, err := verify(r, rules, f.base, c.commit); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: %v", c.want, err)
		}
	}
	removal := forgeTree(first, java, "chore(qits-12): update entity diagram", f.base)
	if _, err := verify(r, Rules{Kind: "entity-diagram", Paths: []string{"tapes/**"}}, f.base, removal); err == nil ||
		!strings.Contains(err.Error(), "it changes docs/database/a.md, which is outside") {
		t.Fatal(err)
	}
	if paths, err := verify(r, rules, f.base, removal); err != nil ||
		len(paths) != 1 {
		t.Fatal(err)
	}
	raw := string(must(r.git(nil, "cat-file", "commit", forge(java, "chore(qits-12): update entity diagram", f.base))))
	raw = strings.Replace(raw, "\n\n", "\nencoding ISO-8859-1\n\n", 1)
	odd := strings.TrimSpace(string(must(r.git([]byte(raw), "hash-object", "-t", "commit", "-w", "--stdin"))))
	if _, err := verify(r, rules, f.base, odd); err == nil || !strings.Contains(err.Error(), `"encoding" header`) {
		t.Fatal(err)
	}
}

// A bump commits the message the service composed, verbatim; a bump
// without one, or with a subject no bump writes, is refused.
func TestBumpMessage(t *testing.T) {
	f := newFixture(t, "dependency-bump", []string{"Dockerfile"}, "Dockerfile", "FROM qits/a:1\n")
	f.env[EnvBump] = "true"
	f.env[EnvChanges] = "[]"
	f.env[EnvRef] = "refs/heads/rel/x-rr-1/auto/dependency-bump"
	f.write(f.wt, "Dockerfile", "FROM qits/a:2\n")
	f.refused(2, "a bump's message is the service's")
	f.env[EnvMessage] = "chore(qits-12): update dependency bump\n"
	f.refused(2, "no commit message the publish step writes")
	f.env[EnvMessage] = "chore(qits-3, qits-10): bump(qits-12): 2 dependencies\n\n- go y v0 -> v1 (go.mod)\n\n## y\n# 1\n\nassociated tickets: `qits-3`\n"
	if code := f.publish(); code != 0 {
		t.Fatal(f.stderr.String())
	}
	commit := f.pushed("dependency-bump", "Dockerfile")
	if got := f.server("cat-file", "commit", commit); !strings.HasSuffix(got, "\n\n"+strings.TrimRight(f.env[EnvMessage], "\n")) {
		t.Fatalf("%q", got)
	}
}

// The fold must still stand where the service saw it.
func TestSupersededBeforeStart(t *testing.T) {
	f := newFixture(t, "entity-diagram", []string{"docs/database/**"})
	f.remote.Commit(foldBranch, "docs/later.txt", "x")
	f.refused(ExitSuperseded, "superseded before start")
	f.env["QITS_CI_REPOSITORY_URL"] = f.remote.URL + "-missing"
	f.refused(ExitPushRefused, "the fold could not be fetched")
}

// A githost that refuses the push answers exit 4, and the token appears in
// no output.
func TestARefusedPush(t *testing.T) {
	f := newFixture(t, "entity-diagram", []string{"docs/database/**"}, "docs/database/a.md", "old\n")
	f.write(f.wt, "docs/database/a.md", "new\n")
	f.server("config", "http.receivepack", "false")
	f.refused(ExitPushRefused, "the githost did not take the push")
	if strings.Contains(f.stderr.String()+f.stdout.String(), gitserver.Token) {
		t.Fatal("the token leaked")
	}
}

// The environment of the publish step and the stage is checked first.
func TestTheEnvironment(t *testing.T) {
	f := newFixture(t, "entity-diagram", []string{"docs/database/**"})
	for _, c := range []struct{ key, value, want string }{
		{"QITS_WORKTREE", "/workspace/fold", "QITS_WORKTREE is no automation worktree"},
		{"QITS_CI_SHA", "HEAD", "QITS_CI_SHA is no commit"},
		{"QITS_CI_BRANCH", "main", "no fold branch"},
		{EnvRef, "refs/heads/main", "is no rel/<request>/auto/<kind> branch"},
		{EnvRef, "refs/heads/rel/x-rr-1/auto/cli-tapes", "is not the branch of entity-diagram"},
		{EnvRef, "refs/heads/rel/y-rr-2/auto/entity-diagram", "is not the branch of entity-diagram"},
		{EnvKind, "X;", "is not an automation kind"},
		{EnvItem, "a b", "is no work item"},
		{EnvPaths, "../x", "no path glob of the worktree"},
		{EnvPaths, "/etc/*", "no path glob of the worktree"},
		{EnvGitlinks, "a/../b " + strings.Repeat("a", 40), "no `<path> <commit>` line"},
		{EnvPaths, "", "name nothing the kind may commit"},
		{"QITS_CI_REPOSITORY_URL", "http://githost/x", "no https address"},
		{"QITS_CI_REPOSITORY_URL", "https://u:p@githost/x", "no https address"},
		{"QITS_TOKEN", "", "given no token"},
		{"QITS_TOKEN", "a\nb", "a header cannot carry"},
		{"QITS_TOKEN_SUBJECT", "a:b", "a header cannot carry"},
	} {
		was := f.env[c.key]
		f.env[c.key] = c.value
		f.refused(2, c.want)
		f.env[c.key] = was
	}
	f.env["QITS_TOKEN_SUBJECT"] = ""
	if _, header, err := remoteOf(f.getenv); err != nil || header != "Authorization: Basic "+b64("qits-release:"+gitserver.Token) {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	f.refused(1, "qits-release: ")
}

// The stage refuses an environment it was not meant to get.
func TestTheStageEnvironment(t *testing.T) {
	f := newFixture(t, "entity-diagram", []string{"docs/database/**"})
	env := map[string]string{"QITS_WORKTREE": f.wt, "QITS_CI_SHA": f.base, envRepo: t.TempDir(),
		EnvKind: "entity-diagram", EnvPaths: "docs/**", EnvItem: "platform"}
	var out, errs bytes.Buffer
	if code := StageMain(func(k string) string { return env[k] }, &out, &errs); code != 2 || !strings.Contains(errs.String(), "the request's object store") {
		t.Fatal(errs.String())
	}
	env[envRepo] = filepath.Join(f.volume, "git")
	gitserver.Git(t, env[envRepo], "update-ref", "-d", "refs/qits/worktrees/fold")
	gitserver.Git(t, env[envRepo], "prune", "--expire=now")
	env[EnvKind] = ""
	if code := StageMain(func(k string) string { return env[k] }, &out, &errs); code != 2 {
		t.Fatal(errs.String())
	}
	env[EnvKind] = "entity-diagram"
	if code := StageMain(func(k string) string { return env[k] }, &out, &errs); code != 1 || !strings.Contains(errs.String(), "lacks the fold") {
		t.Fatal(errs.String())
	}
	os.RemoveAll(f.wt)
	if code := StageMain(func(k string) string { return env[k] }, &out, &errs); code != 1 || !strings.Contains(errs.String(), "is no directory") {
		t.Fatal(errs.String())
	}
}

// The item of a subject is the first of the newest subjects that names one.
func TestItemOf(t *testing.T) {
	for want, subjects := range map[string][]string{
		"qits-7":   {"fix: none", "chore(qits-7, qits-8): two", "feat(qits-1): older"},
		"platform": {"fix: none", "Merge branch x"},
	} {
		if got := ItemOf(subjects); got != want {
			t.Fatal(got)
		}
	}
	long := make([]string, 201)
	long[200] = "feat(qits-1): too old"
	if ItemOf(long) != "platform" {
		t.Fatal("only 200 subjects count")
	}
}

// The summary is read strictly from the last line that carries it.
func TestParseSummary(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for log, ok := range map[string]bool{
		"x\n" + SummaryPrefix + `{"kind":"k","commit":"` + sha + `","paths":["a"]}` + "\n": true,
		SummaryPrefix + `{"kind":"k","commit":null,"paths":[]}`:                            true,
		SummaryPrefix + `{"kind":"k","commit":"main","paths":[]}`:                          false,
		SummaryPrefix + `{"kind":"k","extra":1}`:                                           false,
		SummaryPrefix + `{"kind":"k"} {}`:                                                  false,
		"no summary":                                                                       false,
	} {
		if _, got := ParseSummary(log); got != ok {
			t.Fatalf("%q: %v", log, got)
		}
	}
}

// Redaction hides a token in git's words; the limited writer drops the rest.
func TestRedactAndLimit(t *testing.T) {
	for _, s := range []string{gitserver.Token, "qits_tok_abc", "Basic dXNlcjpwYXNz"} {
		if got := redact("x " + s + " y"); got != "x <redacted> y" {
			t.Fatal(got)
		}
	}
	var b bytes.Buffer
	l := &limited{w: &b, n: 3}
	if n, err := l.Write([]byte("hello")); n != 5 || err != nil || b.String() != "hel" {
		t.Fatal(b.String())
	}
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

// A new file at a path no automation commits is refused, even where the
// allowlist's glob admits it; a link reached between the read and the copy
// is never followed.
func TestUnsafeUntrackedPaths(t *testing.T) {
	f := newFixture(t, "entity-diagram", []string{"docs/database/**"}, "docs/database/a.md", "old\n")
	f.write(f.wt, "docs/database/a b.md", "x\n")
	f.refused(1, `the run left "docs/database/a b.md", a path no automation commits`)
	root, err := os.OpenRoot(f.wt)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.Symlink("a.md", filepath.Join(f.wt, "docs/database/l.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := copyOut(root, t.TempDir(), &change{path: "docs/database/l.md"}, 0); err == nil {
		t.Fatal("a link was copied")
	}
}

// git's ignore rules come from the fold's .gitignore files, the nested ones
// too, never from one the run wrote or changed.
func TestTheFoldsIgnoreRules(t *testing.T) {
	f := newFixture(t, "entity-diagram", []string{"docs/database/**"}, "docs/database/a.md", "old\n",
		".gitignore", "# build output\n/docs/database/out/\n*.tmp\n!keep.tmp\n",
		"docs/database/.gitignore", "gen/**\n!gen/kept.md\nscratch?.md\n\\#hash.md\n[ab].log\n")
	for p, c := range map[string]string{
		"docs/database/out/x.md": "ignored", "docs/database/x.tmp": "ignored", "docs/database/keep.tmp": "taken",
		"docs/database/gen/y.md": "ignored", "docs/database/gen/kept.md": "taken", "docs/database/scratch1.md": "ignored",
		"docs/database/#hash.md": "ignored", "docs/database/a.log": "ignored", "docs/database/c.log": "taken",
		"docs/database/new.md": "taken",
	} {
		f.write(f.wt, p, c)
	}
	// A .gitignore the run wrote decides nothing: it is a new file like any
	// other, never read as a rule.
	f.write(f.wt, "docs/database/sub/.gitignore", "*\n")
	f.write(f.wt, "docs/database/sub/z.md", "taken")
	if code := f.publish(); code != 0 {
		t.Fatal(f.stderr.String())
	}
	f.pushed("entity-diagram", "docs/database/c.log", "docs/database/gen/kept.md", "docs/database/keep.tmp", "docs/database/new.md",
		"docs/database/sub/.gitignore", "docs/database/sub/z.md")
}

// The parts of a gitignore line: escapes, classes, ** in each place.
func TestIgnorePatterns(t *testing.T) {
	r := ignoreRules{}
	r.add(".gitignore", "a/**/b\n**/deep\nlit\\*\n[!x]y\n[unclosed\ntrail\\ \n/\n!\n\\!bang\nend/**\n")
	for p, want := range map[string]bool{
		"a/b": true, "a/x/y/b": true, "q/deep": true, "deep": true, "lit*": true, "litx": false, "zy": true, "xy": false,
		"[unclosed": true, "trail ": true, "!bang": true, "end/x/y": true, "end": false, "other": false,
	} {
		if r.ignored(p, false) != want {
			t.Errorf("%s: want %v", p, want)
		}
	}
	if (ignoreRules{}).ignored("x", true) {
		t.Fatal("no rules ignore nothing")
	}
}

// A runner that hands secrets as files (qits-3510): the push authenticates
// with the token and subject read from the files QITS_TOKEN_FILE and
// QITS_TOKEN_SUBJECT_FILE name, and the stage gets neither.
func TestThePublishReadsTheTokenFromItsFile(t *testing.T) {
	f := newFixture(t, "entity-diagram", []string{"docs/database/**"}, "docs/database/a.md", "old\n")
	f.write(f.wt, "docs/database/a.md", "new\n")
	dir := t.TempDir()
	for k, v := range map[string]string{"QITS_TOKEN": gitserver.Token, "QITS_TOKEN_SUBJECT": "ci-run-1"} {
		if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o400); err != nil {
			t.Fatal(err)
		}
		f.env[k], f.env[k+"_FILE"] = "", filepath.Join(dir, k)
	}
	if code := f.publish(); code != 0 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	f.pushed("entity-diagram", "docs/database/a.md")
	// A file that cannot be read is no token.
	f.env["QITS_TOKEN_FILE"] = filepath.Join(dir, "gone")
	if code := f.publish(); code != 2 || !strings.Contains(f.stderr.String(), "given no token") {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
}

// qits-4252: the stage opens its worktree from the volume's root. With auto/
// swapped for a link to another request's directory, which the preparer
// shows, it reads nothing there: that request's files never reach a commit.
func TestTheStageReadsNoOtherRequestsWorktree(t *testing.T) {
	f := newFixture(t, "entity-diagram", []string{"docs/database/**"}, "docs/database/a.md", "a\n")
	other := t.TempDir()
	if err := os.Rename(filepath.Join(f.volume, "auto"), filepath.Join(other, "auto")); err != nil {
		t.Fatal(err)
	}
	f.write(other, "auto/entity-diagram-abc/docs/database/theirs.md", "another request's\n")
	if err := os.Symlink(filepath.Join(other, "auto"), filepath.Join(f.volume, "auto")); err != nil {
		t.Fatal(err)
	}
	if code := f.publish(); code != 1 || !strings.Contains(f.stderr.String(), "the worktree cannot be opened") {
		t.Fatalf("%d\n%s\n%s", code, f.stdout.String(), f.stderr.String())
	}
}

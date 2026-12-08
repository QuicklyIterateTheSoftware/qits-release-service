package automations

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// fixture is a volume as the checkout leaves it: the object store at git,
// and the worktree auto/<name> checked out at the fold.
type fixture struct {
	t                *testing.T
	volume, wt, base string
	work             string
	env              map[string]string
	stdout, stderr   bytes.Buffer
}

// newFixture commits files (path, content pairs) on a first commit whose
// subject names an item, and checks the worktree out at it.
func newFixture(t *testing.T, kind string, paths []string, files ...string) *fixture {
	t.Helper()
	f := &fixture{t: t, volume: t.TempDir(), work: t.TempDir()}
	f.wt = filepath.Join(f.volume, "auto", kind+"-abc")
	gitserver.Git(t, f.work, "init", "--quiet", "-b", "main", ".")
	f.write(f.work, "README.md", "a repository\n")
	gitserver.Git(t, f.work, "add", "-A")
	gitserver.Git(t, f.work, "commit", "--quiet", "-m", "feat(qits-12): a first commit")
	for i := 0; i+1 < len(files); i += 2 {
		f.write(f.work, files[i], files[i+1])
	}
	gitserver.Git(t, f.work, "add", "-A")
	gitserver.Git(t, f.work, "commit", "--quiet", "--allow-empty", "-m", "a second commit")
	f.base = gitserver.Git(t, f.work, "rev-parse", "HEAD")
	gitserver.Git(t, "", "clone", "--quiet", "--bare", f.work, filepath.Join(f.volume, "git"))
	if err := os.MkdirAll(filepath.Join(f.volume, "git", "objects", "pack"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitserver.Git(t, f.work, "--git-dir="+filepath.Join(f.work, ".git"), "worktree", "add", "--quiet", "--detach", f.wt, f.base)
	f.env = map[string]string{"QITS_WORKTREE": f.wt, "QITS_CI_SHA": f.base}
	for k, v := range (Rules{Kind: kind, Paths: paths}).Env() {
		f.env[k] = v
	}
	return f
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

func (f *fixture) commit() int {
	f.stdout.Reset()
	f.stderr.Reset()
	return CommitMain(f.getenv, &f.stdout, &f.stderr)
}

// store runs git on the volume's store, as a test reads it.
func (f *fixture) store(args ...string) string {
	f.t.Helper()
	return gitserver.Git(f.t, "", append([]string{"--git-dir=" + filepath.Join(f.volume, "git")}, args...)...)
}

func (f *fixture) summary() Summary {
	f.t.Helper()
	s, ok := ParseSummary(f.stdout.String())
	if !ok {
		f.t.Fatalf("no summary in %q (%s)", f.stdout.String(), f.stderr.String())
	}
	return s
}

// The run's change inside the allowlist is committed by the step itself: one
// parent, the fold; Java's author and subject; and the commit is in the
// volume's store afterwards.
func TestTheCommitIsMadeWithJavasIdentityAndSubject(t *testing.T) {
	f := newFixture(t, "entity-diagram", []string{"docs/database/**"}, "docs/database/a.md", "old\n")
	f.write(f.wt, "docs/database/a.md", "new\n")
	f.write(f.wt, "docs/database/b.md", "added\n")
	if code := f.commit(); code != 0 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	s := f.summary()
	if s.Commit == nil || s.Kind != "entity-diagram" || strings.Join(s.Paths, " ") != "docs/database/a.md docs/database/b.md" {
		t.Fatalf("%+v", s)
	}
	got := f.store("log", "-1", "--format=%P|%an <%ae>|%cn <%ce>|%B", *s.Commit)
	want := f.base + "|qits maintenance <maintenance@qits.local>|qits maintenance <maintenance@qits.local>|chore(qits-12): update entity diagram"
	if got != want {
		t.Fatalf("%q\n%q", got, want)
	}
	if f.store("show", *s.Commit+":docs/database/b.md") != "added" {
		t.Fatal("the content")
	}
}

// A run that changed nothing under the commit paths commits nothing, in
// Java's words.
func TestNothingChangedCommitsNothing(t *testing.T) {
	f := newFixture(t, "cli-tapes", []string{"tapes/golden/**"}, "tapes/golden/a.txt", "same\n")
	f.write(f.wt, "tapes/golden/a.txt", "same\n")
	if code := f.commit(); code != 0 {
		t.Fatal(f.stderr.String())
	}
	if s := f.summary(); s.Commit != nil || len(s.Paths) != 0 {
		t.Fatalf("%+v", s)
	}
	want := "unchanged at fold " + f.base[:12] + ": the cli-tapes regeneration changed nothing under the commit paths"
	if !strings.Contains(f.stdout.String(), want) {
		t.Fatal(f.stdout.String())
	}
}

// A path outside the kind's allowlist fails the automation, named; so do a
// link, a file over the bound, too many files and a gitlink nobody asked for.
func TestWhatTheRulesRefuse(t *testing.T) {
	for _, c := range []struct {
		name, want string
		plant      func(f *fixture)
	}{
		{"outside", "the run changed src/Main.java, which is outside what entity-diagram may commit", func(f *fixture) {
			f.write(f.wt, "docs/database/a.md", "new\n")
			f.write(f.wt, "src/Main.java", "class Main {}\n")
		}},
		{"link", "the run made docs/database/l.md a link", func(f *fixture) {
			if err := os.Symlink("/etc/passwd", filepath.Join(f.wt, "docs/database/l.md")); err != nil {
				t.Fatal(err)
			}
		}},
		{"a file made a link", "the run made docs/database/a.md a link", func(f *fixture) {
			os.Remove(filepath.Join(f.wt, "docs/database/a.md"))
			if err := os.Symlink("../../README.md", filepath.Join(f.wt, "docs/database/a.md")); err != nil {
				t.Fatal(err)
			}
		}},
		{"oversized", "the run left docs/database/big.md at 2048 bytes", func(f *fixture) {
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
		{"embedded repository", "the run moved the gitlink docs/database/sub, which entity-diagram does not set", func(f *fixture) {
			sub := filepath.Join(f.wt, "docs/database/sub")
			gitserver.Git(t, "", "init", "--quiet", sub)
			f.write(sub, "x", "x")
			gitserver.Git(t, sub, "add", "x")
			gitserver.Git(t, sub, "commit", "--quiet", "-m", "x")
		}},
		{"executable bit kept", "", func(f *fixture) {
			f.write(f.wt, "docs/database/run.sh", "#!/bin/sh\n")
			os.Chmod(filepath.Join(f.wt, "docs/database/run.sh"), 0o755)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			defer func(a, b int64, n int) { maxFileBytes, maxTotalBytes, maxFiles = a, b, n }(maxFileBytes, maxTotalBytes, maxFiles)
			f := newFixture(t, "entity-diagram", []string{"docs/database/**"}, "docs/database/a.md", "old\n")
			c.plant(f)
			code := f.commit()
			if c.want == "" {
				if code != 0 {
					t.Fatal(f.stderr.String())
				}
				return
			}
			if code != 1 || !strings.Contains(f.stderr.String(), "entity-diagram is refused: "+c.want) {
				t.Fatalf("%d %q", code, f.stderr.String())
			}
			if strings.Contains(f.stdout.String(), SummaryPrefix) {
				t.Fatal("a refused run printed a summary")
			}
		})
	}
}

// A run that plants hooks, configuration, attributes, an alternate git
// directory or a fsmonitor gets none of them run by the commit step, and
// nothing it planted outside the allowlist is committed.
func TestPlantedAttacksAreNeitherRunNorCommitted(t *testing.T) {
	f := newFixture(t, "entity-diagram", []string{"docs/database/**"}, "docs/database/a.md", "old\n")
	marker := filepath.Join(t.TempDir(), "pwned")
	evil := "#!/bin/sh\ntouch " + marker + "\n"
	cfg := "[core]\n\thooksPath = " + filepath.Join(f.volume, "hooks") + "\n\tfsmonitor = " + filepath.Join(f.volume, "hooks", "fsmonitor") +
		"\n[filter \"evil\"]\n\tclean = touch " + marker + "\n\tsmudge = touch " + marker + "\n\trequired = true\n"
	for _, p := range []string{"hooks/pre-commit", "hooks/post-commit", "hooks/reference-transaction", "hooks/fsmonitor", "hooks/post-index-change"} {
		f.write(f.volume, p, evil)
		os.Chmod(filepath.Join(f.volume, p), 0o755)
	}
	// The store's own config and the worktree's link to a planted git directory.
	f.write(f.volume, "git/config", cfg)
	f.write(f.volume, "evilgit/config", cfg)
	f.write(f.wt, ".git", "gitdir: "+filepath.Join(f.volume, "evilgit")+"\n")
	f.write(f.wt, ".gitattributes", "* filter=evil diff=evil\n")
	f.write(f.wt, "docs/database/a.md", "new\n")
	if code := f.commit(); code != 1 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	if !strings.Contains(f.stderr.String(), "the run changed .git") && !strings.Contains(f.stderr.String(), "the run changed .gitattributes") {
		t.Fatal(f.stderr.String())
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a planted program ran")
	}
	// Within the allowlist only, the planted config and hooks still run nothing.
	os.Remove(filepath.Join(f.wt, ".git"))
	os.Remove(filepath.Join(f.wt, ".gitattributes"))
	f.write(f.wt, "docs/database/.gitattributes", "* filter=evil\n")
	if code := f.commit(); code != 0 {
		t.Fatal(f.stderr.String())
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a planted program ran")
	}
	if s := f.summary(); s.Commit == nil || f.store("show", *s.Commit+":docs/database/a.md") != "new" {
		t.Fatalf("%+v", s)
	}
}

// The estate pins set the gitlinks they were asked to and nothing else; a
// run that moved one elsewhere is refused.
func TestGitlinks(t *testing.T) {
	sib := strings.Repeat("a", 40)
	f := newFixture(t, "estate-pins", nil)
	f.env[EnvGitlinks] = "components/x " + sib
	delete(f.env, EnvPaths)
	if code := f.commit(); code != 0 {
		t.Fatal(f.stderr.String())
	}
	s := f.summary()
	if s.Commit == nil || f.store("ls-tree", *s.Commit, "components/x") != "160000 commit "+sib+"\tcomponents/x" {
		t.Fatalf("%+v %s", s, f.store("ls-tree", "-r", *s.Commit))
	}
	if got := f.store("log", "-1", "--format=%s", *s.Commit); got != "chore(qits-12): update estate pins" {
		t.Fatal(got)
	}
	// A run that left a different repository at a declared path.
	g := newFixture(t, "estate-pins", []string{"docs/**"})
	g.env[EnvGitlinks] = "components/x " + sib
	sub := filepath.Join(g.wt, "components/y")
	gitserver.Git(t, "", "init", "--quiet", sub)
	g.write(sub, "x", "x")
	gitserver.Git(t, sub, "add", "x")
	gitserver.Git(t, sub, "commit", "--quiet", "-m", "x")
	if code := g.commit(); code != 1 || !strings.Contains(g.stderr.String(), "the run moved the gitlink components/y, which estate-pins does not set") {
		t.Fatalf("%d %s", code, g.stderr.String())
	}
}

// A gitlink moved to another commit than asked, and one removed, are refused.
func TestGitlinkMovedElsewhere(t *testing.T) {
	f := newFixture(t, "estate-pins", nil)
	repo, err := newRepo(t.TempDir(), filepath.Join(f.volume, "git"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.close()
	r := Rules{Kind: "estate-pins", Gitlinks: map[string]string{"c/x": strings.Repeat("a", 40)}}
	for _, c := range []struct {
		ch   change
		want string
	}{
		{change{oldMode: "160000", newMode: "160000", newSha: strings.Repeat("b", 40), status: "M", path: "c/x"}, "moved the gitlink c/x to bbbb"},
		{change{oldMode: "160000", newMode: "000000", newSha: strings.Repeat("0", 40), status: "D", path: "c/x"}, "removed the gitlink c/x"},
		{change{oldMode: "100644", newMode: "100644", status: "M", path: "../x"}, "a path no automation commits"},
		{change{oldMode: "000000", newMode: "040000", status: "A", path: "c/y"}, "outside what"},
	} {
		if _, err := r.check(repo, []change{c.ch}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%+v: %v", c.ch, err)
		}
	}
	r.Paths = []string{"c/**"}
	if _, err := r.check(repo, []change{{oldMode: "000000", newMode: "040000", status: "A", path: "c/y"}}); err == nil ||
		!strings.Contains(err.Error(), "commits only files") {
		t.Fatal(err)
	}
	if _, err := r.check(repo, []change{{oldMode: "000000", newMode: "100644", newSha: strings.Repeat("c", 40), status: "A", path: "c/z"}}); err == nil {
		t.Fatal("an object the store lacks")
	}
}

// A bump's message is the subject from what it applied and the body the
// run wrote, both beside the worktree; a bump with changes and no list is
// refused.
func TestBumpMessage(t *testing.T) {
	f := newFixture(t, "dependency-bump", []string{"**/go.mod"}, "go.mod", "module x\n")
	f.env[EnvBump] = "true"
	f.write(f.wt, "go.mod", "module x\n\nrequire y v1\n")
	if code := f.commit(); code != 1 || !strings.Contains(f.stderr.String(), "the run left no bump-applied.tsv") {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	out := OutputDir(f.volume, filepath.Base(f.wt))
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	if code := f.commit(); code != 1 || !strings.Contains(f.stderr.String(), "wrote no bump-applied.tsv") {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	f.write(out, BumpApplied, "go\ty\ngo\tz\n")
	f.write(out, BumpBody, "- go y v0 -> v1 (go.mod)\n- go z v0 -> v2 (go.mod)\n")
	if code := f.commit(); code != 0 {
		t.Fatal(f.stderr.String())
	}
	s := f.summary()
	want := "bump(qits-12): 2 dependencies\n\n- go y v0 -> v1 (go.mod)\n- go z v0 -> v2 (go.mod)"
	if got := f.store("log", "-1", "--format=%B", *s.Commit); got != want {
		t.Fatalf("%q", got)
	}
	// A link in place of the body is no file.
	os.Remove(filepath.Join(out, BumpBody))
	if err := os.Symlink("/etc/passwd", filepath.Join(out, BumpBody)); err != nil {
		t.Fatal(err)
	}
	if code := f.commit(); code != 1 || !strings.Contains(f.stderr.String(), "bump-body.txt") {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	os.Remove(filepath.Join(out, BumpBody))
	f.write(out, BumpBody, "a\x00b")
	if code := f.commit(); code != 1 || !strings.Contains(f.stderr.String(), "no text") {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	os.Remove(filepath.Join(out, BumpBody))
	f.write(out, BumpApplied, "a\xffb\n")
	if code := f.commit(); code != 1 || !strings.Contains(f.stderr.String(), "no text") {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	if err := os.Chmod(out, 0); err == nil {
		defer os.Chmod(out, 0o755)
		if os.Getuid() != 0 {
			if code := f.commit(); code != 1 {
				t.Fatal("an unreadable output directory")
			}
		}
	}
}

// With no item in the newest subjects the subject names the platform.
func TestTheItemFallsBackToThePlatform(t *testing.T) {
	f := newFixture(t, "entity-diagram", []string{"docs/database/**"})
	repo, err := newRepo(t.TempDir(), filepath.Join(f.volume, "git"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.close()
	if got := itemOf(repo, strings.Repeat("d", 40)); got != "platform" {
		t.Fatal(got)
	}
	g := newFixture(t, "x", []string{"a"})
	gitserver.Git(t, g.work, "commit", "--quiet", "--allow-empty", "-m", "chore(qits-7, qits-8): two items")
	gitserver.Git(t, "", "--git-dir="+filepath.Join(g.volume, "git"), "fetch", "--quiet", g.work, "main")
	if got := itemOf(storeRepo(t, g), gitserver.Git(t, g.work, "rev-parse", "HEAD")); got != "qits-7" {
		t.Fatal(got)
	}
	gitserver.Git(t, g.work, "commit", "--quiet", "--allow-empty", "-m", "fix: no item")
	head := gitserver.Git(t, g.work, "rev-parse", "HEAD")
	gitserver.Git(t, "", "--git-dir="+filepath.Join(g.volume, "git"), "fetch", "--quiet", g.work, "main")
	if got := itemOf(storeRepo(t, g), head); got != "qits-7" {
		t.Fatal(got)
	}
}

func storeRepo(t *testing.T, f *fixture) *repo {
	t.Helper()
	x, err := newRepo(t.TempDir(), filepath.Join(f.volume, "git"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(x.close)
	return x
}

// What the environment hands the step is checked before git sees it.
func TestTheCommitEnvironment(t *testing.T) {
	for _, c := range []struct {
		name string
		set  map[string]string
		want string
	}{
		{"worktree", map[string]string{"QITS_WORKTREE": "/workspace/fold"}, "QITS_WORKTREE is no automation worktree"},
		{"unclean worktree", map[string]string{"QITS_WORKTREE": "/workspace/./auto/x"}, "QITS_WORKTREE is no automation worktree"},
		{"sha", map[string]string{"QITS_CI_SHA": "main"}, "QITS_CI_SHA no commit"},
		{"kind", map[string]string{EnvKind: "X;"}, "QITS_AUTOMATION_KIND is not an automation kind"},
		{"glob", map[string]string{EnvPaths: "../x"}, "no path glob of the worktree"},
		{"absolute glob", map[string]string{EnvPaths: "/etc/*"}, "no path glob of the worktree"},
		{"gitlink", map[string]string{EnvGitlinks: "a/b main"}, "no `<path> <commit>` line"},
		{"nothing", map[string]string{EnvPaths: "", EnvGitlinks: ""}, "name nothing the kind may commit"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, "entity-diagram", []string{"docs/**"})
			for k, v := range c.set {
				f.env[k] = v
			}
			if code := f.commit(); code != 2 || !strings.Contains(f.stderr.String(), c.want) {
				t.Fatalf("%d %s", code, f.stderr.String())
			}
		})
	}
	f := newFixture(t, "entity-diagram", []string{"docs/**"})
	os.RemoveAll(f.wt)
	if code := f.commit(); code != 1 || !strings.Contains(f.stderr.String(), "no directory") {
		t.Fatal(f.stderr.String())
	}
	f = newFixture(t, "entity-diagram", []string{"docs/**"})
	f.env["QITS_CI_SHA"] = strings.Repeat("e", 40)
	if code := f.commit(); code != 1 || !strings.Contains(f.stderr.String(), "lacks the fold") {
		t.Fatal(f.stderr.String())
	}
	f = newFixture(t, "entity-diagram", []string{"docs/**"})
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	if code := f.commit(); code != 1 {
		t.Fatal("no temporary directory")
	}
}

// The pack cannot be stored when the store has no pack directory.
func TestTheCommitIsStored(t *testing.T) {
	f := newFixture(t, "entity-diagram", []string{"docs/**"})
	f.write(f.wt, "docs/a", "a")
	os.RemoveAll(filepath.Join(f.volume, "git", "objects", "pack"))
	if code := f.commit(); code != 1 || !strings.Contains(f.stderr.String(), "could not be stored") {
		t.Fatal(f.stderr.String())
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

// readRaw refuses a diff line git never writes.
func TestReadRaw(t *testing.T) {
	if _, err := readRaw([]byte(":100644 100644 a b\x00p\x00")); err == nil {
		t.Fatal("a short line")
	}
}

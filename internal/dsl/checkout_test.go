package dsl

import (
	"bytes"
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
	"qits.wohlben.eu/qits-release-service/internal/testkit/steptmp"
)

// volume is a request's volume in a temporary directory: the rendered steps
// run with /workspace and their /tmp files moved under it.
type volume struct {
	t    *testing.T
	root string
	tmp  string
	srv  *gitserver.Server
	n    int
	mu   sync.Mutex
	// edits replace text in the rendered step, as a test's shorter waits.
	edits map[string]string
	// secretFiles hands the step its token as a runner with secretFiles
	// does (qits-3510): QITS_TOKEN and QITS_TOKEN_SUBJECT in 0400 files,
	// only their <KEY>_FILE in the environment.
	secretFiles bool
	// shell runs the steps, bash when it is not set; env goes to each, last.
	shell string
	env   []string
}

func newVolume(t *testing.T, srv *gitserver.Server) *volume {
	return &volume{t: t, root: t.TempDir(), tmp: t.TempDir(), srv: srv}
}

// run renders step and runs it as a step container would, with env (each
// /workspace in a value moved to the volume). It answers the output and
// the exit code.
func (v *volume) run(step PlanStep, env map[string]string) (string, int) {
	v.t.Helper()
	v.mu.Lock()
	v.n++
	tmp := filepath.Join(v.tmp, strconv.Itoa(v.n))
	v.mu.Unlock()
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		v.t.Fatal(err)
	}
	text := strings.ReplaceAll(Render(step), "/workspace", v.root)
	text = steptmp.Replace(text, "/tmp/qits-", tmp+"/qits-")
	for from, to := range v.edits {
		if !strings.Contains(text, from) {
			v.t.Fatalf("the step has no %q to edit", from)
		}
		text = strings.ReplaceAll(text, from, to)
	}
	cmd := exec.Command(cmp.Or(v.shell, "bash"), "-c", text)
	cmd.Env = append(gitserver.Env(v.t), "GIT_SSL_CAINFO="+v.srv.CAFile, "QITS_DOMAIN=example.org", "QITS_TOKEN="+gitserver.Token,
		"QITS_RETRY_DELAYS=0 0 0", RootEnv+"="+v.root)
	for k, val := range env {
		cmd.Env = append(cmd.Env, k+"="+strings.ReplaceAll(val, "/workspace", v.root))
	}
	cmd.Env = append(cmd.Env, v.env...)
	if v.secretFiles {
		cmd.Env = asSecretFiles(v.t, cmd.Env, filepath.Join(tmp, "shm"))
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		v.t.Fatal(err)
	}
	return out.String(), code
}

// asSecretFiles moves the token's variables of env into 0400 files in dir,
// as the runner does with secretFiles: the last value of each wins, and
// an empty one is no file.
func asSecretFiles(t *testing.T, env []string, dir string) []string {
	t.Helper()
	values := map[string]string{}
	var out []string
	for _, kv := range env {
		k, val, _ := strings.Cut(kv, "=")
		if k == "QITS_TOKEN" || k == "QITS_TOKEN_SUBJECT" {
			values[k] = val
			continue
		}
		out = append(out, kv)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for k, val := range values {
		if val == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, k), []byte(val), 0o400); err != nil {
			t.Fatal(err)
		}
		out = append(out, k+"_FILE="+filepath.Join(dir, k))
	}
	return out
}

// checkout runs the platform's checkout step for one worktree.
func (v *volume) checkout(url, branch, sha, worktree string) (string, int) {
	v.t.Helper()
	step := platformFileStep(Checkout, "checkout", "checkout.sh", checkoutTimeout)
	return v.run(step, map[string]string{"QITS_CI_REPOSITORY_URL": url, "QITS_CI_BRANCH": branch, "QITS_CI_SHA": sha, "QITS_WORKTREE": worktree})
}

func (v *volume) git(dir string, args ...string) string {
	v.t.Helper()
	return gitserver.Git(v.t, strings.ReplaceAll(dir, "/workspace", v.root), args...)
}

// looseObjects counts the store's objects, loose and packed.
func (v *volume) looseObjects() int {
	v.t.Helper()
	total := 0
	for _, line := range strings.Split(v.git("/workspace/git", "count-objects", "-v"), "\n") {
		for _, key := range []string{"count: ", "in-pack: "} {
			if n, ok := strings.CutPrefix(line, key); ok {
				c, _ := strconv.Atoi(n)
				total += c
			}
		}
	}
	return total
}

// noToken fails when the step's bearer is anywhere on the volume.
func (v *volume) noToken() {
	v.t.Helper()
	err := filepath.Walk(v.root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err == nil && bytes.Contains(b, []byte(gitserver.Token)) {
			v.t.Errorf("the token is in %s", p)
		}
		return nil
	})
	if err != nil {
		v.t.Fatal(err)
	}
}

// The first checkout of a request makes its object store, the only full
// download; a moved branch fetches only its new objects into that store and
// moves the worktree (qits-3960: TestAMovedWorktreeKeepsNothingTheOldCommitBuilt
// says what it keeps). git authenticates with
// the scoped helper, and the token lands nowhere on the volume and in no
// output. The release worktree of publish is checked out the same way.
func TestCheckoutMakesTheStoreOnceThenFetchesTheDelta(t *testing.T) {
	t.Parallel()
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	sha1 := repo.Commit("rel/x-rr-1/fold", "f", "1\n")
	v := newVolume(t, srv)

	out, code := v.checkout(repo.URL, "rel/x-rr-1/fold", sha1, "/workspace/fold")
	if code != 0 || !strings.Contains(out, "making the request's object store") {
		t.Fatalf("first checkout (%d):\n%s", code, out)
	}
	if got := v.git("/workspace/fold", "rev-parse", "HEAD"); got != sha1 {
		t.Fatalf("at %s, want %s", got, sha1)
	}
	if err := os.MkdirAll(v.root+"/fold/target", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v.root+"/fold/target/out", []byte("built"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := v.looseObjects()

	sha2 := repo.Commit("rel/x-rr-1/fold", "f", "2\n")
	out, code = v.checkout(repo.URL, "rel/x-rr-1/fold", sha2, "/workspace/fold")
	if code != 0 || strings.Contains(out, "making the request's object store") || !strings.Contains(out, "fetching only what the object store lacks") {
		t.Fatalf("second checkout (%d):\n%s", code, out)
	}
	if got := v.git("/workspace/fold", "rev-parse", "HEAD"); got != sha2 {
		t.Fatalf("at %s, want %s", got, sha2)
	}
	if _, err := os.Stat(v.root + "/fold/target/out"); !os.IsNotExist(err) {
		t.Fatalf("the old commit's build output is still there: %v", err)
	}
	// One commit, its tree and its file: nothing else came over the wire.
	if got := v.looseObjects() - before; got != 3 {
		t.Fatalf("the second checkout added %d objects, want 3", got)
	}
	for _, s := range srv.Served() {
		if strings.Contains(s.Path, gitserver.Token) {
			t.Fatalf("the token is in a URL: %s", s.Path)
		}
	}
	if strings.Contains(out, gitserver.Token) {
		t.Fatal("the token is in the output")
	}
	v.noToken()

	// The publish phase runs in a release worktree of its own, checked out
	// by the same checkout at the release commit: no git with a token runs
	// anywhere else.
	out, code = v.checkout(repo.URL, "rel/x-rr-1/fold", sha2, "/workspace/rel/2026.1208.1")
	if code != 0 || v.git("/workspace/rel/2026.1208.1", "rev-parse", "HEAD") != sha2 {
		t.Fatalf("release checkout (%d):\n%s", code, out)
	}
	v.noToken()
}

// An automation's worktree moved to the request's next fold (qits-3960):
// qsyss-rr-48's golden recordings ran a ReleaseIsolationTest compiled at an
// earlier fold, whose branch had left the request, from the target/ that
// worktree kept. A move to another commit keeps only the installed packages,
// which a dependency step skipped for an unchanged lockfile relies on; the
// old commit's build output, and an untracked file, go. A rerun at the same
// commit removes nothing. The fold's worktree moves by the same checkout.
func TestAMovedWorktreeKeepsNothingTheOldCommitBuilt(t *testing.T) {
	t.Parallel()
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	repo.Commit(fold, ".gitignore", "target/\nnode_modules/\nbuild/\n")
	repo.Commit(fold, "src/main/java/Service.java", "class Service {}\n")
	first := repo.Commit(fold, "src/test/java/ReleaseIsolationTest.java", "class ReleaseIsolationTest {}\n")
	v := newVolume(t, srv)
	wt := "/workspace/auto/golden-recordings-maven-92c795f8"
	at := func(p string) string { return filepath.Join(v.root, "auto/golden-recordings-maven-92c795f8", p) }

	if out, code := v.checkout(repo.URL, fold, first, wt); code != 0 {
		t.Fatalf("the first fold (%d):\n%s", code, out)
	}
	// What the first fold's run left: compiled classes, a test's class whose
	// source the next fold lacks, other build output, an untracked file, and
	// installed packages at the root and further down.
	built := []string{
		"target/classes/Service.class",
		"target/test-classes/ReleaseIsolationTest.class",
		"build/out.txt",
		"stray.txt",
	}
	installed := []string{"node_modules/x/package.json", "service/webui/node_modules/y/package.json"}
	for _, p := range append(append([]string{}, built...), installed...) {
		write(t, at(p), "from the first fold", 0o644)
	}

	// A rerun at the same commit keeps it all.
	if out, code := v.checkout(repo.URL, fold, first, wt); code != 0 || strings.Contains(out, "is removed") {
		t.Fatalf("a rerun at the same commit (%d):\n%s", code, out)
	}
	for _, p := range append(append([]string{}, built...), installed...) {
		if _, err := os.Stat(at(p)); err != nil {
			t.Fatalf("a rerun at the same commit removed %s: %v", p, err)
		}
	}

	// The next fold no longer has the test.
	second := repo.Remove(fold, "src/test/java/ReleaseIsolationTest.java")
	out, code := v.checkout(repo.URL, fold, second, wt)
	if code != 0 || !strings.Contains(out, "what the old commit built is removed") {
		t.Fatalf("the second fold (%d):\n%s", code, out)
	}
	if got := v.git(wt, "rev-parse", "HEAD"); got != second {
		t.Fatalf("at %s, want %s", got, second)
	}
	for _, p := range append(built, "src/test/java/ReleaseIsolationTest.java", "target", "build") {
		if _, err := os.Stat(at(p)); !os.IsNotExist(err) {
			t.Errorf("%s of the first fold is still in the worktree: %v", p, err)
		}
	}
	for _, p := range installed {
		if _, err := os.Stat(at(p)); err != nil {
			t.Errorf("the installed package %s went: %v", p, err)
		}
	}
	if _, err := os.Stat(at("src/main/java/Service.java")); err != nil {
		t.Fatal("a file the fold tracks went: ", err)
	}
	if status := v.git(wt, "status", "--porcelain", "--ignored"); status != "!! node_modules/\n!! service/" && status != "!! node_modules/\n!! service/webui/node_modules/" {
		t.Fatalf("the worktree holds more than its commit and its packages:\n%s", status)
	}
}

// A branch that moved past the commit asked for still checks out that
// commit; one the githost no longer has fails with a reason.
func TestCheckoutOfACommitTheBranchLeft(t *testing.T) {
	t.Parallel()
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	old := repo.Commit("ticket/qits-1", "f", "1\n")
	repo.Commit("ticket/qits-1", "f", "2\n")
	v := newVolume(t, srv)
	out, code := v.checkout(repo.URL, "ticket/qits-1", old, "/workspace/src/ticket-qits-1-0a1b2c3d")
	if code != 0 || v.git("/workspace/src/ticket-qits-1-0a1b2c3d", "rev-parse", "HEAD") != old {
		t.Fatalf("(%d):\n%s", code, out)
	}
	out, code = v.checkout(repo.URL, "ticket/qits-1", strings.Repeat("ab", 20), "/workspace/src/ticket-qits-1-0a1b2c3d")
	if code == 0 || !strings.Contains(out, "no longer has") {
		t.Fatalf("a commit nobody has (%d):\n%s", code, out)
	}
}

// A worktree directory that holds files but is no worktree is made anew.
func TestCheckoutReplacesAStrayDirectory(t *testing.T) {
	t.Parallel()
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	sha := repo.Commit("main", "f", "1\n")
	v := newVolume(t, srv)
	if err := os.MkdirAll(v.root+"/src/main-1/junk", 0o755); err != nil {
		t.Fatal(err)
	}
	out, code := v.checkout(repo.URL, "main", sha, "/workspace/src/main-1")
	if code != 0 || !strings.Contains(out, "made anew") || v.git("/workspace/src/main-1", "rev-parse", "HEAD") != sha {
		t.Fatalf("(%d):\n%s", code, out)
	}
}

// Every branch, commit, worktree and address that reaches the checkout is
// checked before git or the shell does anything with it: a hostile value
// stops the step with a reason, runs nothing it carries, and asks the
// githost nothing.
func TestCheckoutRefusesHostileInputs(t *testing.T) {
	t.Parallel()
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	sha := repo.Commit("main", "f", "1\n")
	v := newVolume(t, srv)
	pwned := filepath.Join(t.TempDir(), "pwned")
	good := map[string]string{"QITS_CI_REPOSITORY_URL": repo.URL, "QITS_CI_BRANCH": "main", "QITS_CI_SHA": sha, "QITS_WORKTREE": "/workspace/src/main-1"}
	touch := "touch " + pwned
	hostile := map[string][]string{
		"QITS_CI_BRANCH": {"--upload-pack=" + touch, "x;" + touch, "$(" + touch + ")", "`" + touch + "`", "a\nb", "../x", "a..b",
			"-x", "a/.x", ".x", "x.lock", "x.lock/y", "a//b", "a b", "x/", "x.", "", "refs/heads/x:refs/heads/y", "a@{1}", "ä",
			strings.Repeat("a", 256)},
		"QITS_CI_SHA": {"HEAD", "$(" + touch + ")", "abc", strings.Repeat("a", 41), strings.ToUpper(sha), sha + ";" + touch, "--all", ""},
		"QITS_WORKTREE": {"/workspace/src/../../tmp", "/workspace/src/a/../../x", "/workspace/src/a/b", "/etc", "/workspace/src/.x",
			"/workspace/auto/a;" + touch, "/workspace/src/", "/workspace/git", "/workspace/fold/x", "/workspace/src/a b", "relative", ""},
		"QITS_CI_REPOSITORY_URL": {"https://127.0.0.1/x;" + touch, "https://127.0.0.1/x$(" + touch + ")", "ext::sh -c " + touch,
			"file:///etc", "https://user@127.0.0.1/x", repo.URL + "/../x", "--upload-pack=" + touch, "https://127.0.0.1/x?y=1",
			"http://127.0.0.1/x", "https://", "https://127.0.0.1/a//b", ""},
	}
	served := len(srv.Served())
	for name, values := range hostile {
		for _, bad := range values {
			env := map[string]string{}
			for k, val := range good {
				env[k] = val
			}
			env[name] = bad
			out, code := v.checkout(env["QITS_CI_REPOSITORY_URL"], env["QITS_CI_BRANCH"], env["QITS_CI_SHA"], env["QITS_WORKTREE"])
			if code == 0 || !strings.Contains(out, "qits-release: ") && !strings.Contains(out, "this step was told no") {
				t.Errorf("%s=%q ran (%d):\n%s", name, bad, code, out)
			}
			if _, err := os.Stat(pwned); err == nil {
				t.Fatalf("%s=%q ran what it carried", name, bad)
			}
		}
	}
	if got := len(srv.Served()); got != served {
		t.Fatalf("hostile inputs reached the githost: %d requests", got-served)
	}
	// The prologue made the stores and the good worktree's directory, empty;
	// no step made the object store.
	var made []string
	_ = filepath.Walk(v.root, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			made = append(made, p)
		}
		return err
	})
	if _, err := os.Stat(v.root + "/git"); err == nil || len(made) > 0 {
		t.Fatalf("the hostile steps left files: %v", made)
	}
	// The good inputs still check out.
	if out, code := v.checkout(good["QITS_CI_REPOSITORY_URL"], good["QITS_CI_BRANCH"], good["QITS_CI_SHA"], good["QITS_WORKTREE"]); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
}

// Two automations check out the fold into worktrees of their own at the
// same time, from the one object store, and then write at the same time:
// neither sees the other's files, and both share the fold's history.
func TestTwoAutomationsRunAtTheSameTime(t *testing.T) {
	t.Parallel()
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	sha := repo.Commit("rel/x-rr-1/fold", "f", "1\n")
	v := newVolume(t, srv)
	worktrees := []string{"/workspace/auto/version-bump-0a1b2c3d", "/workspace/auto/screenshots-4e5f6a7b"}
	for round := range 3 {
		var wg sync.WaitGroup
		outs := make([]string, len(worktrees))
		codes := make([]int, len(worktrees))
		for i, wt := range worktrees {
			wg.Add(1)
			go func() {
				defer wg.Done()
				outs[i], codes[i] = v.checkout(repo.URL, "rel/x-rr-1/fold", sha, wt)
			}()
		}
		wg.Wait()
		for i := range worktrees {
			if codes[i] != 0 {
				t.Fatalf("round %d, %s (%d):\n%s", round, worktrees[i], codes[i], outs[i])
			}
		}
		for i, wt := range worktrees {
			wg.Add(1)
			go func() {
				defer wg.Done()
				step := PlanStep{Phase: Build, Owner: OwnerPlatform, Name: "write", Script: fmt.Sprintf(
					"for n in 1 2 3 4 5; do echo %d > own-%d-$n.txt; echo changed-%d >> f; done", round, i, i)}
				outs[i], codes[i] = v.run(step, map[string]string{"QITS_WORKTREE": wt})
			}()
		}
		wg.Wait()
		for i, wt := range worktrees {
			if codes[i] != 0 {
				t.Fatalf("write in %s (%d):\n%s", wt, codes[i], outs[i])
			}
			status := v.git(wt, "status", "--porcelain", "--untracked-files=all")
			other := 1 - i
			if strings.Contains(status, fmt.Sprintf("own-%d-", other)) || !strings.Contains(status, fmt.Sprintf("own-%d-5.txt", i)) {
				t.Fatalf("round %d, %s sees:\n%s", round, wt, status)
			}
			b, err := os.ReadFile(strings.ReplaceAll(wt, "/workspace", v.root) + "/f")
			if err != nil || strings.Contains(string(b), fmt.Sprintf("changed-%d", other)) {
				t.Fatalf("round %d, %s's f holds the other's writes: %q", round, wt, b)
			}
			if v.git(wt, "rev-parse", "HEAD") != sha {
				t.Fatalf("%s is not at the fold", wt)
			}
		}
	}
	if !strings.Contains(v.git("/workspace/git", "worktree", "list"), "version-bump") {
		t.Fatal("the store does not know the worktrees")
	}
}

func write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

// A githost that answers 503 for a while (a redeploy) is fetched from
// again, within the bound; a repository that is not there is not.
func TestCheckoutOutlastsAGithostRedeploy(t *testing.T) {
	t.Parallel()
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	sha := repo.Commit("main", "f", "1\n")
	v := newVolume(t, srv)
	srv.Unavailable(2)
	out, code := v.checkout(repo.URL, "main", sha, "/workspace/fold")
	if code != 0 || !strings.Contains(out, "a transient network error; trying again") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	srv.Unavailable(100)
	out, code = v.checkout(repo.URL, "main", strings.Repeat("ab", 20), "/workspace/fold")
	if code == 0 || strings.Count(out, "trying again") != 3 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	srv.Unavailable(0)
	out, code = newVolume(t, srv).checkout(srv.URL+"/git/qits/nothing", "main", sha, "/workspace/fold")
	if code == 0 || strings.Contains(out, "trying again") {
		t.Fatalf("(%d):\n%s", code, out)
	}
}
func appendTo(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
}

// The runner makes the request's git/ directory, empty, when it makes a
// lease that mounts it read-only (qits-3510). The checkout, in the
// preparer, still makes and writes the store there, at once: the empty
// directory is no store and no lock, and the lock lives under state/. The
// token comes from its file, as a runner with secretFiles hands it.
func TestCheckoutMakesTheStoreInAnEmptyGitDirectoryAtOnce(t *testing.T) {
	t.Parallel()
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	sha := repo.Commit("rel/x-rr-1/fold", "f", "1\n")
	v := newVolume(t, srv)
	v.secretFiles = true
	if err := os.Mkdir(v.root+"/git", 0o755); err != nil {
		t.Fatal(err)
	}
	// A wait would be a second at least; none is allowed.
	v.edits = map[string]string{"sleep 1\n": "echo qits-test: waited; sleep 1\n"}
	start := time.Now()
	out, code := v.checkout(repo.URL, "rel/x-rr-1/fold", sha, "/workspace/fold")
	if code != 0 || !strings.Contains(out, "making the request's object store") || strings.Contains(out, "qits-test: waited") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if time.Since(start) > 20*time.Second {
		t.Fatalf("the checkout took %s", time.Since(start))
	}
	if got := v.git("/workspace/fold", "rev-parse", "HEAD"); got != sha {
		t.Fatalf("at %s, want %s", got, sha)
	}
	if _, err := os.Stat(v.root + "/git/HEAD"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(v.root + "/state/git-store.lock"); !os.IsNotExist(err) {
		t.Fatalf("the store's lock is left: %v", err)
	}
	if strings.Contains(out, gitserver.Token) {
		t.Fatal("the token is in the output")
	}
	v.noToken()
}

// A lock a killed checkout left under state/ is waited out once, then the
// store is made all the same and the lock removed.
func TestCheckoutOutwaitsAStaleStoreLock(t *testing.T) {
	t.Parallel()
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	sha := repo.Commit("rel/x-rr-1/fold", "f", "1\n")
	v := newVolume(t, srv)
	if err := os.MkdirAll(v.root+"/state/git-store.lock", 0o755); err != nil {
		t.Fatal(err)
	}
	v.edits = map[string]string{`"$n" -lt 30`: `"$n" -lt 1`, `"$n" -ge 30`: `"$n" -ge 1`}
	out, code := v.checkout(repo.URL, "rel/x-rr-1/fold", sha, "/workspace/fold")
	if code != 0 || !strings.Contains(out, "left the store's lock behind") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if got := v.git("/workspace/fold", "rev-parse", "HEAD"); got != sha {
		t.Fatalf("at %s, want %s", got, sha)
	}
	if _, err := os.Stat(v.root + "/state/git-store.lock"); !os.IsNotExist(err) {
		t.Fatalf("the store's lock is left: %v", err)
	}
}

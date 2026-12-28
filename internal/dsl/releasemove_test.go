package dsl

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// A release's move (qits-4251) puts the fold's directory at the release
// commit in place and leaves nothing the fold's build made, in a submodule
// too, but the installed packages: also when the release is tagged on the
// fold, where the checkout itself removes nothing. rel/<version> names the
// directory. The submodule's own repository is not trusted.
func TestAReleaseMovesItsFoldsWorktreeInPlace(t *testing.T) {
	t.Parallel()
	p := newProject(t)
	sub := SubmoduleStep("service/webui", "webui", "id-webui", p.pin)
	if out, code := p.sub(sub, nil); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	at := func(rel string) string { return filepath.Join(p.v.root, "fold", rel) }
	built := func() {
		t.Helper()
		for _, f := range []string{"target/app.jar", "service/webui/dist/main.js"} {
			write(t, at(f), "stamped with the fold", 0o644)
		}
		write(t, at("node_modules/x/package.json"), "installed", 0o644)
		write(t, at("service/webui/node_modules/x/package.json"), "installed", 0o644)
		write(t, at("service/webui/package.json"), "changed by the build", 0o644)
		// A filter and a hook the repository's code left there: run by git
		// in the preparer, either would be code of the repository's.
		write(t, at("service/webui/.git/hooks/post-checkout"), "#!/bin/sh\ntouch '"+p.v.root+"/ran'\n", 0o755)
		appendTo(t, at("service/webui/.git/config"), "[core]\n\tfsmonitor = touch "+p.v.root+"/ran\n")
	}
	checkout := platformFileStep(Checkout, CheckoutStepName, "checkout.sh", checkoutTimeout)
	step, ok := ReleaseMoveStep([]PlanStep{checkout, sub, {Phase: Dependencies, Name: "fetch"}})
	if !ok || step.Name != ReleaseMoveStepName || !IsCheckout(string(step.Phase), step.Name, string(step.Owner)) {
		t.Fatalf("%+v", step)
	}
	move := func(sha string) (string, int) {
		return p.v.run(step, map[string]string{"QITS_CI_REPOSITORY_URL": p.super.URL, "QITS_CI_BRANCH": fold, "QITS_CI_SHA": sha,
			"QITS_WORKTREE": "/workspace/fold", "QITS_VERSION": "2026.1221.1"})
	}
	clean := func(sha string) {
		t.Helper()
		if got := p.v.git("/workspace/fold", "rev-parse", "HEAD"); got != sha {
			t.Fatalf("at %s, not %s", got, sha)
		}
		for _, f := range []string{"target", "service/webui/dist"} {
			if _, err := os.Stat(at(f)); !os.IsNotExist(err) {
				t.Errorf("the fold's %s is still there: %v", f, err)
			}
		}
		for _, f := range []string{"node_modules/x/package.json", "service/webui/node_modules/x/package.json"} {
			if _, err := os.Stat(at(f)); err != nil {
				t.Errorf("an installed package went: %v", err)
			}
		}
		if b, _ := os.ReadFile(at("service/webui/package.json")); string(b) != "{}\n" {
			t.Errorf("the submodule's file is as the build left it: %q", b)
		}
		if _, err := os.Stat(filepath.Join(p.v.root, "ran")); !os.IsNotExist(err) {
			t.Error("the submodule's own configuration ran code")
		}
		a, err1 := os.Stat(at("."))
		b, err2 := os.Stat(filepath.Join(p.v.root, "rel/2026.1221.1"))
		if err1 != nil || err2 != nil || !os.SameFile(a, b) {
			t.Errorf("rel/<version> is not the fold's directory: %v %v", err1, err2)
		}
	}
	built()
	if out, code := move(p.sha); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	clean(p.sha)

	built()
	next := p.super.Commit(fold, "VERSION", "2026.1221.1\n")
	if out, code := move(next); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	clean(next)
	p.v.noToken()

	// A volume held anew holds nothing: the move checks out, and the
	// submodule is left to its own step.
	if err := os.RemoveAll(p.v.root); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(p.v.root, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, code := move(next); code != 0 || !strings.Contains(out, "is lent to the release") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if out, code := p.sub(sub, nil); code != 0 || p.v.git("/workspace/fold/service/webui", "rev-parse", "HEAD") != p.pin {
		t.Fatalf("(%d):\n%s", code, out)
	}

	if _, ok := ReleaseMoveStep([]PlanStep{sub}); ok {
		t.Error("a plan with no checkout has a move")
	}
}

// The move does not run through a link in place of the worktree.
func TestAReleaseMoveRefusesALink(t *testing.T) {
	t.Parallel()
	p := newProject(t)
	other := t.TempDir()
	write(t, filepath.Join(other, "theirs"), "x", 0o644)
	if err := os.RemoveAll(filepath.Join(p.v.root, "fold")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(p.v.root, "fold")); err != nil {
		t.Fatal(err)
	}
	step, _ := ReleaseMoveStep([]PlanStep{platformFileStep(Checkout, CheckoutStepName, "checkout.sh", checkoutTimeout)})
	out, code := p.v.run(step, map[string]string{"QITS_CI_REPOSITORY_URL": p.super.URL, "QITS_CI_BRANCH": fold, "QITS_CI_SHA": p.sha,
		"QITS_WORKTREE": "/workspace/fold", "QITS_VERSION": "2026.1221.1"})
	if _, err := os.Stat(filepath.Join(other, "theirs")); code == 0 || err != nil || !strings.Contains(out, "is a link") {
		t.Fatalf("(%d) %v:\n%s", code, err, out)
	}
}

// moveStep is the release's move with the submodules of steps.
func moveStep(t *testing.T, subs ...PlanStep) PlanStep {
	t.Helper()
	step, ok := ReleaseMoveStep(append([]PlanStep{platformFileStep(Checkout, CheckoutStepName, "checkout.sh", checkoutTimeout)}, subs...))
	if !ok {
		t.Fatal("no move")
	}
	return step
}

// moved runs step on the fold's worktree at sha.
func (p *project) moved(step PlanStep, sha string, env map[string]string) (string, int) {
	p.v.t.Helper()
	all := map[string]string{"QITS_CI_REPOSITORY_URL": p.super.URL, "QITS_CI_BRANCH": fold, "QITS_CI_SHA": sha,
		"QITS_WORKTREE": "/workspace/fold", "QITS_VERSION": "2026.1221.1"}
	for k, v := range env {
		all[k] = v
	}
	return p.v.run(step, all)
}

// git learns nothing from a .git the fold's build could write (qits-4251):
// neither the release's move nor the checkout of a fold that moves again
// runs the command a repository there names. The .git is again the file the
// checkout wrote, and the installed packages stay.
func TestNoCheckoutTrustsAWorktreesGitFile(t *testing.T) {
	t.Parallel()
	plant := map[string]func(t *testing.T, git, evil string) error{
		"a file":      func(t *testing.T, git, evil string) error { write(t, git, "gitdir: "+evil+"\n", 0o644); return nil },
		"a link":      func(_ *testing.T, git, evil string) error { return os.Symlink(evil, git) },
		"a directory": func(_ *testing.T, git, evil string) error { return os.Rename(evil, git) },
		"nothing":     func(*testing.T, string, string) error { return nil },
	}
	for name, put := range plant {
		for _, again := range []bool{false, true} { // the fold moves again, or the release's move
			t.Run(strings.ReplaceAll(name, " ", "-")+map[bool]string{true: "/fold", false: "/release"}[again], func(t *testing.T) {
				p := newProject(t)
				wt := filepath.Join(p.v.root, "fold")
				ran := filepath.Join(p.v.root, "ran")
				was, err := os.ReadFile(filepath.Join(wt, ".git"))
				if err != nil {
					t.Fatal(err)
				}
				evil := filepath.Join(p.v.root, "evil")
				p.v.git("/workspace", "init", "--quiet", "--bare", evil)
				write(t, filepath.Join(evil, "objects/info/alternates"), p.v.root+"/git/objects\n", 0o644)
				write(t, filepath.Join(evil, "HEAD"), p.sha+"\n", 0o644)
				write(t, filepath.Join(evil, "config"), "[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tfsmonitor = \"touch "+ran+"; false\"\n", 0o644)
				if err := os.Remove(filepath.Join(wt, ".git")); err != nil {
					t.Fatal(err)
				}
				if err := put(t, filepath.Join(wt, ".git"), evil); err != nil {
					t.Fatal(err)
				}
				write(t, filepath.Join(wt, "node_modules/x/index.js"), "installed", 0o644)
				step, sha := moveStep(t), p.super.Commit(fold, "VERSION", "2\n")
				if again {
					step = platformFileStep(Checkout, CheckoutStepName, "checkout.sh", checkoutTimeout)
				}
				out, code := p.moved(step, sha, nil)
				if _, err := os.Stat(ran); err == nil {
					t.Errorf("a command the build named ran:\n%s", out)
				}
				if code != 0 || p.v.git("/workspace/fold", "rev-parse", "HEAD") != sha {
					t.Fatalf("(%d):\n%s", code, out)
				}
				if now, err := os.ReadFile(filepath.Join(wt, ".git")); err != nil || strings.TrimSpace(string(now)) != strings.TrimSpace(string(was)) {
					t.Errorf(".git is %q, was %q (%v)", now, was, err)
				}
				if _, err := os.Stat(filepath.Join(wt, "node_modules/x/index.js")); err != nil {
					t.Error(err)
				}
			})
		}
	}
}

// Only the packages a dependency step installed stay: a node_modules inside
// build output is output, and what tools cache in an installed one goes.
func TestAReleaseMoveKeepsOnlyInstalledPackages(t *testing.T) {
	t.Parallel()
	p := newProject(t)
	p.super.Commit(fold, "packages/a/package.json", "{}\n")
	sha := p.super.Commit(fold, ".gitignore", "target/\nnode_modules/\n")
	if out, code := p.v.checkout(p.super.URL, fold, sha, "/workspace/fold"); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	at := func(rel string) string { return filepath.Join(p.v.root, "fold", rel) }
	stay := []string{"node_modules/x/index.js", "packages/a/node_modules/y/index.js"}
	gone := []string{"target/classes/node_modules/z/index.js", "stray/node_modules/z/index.js", "node_modules/.cache/c", "packages/a/node_modules/.vite/c"}
	for _, f := range append(append([]string{}, stay...), gone...) {
		write(t, at(f), "x", 0o644)
	}
	if out, code := p.moved(moveStep(t), sha, nil); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	for _, f := range stay {
		if _, err := os.Stat(at(f)); err != nil {
			t.Error(err)
		}
	}
	for _, f := range gone {
		if _, err := os.Stat(at(f)); !os.IsNotExist(err) {
			t.Errorf("%s stayed: %v", f, err)
		}
	}
}

// A submodule that does not hold its pin any more is removed: its own step
// checks it out again, or, where the release kept that step from its fold,
// the move ends with NotPreparedExit. Nothing outside it is touched.
func TestAReleaseMoveRemovesABrokenSubmodule(t *testing.T) {
	t.Parallel()
	for name, brk := range map[string]func(p *project, dir, other string) error{
		"no git directory": func(_ *project, dir, _ string) error { return os.RemoveAll(filepath.Join(dir, ".git")) },
		"no objects": func(_ *project, dir, _ string) error {
			return os.RemoveAll(filepath.Join(dir, ".git/objects"))
		},
		"a linked git directory": func(_ *project, dir, other string) error {
			if err := os.Rename(filepath.Join(dir, ".git"), filepath.Join(other, "git")); err != nil {
				return err
			}
			return os.Symlink(filepath.Join(other, "git"), filepath.Join(dir, ".git"))
		},
	} {
		for _, kept := range []bool{false, true} {
			t.Run(strings.ReplaceAll(name, " ", "-")+map[bool]string{true: "/kept", false: "/planned"}[kept], func(t *testing.T) {
				p := newProject(t)
				sub := SubmoduleStep("service/webui", "webui", "id-webui", p.pin)
				if out, code := p.sub(sub, nil); code != 0 {
					t.Fatalf("(%d):\n%s", code, out)
				}
				dir, other := filepath.Join(p.v.root, "fold/service/webui"), t.TempDir()
				write(t, filepath.Join(other, "theirs"), "x", 0o644)
				write(t, filepath.Join(dir, "dist/main.js"), "built", 0o644)
				if err := brk(p, dir, other); err != nil {
					t.Fatal(err)
				}
				env, want := map[string]string{}, 0
				if kept {
					env[SubmodulesKeptEnv], want = "1", NotPreparedExit
				}
				if out, code := p.moved(moveStep(t, sub), p.sha, env); code != want {
					t.Fatalf("(%d):\n%s", code, out)
				}
				if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
					t.Fatalf("%v %v", left, err)
				}
				if _, err := os.Stat(filepath.Join(other, "theirs")); err != nil {
					t.Fatal(err)
				}
				if out, code := p.sub(sub, nil); code != 0 || p.v.git("/workspace/fold/service/webui", "status", "--porcelain") != "" {
					t.Fatalf("(%d):\n%s", code, out)
				}
			})
		}
	}
}

// A submodule of a submodule is moved the same way, from its own objects.
func TestAReleaseMovesNestedSubmodules(t *testing.T) {
	t.Parallel()
	p := newProject(t)
	lib := p.srv.Repo(t, "qits", "lib")
	libToken := gitserver.Token + "-lib"
	p.srv.Bind(libToken, "qits", "lib")
	libPin := lib.Commit("main", "lib.txt", "lib\n")
	p.webui.Commit("main", ".gitmodules", "[submodule \"lib\"]\n\tpath = vendor/lib\n\turl = ../lib.git\n")
	pin := p.webui.Gitlink("main", "vendor/lib", libPin)
	sha := p.super.Gitlink(fold, "service/webui", pin)
	outer := SubmoduleStep("service/webui", "webui", "id-webui", pin)
	inner := SubmoduleStep("service/webui/vendor/lib", "lib", "id-lib", libPin)
	if out, code := p.v.checkout(p.super.URL, fold, sha, "/workspace/fold"); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if out, code := p.sub(outer, nil); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if out, code := p.sub(inner, map[string]string{"QITS_TOKEN": libToken}); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	at := filepath.Join(p.v.root, "fold/service/webui/vendor/lib")
	write(t, filepath.Join(at, "lib.txt"), "changed", 0o644)
	write(t, filepath.Join(at, "out/x"), "built", 0o644)
	if out, code := p.moved(moveStep(t, outer, inner), sha, map[string]string{SubmodulesKeptEnv: "1"}); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if status := p.v.git("/workspace/fold", "status", "--porcelain"); status != "" {
		t.Fatalf("not clean: %s", status)
	}
	if b, _ := os.ReadFile(filepath.Join(at, "lib.txt")); string(b) != "lib\n" {
		t.Fatalf("%q", b)
	}
	if _, err := os.Stat(filepath.Join(at, "out")); !os.IsNotExist(err) {
		t.Fatalf("the nested submodule's build output is still there: %v", err)
	}
}

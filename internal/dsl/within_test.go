package dsl

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// snapshot is every name under dir, with what a file or a link holds.
func snapshot(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	mustDo(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		switch {
		case d.Type() == fs.ModeSymlink:
			to, err := os.Readlink(p)
			out = append(out, rel+" -> "+to)
			return err
		case d.IsDir():
			out = append(out, rel+"/")
			return nil
		}
		b, err := os.ReadFile(p)
		out = append(out, rel+" = "+string(b))
		return err
	}))
	return out
}

// swapBefore puts a program in front of tool on the steps' PATH: right
// before the first call of tool whose arguments hold arg, the test puts a
// link to target in place of dir, as a process left by a build may at any
// time, and tool then runs as it was called. The program waits on a pipe
// it only reads: the kernel may hold it from writing. It answers whether
// the swap happened.
func swapBefore(t *testing.T, v *volume, tool, arg, dir, target string) func() bool {
	t.Helper()
	bin := t.TempDir()
	pipe, done := bin+"/pipe", bin+"/done"
	real, err := exec.LookPath(tool)
	mustDo(t, err)
	mustDo(t, syscall.Mkfifo(pipe, 0o600))
	write(t, bin+"/"+tool, "#!/bin/sh\ncase \" $* \" in\n*"+shellQuote(arg)+"*)\n"+
		"  if [ ! -e '"+done+"' ] && [ -d '"+dir+"' ]; then read -r _ < '"+pipe+"'; fi ;;\nesac\n"+
		"exec "+real+" \"$@\"\n", 0o755)
	v.env = append(v.env, "PATH="+bin+":/usr/local/bin:/usr/bin:/bin")
	swapped := make(chan error, 1)
	go func() {
		w, err := os.OpenFile(pipe, os.O_WRONLY, 0) // once the program reads
		if _, gone := os.Stat(dir); err == nil && gone == nil {
			if err = os.Rename(dir, dir+".aside"); err == nil {
				err = os.Symlink(target, dir)
			}
			swapped <- err
			_ = os.WriteFile(done, nil, 0o600)
		}
		_, _ = w.WriteString("on\n")
		_ = w.Close()
	}()
	return func() bool {
		select {
		case err := <-swapped:
			mustDo(t, err)
			return true
		default:
			// Nothing read the pipe: let the goroutine go.
			mustDo(t, os.RemoveAll(dir))
			if r, err := os.OpenFile(pipe, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil {
				time.Sleep(50 * time.Millisecond)
				_ = r.Close()
			}
			return false
		}
	}
}

// neighbour is another request's directory beside the volume, laid out as
// p's own: its worktree with the build's output, its release and its lock.
func neighbour(t *testing.T, p *project) string {
	t.Helper()
	other := filepath.Join(filepath.Dir(p.v.root), "rel-other")
	for _, f := range []string{"fold/a/f", "fold/a/out/x", "fold/stray/x", "fold/service/webui/package.json", "fold/service/webui/dist/x",
		"fold/service/webui/.git/HEAD", "fold/service/webui/.git/objects/info/x", "rel/2026.1221.1/f", "state/deps/x"} {
		write(t, other+"/"+f, "theirs\n", 0o644)
	}
	mustDo(t, os.MkdirAll(other+"/state/git-store.lock", 0o755))
	mustDo(t, os.MkdirAll(other+"/empty", 0o755))
	return other
}

// qits-4252: a directory of the worktree is swapped for a link to another
// request's while the platform's checkout, a submodule's step or a
// release's move works on it. Wherever the swap hits, nothing is written or
// deleted in the other request's directory.
func TestASwappedDirectoryLeadsNoCheckoutIntoAnotherRequest(t *testing.T) {
	type c struct {
		name, step string // the step that runs
		tool, arg  string // the call the swap comes right before
		dir, to    string // the directory swapped, and the other request's it then leads to
	}
	for _, c := range []c{
		{"the store's lock", "first", "rmdir", "git-store.lock", "state", "state"},
		{"the first checkout", "first", "git", " worktree add ", "fold", "empty"},
		{"a stray worktree", "stray", "rm", "/fold", "auto", ""},
		{"the move to the commit", "checkout", "git", " checkout ", "fold", "fold"},
		{"the cleaning", "checkout", "git", " clean ", "fold", "fold"},
		{"the .git file", "gitfile", "rm", "/.git", "fold/", "fold/service/webui"},
		{"a release's move", "release", "git", " checkout ", "fold", "fold"},
		{"a release's cleaning", "release-same", "rm", "/out", "fold/a", "fold/a"},
		{"a release's cleaning of the worktree", "release-same", "rm", "/stray", "fold", "fold"},
		{"a release's earlier directory", "release", "rm", "/2026.1221.1", "rel", "rel"},
		{"a release's name", "release", "ln", "2026.1221.1", "rel", "empty"},
		{"a submodule's old .git", "submodule", "rm", "/.git", "fold/service/webui", "fold/service/webui"},
		{"a submodule's parent", "submodule", "rm", "/.git", "fold/service", "fold/service"},
		{"a submodule's new .git", "submodule", "git", " init --quiet --template", "fold/service/webui", "empty"},
		{"a submodule's cleaning", "submodule", "git", " clean ", "fold/service/webui", "fold/service/webui"},
		{"a release's submodule's links", "release-submodule", "find", "-delete", "fold/service/webui/.git", "fold/service/webui/.git"},
		{"a release's submodule's borrowing", "release-submodule", "rm", "/info", "fold/service/webui/.git", "fold/service/webui/.git"},
		{"a broken submodule", "broken-submodule", "rm", "/webui", "fold/service", "fold/service"},
	} {
		for _, shell := range shells {
			if shell == "dash" && strings.Contains(c.step, "submodule") {
				continue // its second half is bash's own: declare -f
			}
			t.Run(shell+"/"+strings.ReplaceAll(c.name, " ", "-"), func(t *testing.T) {
				t.Parallel()
				p := newProjectIn(t, filepath.Join(physicalTemp(t), "rel-mine"))
				sub := SubmoduleStep("service/webui", "webui", "id-webui", p.pin)
				p.super.Commit(fold, "a/f", "1\n")
				first := p.super.Commit(fold, ".gitignore", "out/\n")
				if c.step != "first" && c.step != "stray" {
					if out, code := p.v.checkout(p.super.URL, fold, first, "/workspace/fold"); code != 0 {
						t.Fatalf("(%d):\n%s", code, out)
					}
					if out, code := p.sub(sub, nil); code != 0 {
						t.Fatalf("(%d):\n%s", code, out)
					}
				}
				root := p.v.root
				p.v.shell = shell
				if c.step != "first" {
					for _, f := range []string{"fold/a/out/x", "fold/stray/x", "rel/2026.1221.1/f", "auto/fold/x"} {
						write(t, root+"/"+f, "ours\n", 0o644)
					}
				} else {
					mustDo(t, os.RemoveAll(root))
					mustDo(t, os.MkdirAll(root+"/state", 0o755))
				}
				other := neighbour(t, p)
				if c.step == "stray" {
					write(t, other+"/fold/x", "theirs\n", 0o644)
				}
				next := p.super.Commit(fold, "a/f", "2\n")
				if c.step == "gitfile" {
					write(t, root+"/fold/.git", "gitdir: /nowhere\n", 0o644)
				}
				if c.step == "broken-submodule" {
					mustDo(t, os.RemoveAll(root+"/fold/service/webui/.git/objects"))
				}
				if c.name == "a submodule's cleaning" {
					// The other request built the same repository: a git directory that works.
					mustDo(t, os.RemoveAll(other+"/fold/service/webui/.git"))
					mustDo(t, exec.Command("cp", "-a", root+"/fold/service/webui/.git", other+"/fold/service/webui/.git").Run())
				}
				before := snapshot(t, other)
				swapped := swapBefore(t, p.v, c.tool, c.arg, root+"/"+strings.TrimSuffix(c.dir, "/"), other+"/"+c.to)
				var out string
				switch c.step {
				case "first", "checkout", "gitfile":
					out, _ = p.v.checkout(p.super.URL, fold, next, "/workspace/fold")
				case "stray":
					out, _ = p.v.checkout(p.super.URL, fold, next, "/workspace/auto/fold")
				case "release":
					out, _ = p.moved(moveStep(t), next, nil)
				case "release-same": // the checkout moves nothing, and cleans nothing
					out, _ = p.moved(moveStep(t), first, nil)
				case "submodule":
					out, _ = p.sub(SubmoduleStep("service/webui", "webui", "id-webui", p.webui.Commit("main", "src.ts", "1\n")), nil)
				default:
					out, _ = p.moved(moveStep(t, sub), next, nil)
				}
				if !swapped() {
					t.Fatalf("nothing was swapped:\n%s", out)
				}
				if after := snapshot(t, other); !slices.Equal(before, after) {
					t.Fatalf("another request's directory changed, from\n%q\nto\n%q\n%s", before, after, out)
				}
			})
		}
	}
}

// git names what it writes by its path from the worktree: a directory
// swapped while it works would lead it away. The kernel holds it. The swap comes once git wrote the first files of a large directory.
func TestADirectorySwappedUnderGitLeadsItNowhere(t *testing.T) {
	needsConfinement(t)
	for _, what := range []string{"checkout", "submodule"} {
		t.Run(what, func(t *testing.T) {
			p := newProjectIn(t, filepath.Join(physicalTemp(t), "rel-mine"))
			other := neighbour(t, p)
			repo, branch, dir := p.super, fold, p.v.root+"/fold/many"
			if what == "submodule" {
				repo, branch, dir = p.webui, "main", p.v.root+"/fold/service/webui/many"
			}
			files := map[string]string{}
			for i := range 6000 {
				files[fmt.Sprintf("many/%05d", i)] = strings.Repeat("ours\n", 200)
			}
			sha := commitFiles(t, repo, branch, files)
			before := snapshot(t, other)
			swapped := make(chan error, 1)
			go func() {
				for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(50 * time.Microsecond) {
					if _, err := os.Lstat(dir + "/00010"); err == nil {
						if err := os.Rename(dir, dir+".aside"); err != nil {
							swapped <- err
						} else {
							swapped <- os.Symlink(other+"/empty", dir)
						}
						return
					}
				}
				swapped <- fmt.Errorf("git wrote no %s", dir)
			}()
			var out string
			if what == "checkout" {
				out, _ = p.v.checkout(p.super.URL, fold, sha, "/workspace/fold")
			} else {
				out, _ = p.sub(SubmoduleStep("service/webui", "webui", "id-webui", sha), nil)
			}
			if err := <-swapped; err != nil {
				t.Fatalf("%v:\n%s", err, out)
			}
			if after := snapshot(t, other); !slices.Equal(before, after) {
				t.Fatalf("%d entries of another request's directory became %d:\n%s", len(before), len(after), clipped(out))
			}
			if left, _ := os.ReadDir(dir + ".aside"); len(left) >= len(files) {
				t.Fatalf("the swap came after git was done")
			}
		})
	}
}

// needsConfinement skips a test where the kernel confines nothing, as a
// build's node may not: a step then says so, and works as before.
func needsConfinement(t *testing.T) {
	t.Helper()
	if out, code := inShell(t, "bash", platformScript("within.sh")+"qits_confined -- true"); code != 0 {
		t.Skip("this kernel confines no process: ", out)
	}
}

func clipped(s string) string { return s[:min(len(s), 2000)] }

// commitFiles commits files on branch at once.
func commitFiles(t *testing.T, repo *gitserver.Repo, branch string, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	gitserver.Git(t, dir, "clone", "--quiet", "--branch", branch, repo.Bare(), "c")
	for name, content := range files {
		write(t, dir+"/c/"+name, content, 0o644)
	}
	gitserver.Git(t, dir+"/c", "add", "-A")
	gitserver.Git(t, dir+"/c", "-c", "user.name=t", "-c", "user.email=t@example.org", "commit", "--quiet", "-m", "files")
	gitserver.Git(t, dir+"/c", "push", "--quiet", "origin", "HEAD:refs/heads/"+branch)
	return gitserver.Git(t, dir+"/c", "rev-parse", "HEAD")
}

// odd are names a shell, git's quoting or printf could mistake.
var odd = []string{"with space", "-rf", "*", "quote\"d", "it's", "back\\slash", "new\nline", "end\n", "tab\t", "%s%n", "\\n", "\\\"", "ünï", "\x01\xff", "$(touch x)", "#"}

// What a checkout and a release's move remove is what they removed before
// (qits-3960, qits-4251): a checkout all that git clean removes, whatever
// its name, and every node_modules stays.
func TestTheCleaningRemovesWhatGitCleanDoes(t *testing.T) {
	for _, shell := range shells {
		t.Run(shell, func(t *testing.T) {
			srv := gitserver.New(t)
			repo := srv.Repo(t, "qits", "qits-x")
			files := map[string]string{"src/main.go": "x", "p/a/package.json": "{}", ".gitignore": "target/\nnode_modules\n*.log\n"}
			for _, n := range odd {
				files["src/"+n+"/tracked"] = "x"
			}
			first := commitFiles(t, seeded(repo), fold, files)
			v := newVolume(t, srv)
			v.shell = shell
			if out, code := v.checkout(repo.URL, fold, first, "/workspace/fold"); code != 0 {
				t.Fatalf("(%d):\n%s", code, out)
			}
			wt, ref := v.root+"/fold", t.TempDir()+"/ref"
			for _, n := range odd {
				write(t, wt+"/"+n, "x", 0o644)
				write(t, wt+"/src/"+n+"/"+n, "x", 0o644)
				write(t, wt+"/target/"+n+"/"+n, "x", 0o644)
				write(t, wt+"/src/"+n+"/node_modules/x/index.js", "x", 0o644)
			}
			for i := range 450 {
				write(t, fmt.Sprintf("%s/src/gen%d", wt, i), "x", 0o644)
			}
			for _, f := range []string{"build.log", "src/a.log", "node_modules/x/node_modules/y/i.js", "node_modules/.cache/c", "p/a/node_modules/z/i.js",
				"stray/deep/node_modules/z/i.js", "stray/deep/out", "stray/node_modules/i.js", "only/node_modules/i.js"} {
				write(t, wt+"/"+f, "x", 0o644)
			}
			mustDo(t, os.MkdirAll(wt+"/empty/er", 0o755))
			mustDo(t, os.Symlink("/etc", wt+"/src/etc"))
			// A repository of a submodule the commit no longer pins.
			gitserver.Git(t, wt, "init", "--quiet", "gone/sub")
			write(t, wt+"/gone/sub/node_modules/i.js", "x", 0o644)
			mustDo(t, exec.Command("cp", "-a", wt, ref).Run())

			next := repo.Commit(fold, "VERSION", "2\n")
			if out, code := v.checkout(repo.URL, fold, next, "/workspace/fold"); code != 0 {
				t.Fatalf("(%d):\n%s", code, out)
			}
			// The same by git clean itself, in the copy.
			mustDo(t, os.Remove(ref+"/.git"))
			gitserver.Git(t, v.root, "--git-dir="+v.root+"/git/worktrees/fold", "--work-tree="+ref, "checkout", "--quiet", "--force", "--detach", next)
			gitserver.Git(t, ref, "--git-dir="+v.root+"/git/worktrees/fold", "--work-tree="+ref, "clean", "-ffdxq", "-e", "node_modules")
			mustDo(t, os.Remove(wt+"/.git"))
			if got, want := snapshot(t, wt), snapshot(t, ref); !slices.Equal(got, want) {
				t.Fatalf("got\n%q\nwant\n%q", got, want)
			}
		})
	}
}

// seeded is repo with its fold branch, to commit many files onto.
func seeded(repo *gitserver.Repo) *gitserver.Repo {
	repo.Commit(fold, "README.md", "x\n")
	return repo
}

// A release's move leaves the installed packages alone, whatever the names
// of what the build left, in bash and dash.
func TestAReleaseMoveCleansAnyName(t *testing.T) {
	for _, shell := range shells {
		t.Run(shell, func(t *testing.T) {
			p := newProject(t)
			p.v.shell = shell
			files := map[string]string{".gitignore": "target/\nnode_modules\n"}
			for _, n := range odd {
				files["src/"+n+"/tracked"] = "x"
			}
			sha := commitFiles(t, p.super, fold, files)
			if out, code := p.v.checkout(p.super.URL, fold, sha, "/workspace/fold"); code != 0 {
				t.Fatalf("(%d):\n%s", code, out)
			}
			at := p.v.root + "/fold/"
			var stay, gone []string
			for _, n := range odd {
				stay = append(stay, at+"src/"+n+"/node_modules/x/i.js", at+"src/"+n+"/tracked")
				gone = append(gone, at+n, at+"src/"+n+"/"+n, at+"target/"+n+"/"+n, at+"src/"+n+"/node_modules/.vite/c", at+"out/"+n+"/node_modules/i.js")
			}
			for _, f := range append(slices.Clone(gone), stay...) {
				if !strings.HasSuffix(f, "/tracked") {
					write(t, f, "x", 0o644)
				}
			}
			for range 2 { // and again: a rerun
				if out, code := p.moved(moveStep(t), sha, nil); code != 0 {
					t.Fatalf("(%d):\n%s", code, out)
				}
				for _, f := range stay {
					if _, err := os.Lstat(f); err != nil {
						t.Error(err)
					}
				}
				for _, f := range gone {
					if _, err := os.Lstat(f); !os.IsNotExist(err) {
						t.Errorf("%q stayed: %v", f, err)
					}
				}
				if to, err := os.Readlink(p.v.root + "/rel/2026.1221.1"); err != nil || to != "../fold" {
					t.Errorf("rel/<version> leads to %q: %v", to, err)
				}
			}
		})
	}
}

// Every kind of worktree is checked out, moves and is made anew the same in
// both shells, and where the kernel confines nothing: the step then says so
// and git works as it is.
func TestACheckoutInEachShellAndWithoutConfinement(t *testing.T) {
	for _, shell := range shells {
		for _, confined := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/%v", shell, confined), func(t *testing.T) {
				if confined {
					needsConfinement(t)
				}
				p := newProject(t)
				p.v.shell = shell
				if !confined {
					p.v.edits = map[string]string{"$abi < 2": "$abi < 99"}
				}
				const note = "does not confine git"
				check := func(out string, code int, sha, wt string) {
					t.Helper()
					if code != 0 || p.v.git(wt, "rev-parse", "HEAD") != sha || strings.Contains(out, note) == confined {
						t.Fatalf("(%d):\n%s", code, out)
					}
					if got := p.v.git(wt, "status", "--porcelain", "--ignored"); got != "" && got != "!! node_modules/" {
						t.Errorf("not clean: %s", got)
					}
					if got := p.v.git("/workspace/git", "worktree", "list", "--porcelain"); !strings.Contains(got, "worktree "+strings.Replace(wt, "/workspace", p.v.root, 1)+"\nHEAD "+sha) || strings.Contains(got, "prunable") {
						t.Errorf("the store lists\n%s", got)
					}
				}
				sha := p.super.Commit(fold, ".gitignore", "node_modules/\n")
				for _, wt := range []string{"/workspace/fold", "/workspace/src/ticket-1", "/workspace/auto/openapi-1", "/workspace/rel/2026.1.1"} {
					at := strings.Replace(wt, "/workspace", p.v.root, 1)
					for range 2 {
						out, code := p.v.checkout(p.super.URL, fold, sha, wt)
						check(out, code, sha, wt)
					}
					write(t, at+"/node_modules/x/i.js", "x", 0o644)
					sha = p.super.Commit(fold, "f", wt)
					out, code := p.v.checkout(p.super.URL, fold, sha, wt)
					check(out, code, sha, wt)
					if _, err := os.Stat(at + "/node_modules/x/i.js"); err != nil {
						t.Error(err)
					}
					// A link in its place, then nothing at all.
					mustDo(t, os.RemoveAll(at))
					mustDo(t, os.Symlink(t.TempDir(), at))
					out, code = p.v.checkout(p.super.URL, fold, sha, wt)
					check(out, code, sha, wt)
					mustDo(t, os.RemoveAll(at))
					out, code = p.v.checkout(p.super.URL, fold, sha, wt)
					check(out, code, sha, wt)
				}
				if shell == "dash" {
					return
				}
				sub := SubmoduleStep("service/webui", "webui", "id-webui", p.pin)
				if out, code := p.sub(sub, nil); code != 0 || p.v.git("/workspace/fold/service/webui", "status", "--porcelain") != "" || strings.Contains(out, note) == confined {
					t.Fatalf("(%d):\n%s", code, out)
				}
				if out, code := p.moved(moveStep(t, sub), sha, map[string]string{SubmodulesKeptEnv: "1"}); code != 0 {
					t.Fatalf("(%d):\n%s", code, out)
				}
			})
		}
	}
}

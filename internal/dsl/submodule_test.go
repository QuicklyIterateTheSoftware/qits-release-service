package dsl

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// The token a submodule step gets in these tests: bound to qits/webui.
const webuiToken = gitserver.Token + "-webui"

// project is a repository with the submodule webui at service/webui, its
// fold checked out on a volume.
type project struct {
	srv   *gitserver.Server
	super *gitserver.Repo
	webui *gitserver.Repo
	v     *volume
	sha   string
	pin   string
}

func newProject(t *testing.T) *project {
	t.Helper()
	return newProjectIn(t, t.TempDir())
}

// newProjectIn is newProject with its volume at root.
func newProjectIn(t *testing.T, root string) *project {
	t.Helper()
	srv := gitserver.New(t)
	p := &project{srv: srv, super: srv.Repo(t, "qits", "qits-x"), webui: srv.Repo(t, "qits", "webui")}
	srv.Bind(webuiToken, "qits", "webui")
	p.pin = p.webui.Commit("main", "package.json", "{}\n")
	p.super.Commit(fold, ".gitmodules", "[submodule \"webui\"]\n\tpath = service/webui\n\turl = ../webui.git\n")
	p.sha = p.super.Gitlink(fold, "service/webui", p.pin)
	p.v = newVolume(t, srv)
	p.v.root = root
	mustDo(t, os.MkdirAll(root, 0o755))
	if out, code := p.v.checkout(p.super.URL, fold, p.sha, "/workspace/fold"); code != 0 {
		t.Fatalf("checkout (%d):\n%s", code, out)
	}
	return p
}

// sub runs the submodule step with the webui token, and env.
func (p *project) sub(step PlanStep, env map[string]string) (string, int) {
	p.v.t.Helper()
	all := map[string]string{"QITS_CI_REPOSITORY_URL": p.super.URL, "QITS_WORKTREE": "/workspace/fold", "QITS_TOKEN": webuiToken}
	for k, val := range env {
		all[k] = val
	}
	return p.v.run(step, all)
}

// A submodule step checks the pinned commit out at its path with a token
// that reaches only the submodule's repository. Files the submodule does not
// track stay, the next pin fetches only what is new, and the token lands
// nowhere on the volume.
func TestSubmoduleStepChecksOutThePin(t *testing.T) {
	t.Parallel()
	p := newProject(t)
	out, code := p.sub(SubmoduleStep("service/webui", "webui", "id-webui", p.pin), nil)
	if code != 0 || p.v.git("/workspace/fold/service/webui", "rev-parse", "HEAD") != p.pin {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(p.v.root, "fold/service/webui/package.json")); err != nil {
		t.Fatal(err)
	}
	if status := p.v.git("/workspace/fold", "status", "--porcelain"); status != "" {
		t.Fatalf("the worktree is not clean with its submodule at the pin: %s", status)
	}
	write(t, filepath.Join(p.v.root, "fold/service/webui/node_modules/x"), "installed", 0o644)
	next := p.webui.Commit("main", "src.ts", "1\n")
	if out, code := p.sub(SubmoduleStep("service/webui", "webui", "id-webui", next), nil); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if p.v.git("/workspace/fold/service/webui", "rev-parse", "HEAD") != next {
		t.Fatal("not at the new pin")
	}
	if _, err := os.Stat(filepath.Join(p.v.root, "fold/service/webui/node_modules/x")); err != nil {
		t.Fatal("an installed package went: ", err)
	}
	p.v.noToken()
	if strings.Contains(out, gitserver.Token) {
		t.Fatal("the token is in the output")
	}
}

// A submodule moved to another pin keeps its installed packages and nothing
// else it does not track, as the platform's checkout does (qits-3960). The
// superproject's move does not reach into a submodule it still pins, and a
// rerun at the same pin keeps its build output.
func TestASubmoduleMovedToAnotherPinKeepsNothingTheOldPinBuilt(t *testing.T) {
	t.Parallel()
	p := newProject(t)
	step := SubmoduleStep("service/webui", "webui", "id-webui", p.pin)
	if out, code := p.sub(step, nil); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	at := func(rel string) string { return filepath.Join(p.v.root, "fold/service/webui", rel) }
	write(t, at("dist/main.js"), "built", 0o644)
	write(t, at("node_modules/x/package.json"), "installed", 0o644)

	// The superproject moves; its submodule keeps the pin.
	next := p.super.Commit(fold, "f", "2\n")
	if out, code := p.v.checkout(p.super.URL, fold, next, "/workspace/fold"); code != 0 || !strings.Contains(out, "is removed") {
		t.Fatalf("the superproject's move (%d):\n%s", code, out)
	}
	if out, code := p.sub(step, nil); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if _, err := os.Stat(at("dist/main.js")); err != nil {
		t.Fatal("the build output of a submodule still at its pin went: ", err)
	}

	moved := p.webui.Commit("main", "src.ts", "1\n")
	if out, code := p.sub(SubmoduleStep("service/webui", "webui", "id-webui", moved), nil); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if _, err := os.Stat(at("dist")); !os.IsNotExist(err) {
		t.Fatalf("the old pin's build output is still there: %v", err)
	}
	if _, err := os.Stat(at("node_modules/x/package.json")); err != nil {
		t.Fatal("an installed package went: ", err)
	}
}

// The token is bound to the submodule's repository: the same step for a
// repository it does not name reaches nothing. And the step was not told a
// token at all: the githost refuses it.
func TestSubmoduleStepsTokenReachesItsRepositoryAlone(t *testing.T) {
	t.Parallel()
	p := newProject(t)
	other := p.srv.Repo(t, "qits", "other")
	pin := other.Commit("main", "f", "1\n")
	if out, code := p.sub(SubmoduleStep("service/other", "other", "id-other", pin), nil); code == 0 || !strings.Contains(out, "did not serve") {
		t.Fatalf("the webui token read another repository (%d):\n%s", code, out)
	}
	if out, code := p.sub(SubmoduleStep("service/webui", "webui", "id-webui", p.pin), map[string]string{"QITS_TOKEN": ""}); code == 0 {
		t.Fatalf("a step without a token read the submodule:\n%s", out)
	}
}

// With the node mirror mounted read-only at /qits-node-git, the submodule
// comes from its local objects directory without asking the githost or
// reading mirror config/hooks; the unwritable mirror stays untouched. A
// mirror that lacks the pin or is absent falls back transparently to the
// githost.
func TestSubmoduleStepFetchesFromTheNodeMirrorFirst(t *testing.T) {
	t.Parallel()
	p := newProject(t)
	node := newNodeGitAs(t, "webui", p.webui)
	// Plant config/hooks in the mirror outside objects/: submodule.sh must
	// read objects/ alone and never execute anything from the mirror's repo.
	ran := filepath.Join(t.TempDir(), "mirror-ran")
	run := "sh -c 'echo ran >> " + ran + "'"
	mirrorRepo := filepath.Join(node.dir, borrowProject, "webui.git")
	node.writable(true)
	appendTo(t, filepath.Join(mirrorRepo, "config"), "[uploadpack]\n\tpackObjectsHook = "+run+"\n[core]\n\tfsmonitor = "+run+"\n")
	write(t, filepath.Join(mirrorRepo, "hooks", "post-checkout"), "#!/bin/sh\n"+run+"\n", 0o755)
	node.writable(false)
	before := treeHash(t, node.dir)

	p.v.borrowing(node)
	n := len(p.srv.Served())
	out, code := p.sub(SubmoduleStep("service/webui", "webui", "id-webui", p.pin), map[string]string{"QITS_CI_PROJECT_ID": borrowProject})
	if code != 0 || !strings.Contains(out, "came from the node mirror") || p.v.git("/workspace/fold/service/webui", "rev-parse", "HEAD") != p.pin {
		t.Fatalf("(%d):\n%s", code, out)
	}
	for _, s := range p.srv.Served()[n:] {
		if strings.Contains(s.Path, "/webui/") {
			t.Fatalf("the githost was asked: %+v", s)
		}
	}
	if b, err := os.ReadFile(ran); err == nil {
		t.Fatalf("something planted in the mirror config/hooks ran: %q", b)
	}
	if treeHash(t, node.dir) != before {
		t.Fatal("the node mirror was written")
	}

	// A pin the mirror does not have yet falls back transparently to the githost.
	next := p.webui.Commit("main", "src.ts", "1\n")
	n = len(p.srv.Served())
	out, code = p.sub(SubmoduleStep("service/webui", "webui", "id-webui", next), map[string]string{"QITS_CI_PROJECT_ID": borrowProject})
	if code != 0 || strings.Contains(out, "came from the node mirror") || p.v.git("/workspace/fold/service/webui", "rev-parse", "HEAD") != next {
		t.Fatalf("(%d):\n%s", code, out)
	}
	asked := false
	for _, s := range p.srv.Served()[n:] {
		if strings.Contains(s.Path, "/webui/") {
			asked = true
		}
	}
	if !asked {
		t.Fatal("the githost was not asked when the mirror lacked the pin")
	}

	// A mirror that lacks the repository altogether falls back to the githost.
	p.v.edits[NodeGitDir] = t.TempDir()
	last := p.webui.Commit("main", "src.ts", "2\n")
	out, code = p.sub(SubmoduleStep("service/webui", "webui", "id-webui", last), map[string]string{"QITS_CI_PROJECT_ID": borrowProject})
	if code != 0 || strings.Contains(out, "came from the node mirror") || p.v.git("/workspace/fold/service/webui", "rev-parse", "HEAD") != last {
		t.Fatalf("(%d):\n%s", code, out)
	}
}

// Malformed project ids and symlinked mirror paths never read from the mirror
// and fall back safely to the githost; neither checkout.sh nor submodule.sh
// uses QITS_NODE_GIT_URL.
func TestSubmoduleStepIgnoresInvalidMirrorPaths(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"checkout.sh", "submodule.sh"} {
		if strings.Contains(platformScript(name), "QITS_NODE_GIT_URL") {
			t.Errorf("%s still references QITS_NODE_GIT_URL", name)
		}
	}
	p := newProject(t)
	node := newNodeGitAs(t, "webui", p.webui)
	p.v.borrowing(node)
	for name, projectID := range map[string]string{
		"empty":         "",
		"slug":          "qits",
		"upper uuid":    strings.ToUpper(borrowProject),
		"traversal":     "../" + borrowProject,
		"newline":       borrowProject + "\n",
		"other project": "11111111-1111-4111-8111-111111111111",
	} {
		out, code := p.sub(SubmoduleStep("service/webui", "webui", "id-webui", p.pin), map[string]string{"QITS_CI_PROJECT_ID": projectID})
		if code != 0 || strings.Contains(out, "came from the node mirror") || p.v.git("/workspace/fold/service/webui", "rev-parse", "HEAD") != p.pin {
			t.Fatalf("%s (%d):\n%s", name, code, out)
		}
	}

	// A symlinked objects directory in the mirror is refused and falls back to the githost.
	linkMirror := t.TempDir()
	linkRepo := filepath.Join(linkMirror, borrowProject, "webui.git")
	mustDo(t, os.MkdirAll(linkRepo, 0o755))
	mustDo(t, os.Symlink(filepath.Join(node.dir, borrowProject, "webui.git", "objects"), filepath.Join(linkRepo, "objects")))
	p.v.edits[NodeGitDir] = linkMirror
	out, code := p.sub(SubmoduleStep("service/webui", "webui", "id-webui", p.pin), map[string]string{"QITS_CI_PROJECT_ID": borrowProject})
	if code != 0 || strings.Contains(out, "came from the node mirror") || p.v.git("/workspace/fold/service/webui", "rev-parse", "HEAD") != p.pin {
		t.Fatalf("symlinked objects (%d):\n%s", code, out)
	}
}

// A submodule of a submodule is checked out the same way, inside its
// parent, after it; a githost redeploy costs retries only.
func TestANestedSubmodule(t *testing.T) {
	t.Parallel()
	p := newProject(t)
	lib := p.srv.Repo(t, "qits", "lib")
	libToken := gitserver.Token + "-lib"
	p.srv.Bind(libToken, "qits", "lib")
	libPin := lib.Commit("main", "lib.txt", "lib\n")
	p.webui.Commit("main", ".gitmodules", "[submodule \"lib\"]\n\tpath = vendor/lib\n\turl = ../lib.git\n")
	pin := p.webui.Gitlink("main", "vendor/lib", libPin)
	if out, code := p.sub(SubmoduleStep("service/webui", "webui", "id-webui", pin), nil); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	p.srv.Unavailable(2)
	if out, code := p.sub(SubmoduleStep("service/webui/vendor/lib", "lib", "id-lib", libPin), map[string]string{"QITS_TOKEN": libToken}); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if b, err := os.ReadFile(filepath.Join(p.v.root, "fold/service/webui/vendor/lib/lib.txt")); err != nil || string(b) != "lib\n" {
		t.Fatalf("%v %q", err, b)
	}
	if status := p.v.git("/workspace/fold/service/webui", "status", "--porcelain"); status != "" {
		t.Fatalf("the submodule is not clean with its own at the pin: %s", status)
	}
}

// What repository code left on the volume does not redirect the step: a
// link on the way to the submodule stops it, and a .git that is no
// repository of the step (the gitfile git submodule update wrote) is made
// anew.
func TestSubmoduleStepOnAVolumeRepositoryCodeChanged(t *testing.T) {
	t.Parallel()
	p := newProject(t)
	elsewhere := t.TempDir()
	webui := filepath.Join(p.v.root, "fold/service/webui")
	if err := os.Remove(webui); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, webui); err != nil {
		t.Fatal(err)
	}
	out, code := p.sub(SubmoduleStep("service/webui", "webui", "id-webui", p.pin), nil)
	if code == 0 || !strings.Contains(out, "is a link") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Fatalf("the step wrote through the link: %v", entries)
	}
	if err := os.Remove(webui); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(webui, ".git"), "gitdir: ../../../git/modules/webui\n", 0o644)
	out, code = p.sub(SubmoduleStep("service/webui", "webui", "id-webui", p.pin), nil)
	if code != 0 || p.v.git("/workspace/fold/service/webui", "rev-parse", "HEAD") != p.pin {
		t.Fatalf("(%d):\n%s", code, out)
	}
}

// Values a submodule step does not take make a step that fails and says
// why, without a repository for a token; the script refuses them too.
func TestSubmoduleStepRefusesWhatItDoesNotTake(t *testing.T) {
	t.Parallel()
	sha := strings.Repeat("a", 40)
	for _, c := range []struct{ path, repo, sha, words string }{
		{"../x", "webui", sha, "inside the worktree"},
		{"a/.Git/b", "webui", sha, "inside the worktree"},
		{"/abs", "webui", sha, "inside the worktree"},
		{"a b", "webui", sha, "characters"},
		{"a", "../webui", sha, "repository"},
		{"a", ".hidden", sha, "repository"},
		{"a", "webui", "HEAD", "no commit id"},
	} {
		s := SubmoduleStep(c.path, c.repo, "id", c.sha)
		if s.Repository != "" || !strings.Contains(s.Script, c.words) || !strings.Contains(s.Script, "exit 1") {
			t.Errorf("%+v: %+v", c, s)
		}
	}
	if s := SubmoduleRefusal("a b", "why"); s.Name != SubmoduleStepPrefix+"(refused)" {
		t.Errorf("%q", s.Name)
	}
	if !IsSubmoduleStep(SubmoduleStep("a", "webui", "id", sha)) || IsSubmoduleStep(platformStep(Checkout, "checkout", "", 1)) {
		t.Error("IsSubmoduleStep")
	}
	if StepDigest(SubmoduleStep("a", "webui", "id", sha)) == StepDigest(SubmoduleStep("a", "webui", "id", strings.Repeat("b", 40))) {
		t.Error("the digest does not cover the pin")
	}

	p := newProject(t)
	for name, edit := range map[string][2]string{
		"path":   {"qits_sub_path='service/webui'", "qits_sub_path='../x'"},
		"repo":   {"qits_sub_repo='webui'", "qits_sub_repo='a/b'"},
		"sha":    {"qits_sub_sha='" + p.pin + "'", "qits_sub_sha='abc'"},
		"url":    {"url=${QITS_CI_REPOSITORY_URL:-}", "url=http://x/git/a/b"},
		"wt":     {"wt=${QITS_WORKTREE:-}", "wt=/etc"},
		"wtname": {"wt=${QITS_WORKTREE:-}", "wt=/workspace/src/.x"},
		"host":   {"url=${QITS_CI_REPOSITORY_URL:-}", "url=https://x/git/../b"},
		"short":  {"qits_sub_sha='" + p.pin + "'", "qits_sub_sha='" + strings.Repeat("a", 39) + "'"},
	} {
		p.v.edits = map[string]string{edit[0]: edit[1]}
		if out, code := p.sub(SubmoduleStep("service/webui", "webui", "id-webui", p.pin), nil); code != 2 {
			t.Errorf("%s (%d):\n%s", name, code, out)
		}
	}
	p.v.edits = nil
}

// The plan puts the submodule steps right after the platform's checkout.
func TestWithSubmodules(t *testing.T) {
	t.Parallel()
	p := Plan{Phases: []PlanPhase{
		{Phase: Checkout, Steps: []PlanStep{platformStep(Checkout, "checkout", "", 1), platformStep(Checkout, "check", "", 1)}},
		{Phase: Build, Steps: []PlanStep{platformStep(Build, "b", "", 1)}},
	}}
	if got := WithSubmodules(p, nil); len(got.Phases[0].Steps) != 2 {
		t.Fatal(got)
	}
	got := WithSubmodules(p, []PlanStep{SubmoduleRefusal("x", "why")})
	var names []string
	for _, s := range got.Phases[0].Steps {
		names = append(names, s.Name)
	}
	if strings.Join(names, ",") != "checkout,submodule x,check" || len(p.Phases[0].Steps) != 2 || len(got.Phases[1].Steps) != 1 {
		t.Fatal(names)
	}
}

// A git directory repository code left at the submodule's path is never
// read: not its config (filters, fsmonitor, a remote's upload-pack), not
// its hooks, attributes, alternates or commondir, not the objects it holds.
// Nothing planted there runs, a forged object for the pin is not used, and
// the token reaches no file of the volume.
func TestSubmoduleStepTrustsNoGitDirectoryOnTheVolume(t *testing.T) {
	t.Parallel()
	p := newProject(t)
	if out, code := p.sub(SubmoduleStep("service/webui", "webui", "id-webui", p.pin), nil); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	ran := filepath.Join(t.TempDir(), "ran")
	run := "sh -c 'echo \"$QITS_TOKEN\" >> " + ran + "'"
	gitDir := filepath.Join(p.v.root, "fold/service/webui/.git")
	appendTo(t, filepath.Join(gitDir, "config"), "[core]\n\tfsmonitor = "+run+"\n\thooksPath = hooks\n"+
		"[filter \"x\"]\n\tsmudge = "+run+"\n\tclean = "+run+"\n\tprocess = "+run+"\n"+
		"[remote \"origin\"]\n\turl = /nowhere\n\tuploadpack = "+run+"\n"+
		"[uploadpack]\n\tpackObjectsHook = "+run+"\n")
	for _, hook := range []string{"post-checkout", "reference-transaction", "pre-auto-gc"} {
		write(t, filepath.Join(gitDir, "hooks", hook), "#!/bin/sh\n"+run+"\n", 0o755)
	}
	write(t, filepath.Join(gitDir, "info", "attributes"), "* filter=x\n", 0o644)
	write(t, filepath.Join(p.v.root, "fold/service/webui/.gitattributes"), "* filter=x\n", 0o644)
	other := t.TempDir()
	write(t, filepath.Join(gitDir, "objects", "info", "alternates"), other+"\n", 0o644)
	write(t, filepath.Join(gitDir, "objects", "info", "http-alternates"), "http://127.0.0.1:1/\n", 0o644)
	// A forged object where the pin's would be.
	write(t, filepath.Join(gitDir, "objects", p.pin[:2], p.pin[2:]), "forged", 0o444)
	next := p.webui.Commit("main", "src.ts", "1\n")
	out, code := p.sub(SubmoduleStep("service/webui", "webui", "id-webui", next), nil)
	if code != 0 || p.v.git("/workspace/fold/service/webui", "rev-parse", "HEAD") != next {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if b, err := os.ReadFile(ran); err == nil {
		t.Fatalf("something planted on the volume ran: %q", b)
	}
	for _, gone := range []string{"hooks", "info/attributes", "objects/info/alternates", "objects/info/http-alternates"} {
		if _, err := os.Stat(filepath.Join(gitDir, gone)); err == nil {
			t.Errorf("%s is still there", gone)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(gitDir, "config")); strings.Contains(string(b), "filter") || strings.Contains(string(b), "uploadpack") {
		t.Fatalf("the planted config stayed: %s", b)
	}
	p.v.noToken()
}

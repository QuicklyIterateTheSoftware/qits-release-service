package checkout_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// gitmodules declares each path as the submodule of the repository named.
func gitmodules(paths ...string) string {
	var b strings.Builder
	for i := 0; i+1 < len(paths); i += 2 {
		b.WriteString("[submodule \"" + paths[i+1] + "\"]\n\tpath = " + paths[i] + "\n\turl = ../" + paths[i+1] + ".git\n")
	}
	return b.String()
}

// foldIs says whether the request's fold worktree is in state.
func (f *fixture) foldIs(id, state string) func() bool {
	return func() bool {
		for _, w := range f.view(id).Worktrees {
			if w.Kind.String() == apigen.ReleaseWorktreeKindFold.String() {
				return w.State.String() == state
			}
		}
		return false
	}
}

// A repository with a submodule, and that submodule with one of its own,
// is checked out with a platform step for each, right after the checkout,
// each with a token bound to the submodule's repository: the git server
// admits that token for that repository alone. A .gitmodules entry with no
// gitlink has no step, as git skips it.
func TestSubmodulesAreCheckedOutWithTokensOfTheirOwn(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	lib := f.sibling("repo-lib", "lib")
	libPin := lib.Commit("main", "lib.txt", "lib\n")
	webui := f.sibling("repo-webui", "webui")
	webui.Commit("main", ".gitmodules", gitmodules("vendor/lib", "lib"))
	pin := webui.Gitlink("main", "vendor/lib", libPin)
	f.repo.Commit("main", ".gitmodules", gitmodules("service/webui", "webui", "gone", "nothing-pinned"))
	f.repo.Gitlink("main", "service/webui", pin)
	r, _ := f.folded()

	f.until("the fold is ready", f.foldIs(r.ID, checkout.Ready))
	var names []string
	w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String())
	for _, s := range f.steps(r.ID) {
		if s.WorktreeID == w.ID && s.Phase == "checkout" {
			names = append(names, s.Step)
		}
	}
	slices.Reverse(names) // the steps are listed newest first
	if strings.Join(names[:3], ",") != "checkout,submodule service/webui,submodule service/webui/vendor/lib" || len(names) != 6 {
		t.Fatalf("%q", names)
	}
	b, err := os.ReadFile(filepath.Join(f.sys.volume, "fold/service/webui/vendor/lib/lib.txt"))
	if err != nil || string(b) != "lib\n" {
		t.Fatalf("%v %q", err, b)
	}
	repos := map[string]int{}
	for _, asked := range f.creds.asked {
		repos[asked["claims"].(map[string]string)["repository"]]++
	}
	if repos["repo-webui"] != 1 || repos["repo-lib"] != 1 {
		t.Fatalf("%v", repos)
	}
	f.noSecrets(r.ID)
}

// A submodule that names no repository of the project fails its step with
// the reason; a githost that cannot be read while the plan is made leaves
// the move waiting.
func TestASubmoduleOfNoRepositoryFails(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	stranger := f.srv.Repo(t, "qits", "stranger")
	f.repo.Commit("main", ".gitmodules", gitmodules("webui", "stranger"))
	f.repo.Gitlink("main", "webui", stranger.Head("main"))
	r := f.open(requests.Pending)
	f.gh.setDown(true)
	f.fold(r, requests.Folded, nil)
	f.pass()
	f.pass()
	if len(f.steps(r.ID)) != 0 {
		t.Fatalf("steps while the githost is down:%s", f.describe())
	}
	f.gh.setDown(false)
	f.until("the fold fails", f.foldIs(r.ID, checkout.Failed))
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "submodule webui"); s.State.String() != apigen.ReleaseStepStateFailed.String() ||
		!strings.Contains(f.logOf(r.ID, apigen.ReleaseWorktreeKindFold.String(), "submodule webui"), "stranger, which is not a repository of this project") {
		t.Fatalf("%+v\n%s", s, f.logOf(r.ID, apigen.ReleaseWorktreeKindFold.String(), "submodule webui"))
	}
	for _, asked := range f.creds.asked {
		if asked["claims"].(map[string]string)["repository"] != "repo-1" {
			t.Fatalf("a token for %v", asked)
		}
	}
}

// At most dsl.MaxSubmodules submodule steps: one more says so and fails.
func TestTooManySubmodules(t *testing.T) {
	f := newFixture(t)
	webui := f.sibling("repo-webui", "webui")
	pin := webui.Head("main")
	var paths []string
	for i := 0; i < 21; i++ {
		paths = append(paths, "m/"+string(rune('a'+i)), "webui")
	}
	f.repo.Commit("main", ".gitmodules", gitmodules(paths...))
	for i := 0; i < 21; i++ {
		f.repo.Gitlink("main", "m/"+string(rune('a'+i)), pin)
	}
	r, _ := f.folded()
	f.pass()
	w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String())
	var subs []string
	for _, s := range f.steps(r.ID) {
		if s.WorktreeID == w.ID && strings.HasPrefix(s.Step, "submodule ") {
			subs = append(subs, s.Step)
		}
	}
	if len(subs) != 21 || !slices.Contains(subs, "submodule m/u") {
		t.Fatalf("%q", subs)
	}
}

// A fetch-only step's token is a repo-read token of its one repository
// (qits-3509), asked for bound: an idp that does not take the repository
// claim gives no token at all, and the step waits for one. No fetch ever
// gets the project's token, which reads every repository.
func TestAFetchTokenNeverFallsBackToTheProject(t *testing.T) {
	f := newFixture(t)
	f.creds.oldIdp = true
	webui := f.sibling("repo-webui", "webui")
	f.repo.Commit("main", ".gitmodules", gitmodules("webui", "webui"))
	f.repo.Gitlink("main", "webui", webui.Head("main"))
	r, _ := f.folded()
	f.pass()
	f.pass()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	if s.State.String() != apigen.ReleaseStepStateQueued.String() || !strings.Contains(detail(s.Detail), "Waiting for the step's token") {
		t.Fatalf("%+v %s", s, detail(s.Detail))
	}
	f.creds.mu.Lock()
	refused, asked := f.creds.refused, len(f.creds.asked)
	f.creds.mu.Unlock()
	if refused == 0 || asked != 0 || len(f.sys.leaseList()) != 0 {
		t.Fatalf("refused %d, issued %d, leases %d", refused, asked, len(f.sys.leaseList()))
	}
	// An idp that takes it: the checkout and the submodule each get a
	// repo-read token of their own repository.
	f.creds.mu.Lock()
	f.creds.oldIdp = false
	f.creds.mu.Unlock()
	f.sys.run = true
	f.until("the fold is ready", f.foldIs(r.ID, checkout.Ready))
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "submodule webui"); s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("%+v %s", s, detail(s.Detail))
	}
	repos := map[string]string{}
	for _, a := range f.creds.asked {
		claims := a["claims"].(map[string]string)
		if a["kind"] != checkout.ReadCredentialKind {
			continue
		}
		if a["bound"] != true || len(claims) != 2 || claims["project"] != "project-1" || len(a["gitRefs"].([]string)) != 0 ||
			a["expiresIn"].(time.Duration) > checkout.ReadCredentialMaxLife {
			t.Fatalf("a repo-read token asked as %v", a)
		}
		repos[claims["repository"]] = a["kind"].(string)
	}
	if repos["repo-1"] == "" || repos["repo-webui"] == "" {
		t.Fatalf("repo-read tokens of %v; asked %v", repos, f.creds.asked)
	}
}

// stepOf answers the newest fold step whose name starts with prefix, and
// its log.
func (f *fixture) subStep(id, name string) (checkout.StepView, string) {
	f.t.Helper()
	return f.step(id, apigen.ReleaseWorktreeKindFold.String(), name), f.logOf(id, apigen.ReleaseWorktreeKindFold.String(), name)
}

// A submodule the source branch adds is checked out in the same release
// (owner ruling 2026-12-09); an archived repository is never one.
func TestANewSubmoduleIsCheckedOutAtOnce(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	added := f.sibling("repo-added", "added")
	old := f.sibling("repo-old-ui", "old-ui")
	f.gh.mu.Lock()
	sib := f.gh.siblings["repo-old-ui"]
	sib.archived = true
	f.gh.siblings["repo-old-ui"] = sib
	f.gh.mu.Unlock()
	r := f.open(requests.Pending)
	f.repo.Commit(r.FoldBranch, ".gitmodules", gitmodules("b/added", "added"))
	f.repo.Gitlink(r.FoldBranch, "b/added", added.Head("main"))
	f.fold(r, requests.Folded, nil)
	f.until("the fold is ready", f.foldIs(r.ID, checkout.Ready))
	if s, _ := f.subStep(r.ID, "submodule b/added"); s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("the added submodule: %+v", s)
	}
	r2 := f.open(requests.Pending)
	f.repo.Commit(r2.FoldBranch, ".gitmodules", gitmodules("c/old", "old-ui"))
	f.repo.Gitlink(r2.FoldBranch, "c/old", old.Head("main"))
	f.fold(r2, requests.Folded, nil)
	f.until("the second fold fails", f.foldIs(r2.ID, checkout.Failed))
	if _, log := f.subStep(r2.ID, "submodule c/old"); !strings.Contains(log, "or is archived") {
		t.Fatalf("the archived submodule:\n%s", log)
	}
	for _, asked := range f.creds.asked {
		if id := asked["claims"].(map[string]string)["repository"]; id == "repo-old-ui" {
			t.Fatalf("a token for %s", id)
		}
	}
}

// The .gitmodules entries looked at are bounded in all levels, each costs a
// githost read; a .gitmodules too large is not read.
func TestSubmoduleReadsAreBounded(t *testing.T) {
	parallel(t)
	t.Run("entry cap", func(t *testing.T) {
		f := newFixture(t)
		var paths []string
		for i := 0; i < 60; i++ {
			paths = append(paths, fmt.Sprintf("x/%02d", i), "none")
		}
		f.repo.Commit("main", ".gitmodules", gitmodules(paths...))
		r, _ := f.folded()
		f.pass()
		if f.gh.submoduleReads > 40 {
			t.Fatalf("%d submodule reads", f.gh.submoduleReads)
		}
		if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "submodule x/40"); s.State.String() != apigen.ReleaseStepStateQueued.String() {
			t.Fatalf("%+v", s)
		}
	})

	t.Run("file size cap", func(t *testing.T) {
		g := newFixture(t)
		g.repo.Commit("main", ".gitmodules", strings.Repeat("# padding\n", 7000)+gitmodules("a", "b"))
		r2, _ := g.folded()
		g.pass()
		if s := g.step(r2.ID, apigen.ReleaseWorktreeKindFold.String(), "submodule (refused)"); s.State.String() != apigen.ReleaseStepStateQueued.String() {
			t.Fatalf("%+v", s)
		}
	})
}

// A project wrapper repository (Archetype == "PROJECT", e.g. qits-qits)
// declares estate pins in .gitmodules and never checks out its submodules
// during a release pipeline.
func TestProjectWrapperChecksOutNoSubmodules(t *testing.T) {
	f := newFixture(t)
	f.gh.archetype = "PROJECT"
	webui := f.sibling("repo-webui", "webui")
	pin := webui.Head("main")
	var paths []string
	for i := 0; i < 25; i++ {
		paths = append(paths, fmt.Sprintf("components/c%02d/repo", i), "webui")
	}
	f.repo.Commit("main", ".gitmodules", gitmodules(paths...))
	for i := 0; i < 25; i++ {
		f.repo.Gitlink("main", fmt.Sprintf("components/c%02d/repo", i), pin)
	}
	r, _ := f.folded()
	f.pass()
	w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String())
	for _, s := range f.steps(r.ID) {
		if s.WorktreeID == w.ID && strings.HasPrefix(s.Step, "submodule ") {
			t.Fatalf("wrapper repository unexpectedly planned submodule step: %+v", s)
		}
	}
	if f.gh.submoduleReads != 0 {
		t.Fatalf("wrapper repository performed %d submodule reads, want 0", f.gh.submoduleReads)
	}
}

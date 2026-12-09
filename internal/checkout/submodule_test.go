package checkout_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
			if w.Kind == checkout.KindFold {
				return w.State == state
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
	w := f.worktree(r.ID, checkout.KindFold)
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
	if s := f.step(r.ID, checkout.KindFold, "submodule webui"); s.State != checkout.StepFailed ||
		!strings.Contains(f.logOf(r.ID, checkout.KindFold, "submodule webui"), "stranger, which is not a repository of this project") {
		t.Fatalf("%+v\n%s", s, f.logOf(r.ID, checkout.KindFold, "submodule webui"))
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
	w := f.worktree(r.ID, checkout.KindFold)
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

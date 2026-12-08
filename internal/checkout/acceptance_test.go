package checkout_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// logOf is the log of the run of step in the worktree of kind, newest move.
func (f *fixture) logOf(id, kind, step string) string {
	f.t.Helper()
	w := f.worktree(id, kind)
	for _, s := range f.steps(id) {
		if s.WorktreeID == w.ID && s.Generation == w.Generation && s.Step == step && s.LeaseID != nil {
			f.sys.mu.Lock()
			defer f.sys.mu.Unlock()
			return f.sys.logs[*s.LeaseID]
		}
	}
	return ""
}

func (f *fixture) stateOf(id, kind, step string) string {
	f.t.Helper()
	w := f.worktree(id, kind)
	for _, s := range f.steps(id) {
		if s.WorktreeID == w.ID && s.Generation == w.Generation && s.Step == step {
			return s.State
		}
	}
	return ""
}

// The acceptance criterion of qits-3376: the request is checked out once.
// A push that changes no dependency fetches only the new objects into the
// store, moves the worktrees and skips the dependency step; a push that
// adds a dependency downloads only that one, into the cache the earlier
// run filled. Every step runs for real against a real git server, on a
// 0-MB lease, and the token reaches no file of the volume.
func TestASecondPushClonesNothingAndDownloadsOnlyWhatChanged(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.repo.Commit("ticket/qits-1", "a.go", "package a\n")
	r := f.open(requests.Pending, "ticket/qits-1")
	f.fold(r, requests.Folded, map[string]string{"a.go": "package a\n"})

	f.until("the first checkout is ready", f.all(r.ID, checkout.Ready))
	v := f.view(r.ID)
	if v.Volume == nil || v.Volume.State != checkout.VolumeHeld || v.Volume.WorkKey != "rel-qx-rr-1" {
		t.Fatalf("volume: %+v", v.Volume)
	}
	if len(v.Worktrees) != 2 {
		t.Fatalf("worktrees: %+v", v.Worktrees)
	}
	stores := 0
	for _, kind := range []string{checkout.KindFold, checkout.KindSource} {
		log := f.logOf(r.ID, kind, "checkout")
		if strings.Contains(log, "making the request's object store") {
			stores++
		}
		if !strings.Contains(f.logOf(r.ID, kind, "fetch"), "downloading a") && !strings.Contains(f.logOf(r.ID, kind, "fetch"), "cached a") {
			t.Fatalf("%s fetch:\n%s", kind, f.logOf(r.ID, kind, "fetch"))
		}
	}
	if stores != 1 {
		t.Fatalf("the object store was made %d times", stores)
	}
	if f.stateOf(r.ID, checkout.KindFold, "check lockfile origins") != checkout.StepSucceeded {
		t.Fatal("the lockfile check did not pass")
	}
	for _, l := range f.sys.leaseList() {
		build := strings.Contains(l.Env["QITS_RELEASE_STEP"], "prologue: build/build ---")
		if l.MemoryMB != map[bool]int{true: 100}[build] || !strings.HasPrefix(l.WorkKey, "rel-") {
			t.Fatalf("a lease of %d MB on %s", l.MemoryMB, l.WorkKey)
		}
	}

	// A push that changes no dependency.
	f.repo.Commit("ticket/qits-1", "a.go", "package a // 2\n")
	sha2 := f.fold(r, requests.Folded, map[string]string{"a.go": "package a // 2\n"})
	f.until("the second checkout is ready", func() bool {
		return f.worktree(r.ID, checkout.KindFold).Generation == 2 && f.all(r.ID, checkout.Ready)()
	})
	for _, kind := range []string{checkout.KindFold, checkout.KindSource} {
		log := f.logOf(r.ID, kind, "checkout")
		if strings.Contains(log, "making the request's object store") || !strings.Contains(log, "fetching only what the object store lacks") {
			t.Fatalf("the second %s checkout:\n%s", kind, log)
		}
		if got := f.stateOf(r.ID, kind, "fetch"); got != checkout.StepSkipped {
			t.Fatalf("the %s fetch with no dependency changed is %s", kind, got)
		}
	}
	if w := f.worktree(r.ID, checkout.KindFold); w.Sha == nil || *w.Sha != sha2 {
		t.Fatalf("the fold worktree is at %v, want %s", w.Sha, sha2)
	}
	b, err := os.ReadFile(f.sys.volume + "/fold/a.go")
	if err != nil || string(b) != "package a // 2\n" {
		t.Fatalf("the fold's files: %q %v", b, err)
	}

	// A push that adds one dependency downloads that one only.
	f.repo.Commit("ticket/qits-1", "deps.txt", "a\nb\nc\n")
	f.fold(r, requests.Folded, map[string]string{"deps.txt": "a\nb\nc\n"})
	f.until("the third checkout is ready", func() bool {
		return f.worktree(r.ID, checkout.KindFold).Generation == 3 && f.all(r.ID, checkout.Ready)()
	})
	log := f.logOf(r.ID, checkout.KindFold, "fetch")
	if !strings.Contains(log, "cached a") || !strings.Contains(log, "cached b") ||
		strings.Contains(log, "downloading a") || strings.Contains(log, "downloading b") {
		t.Fatalf("the third fetch:\n%s", log)
	}
	if !strings.Contains(log+f.logOf(r.ID, checkout.KindSource, "fetch"), "downloading c") {
		t.Fatalf("nothing downloaded c:\n%s", log)
	}
	noToken(t, f.sys.volume)
}

// The other acceptance criterion: two automations run at the same time,
// each in a worktree of its own, and neither touches the other's files.
func TestTwoAutomationsRunAtTheSameTimeInWorktreesOfTheirOwn(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.repo.Commit("main", ".config/qits/release-steps.yml", strings.Replace(stepsYML,
		"      mkdir -p /workspace/cache/deps\n",
		"      mkdir -p /workspace/cache/deps\n      name=$(basename \"$QITS_WORKTREE\")\n      for n in 1 2 3; do echo \"$name\" > \"own-$name-$n\"; echo \"$name\" >> deps.txt; sleep 0.2; done\n      git checkout -q -- deps.txt\n", 1))
	r := f.open(requests.Pending)
	f.fold(r, requests.Folded, nil)
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	f.sys.mu.Lock()
	f.sys.most = 0
	f.sys.mu.Unlock()
	f.s.AutomationSteps = func(string) ([]dsl.PlanStep, bool) { return nil, true }

	if _, err := f.s.RunAutomation(f.ctx, r.ID, "version-bump", f.mergedSha(r.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.RunAutomation(f.ctx, r.ID, "screenshots", f.mergedSha(r.ID)); err != nil {
		t.Fatal(err)
	}
	f.until("both automations are ready", f.all(r.ID, checkout.Ready))
	f.sys.mu.Lock()
	most := f.sys.most
	f.sys.mu.Unlock()
	if most < 2 {
		t.Fatalf("at most %d steps ran at the same time", most)
	}
	names := map[string]string{"version-bump": "screenshots", "screenshots": "version-bump"}
	for _, w := range f.view(r.ID).Worktrees {
		if w.Kind != checkout.KindAutomation {
			continue
		}
		dir := strings.Replace(w.Path, "/workspace", f.sys.volume, 1)
		base := w.Path[strings.LastIndex(w.Path, "/")+1:]
		own := strings.SplitN(base, "-", 3)
		kind := own[0]
		if len(own) == 3 {
			kind = own[0] + "-" + own[1]
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var mine int
		for _, e := range entries {
			if strings.Contains(e.Name(), names[kind]) {
				t.Fatalf("%s holds %s", w.Path, e.Name())
			}
			if strings.HasPrefix(e.Name(), "own-") {
				mine++
			}
		}
		if mine != 3 {
			t.Fatalf("%s holds %d of its own files", w.Path, mine)
		}
		if status := gitserver.Git(t, dir, "status", "--porcelain", "--", "deps.txt"); status != "" {
			t.Fatalf("%s: %s", w.Path, status)
		}
	}
	// An automation's worktree does not follow the fold: the next run, at
	// the new fold, moves it.
	sha := f.fold(r, requests.Folded, map[string]string{"b.txt": "b\n"})
	for _, kind := range []string{"version-bump", "screenshots"} {
		if gen, err := f.s.RunAutomation(f.ctx, r.ID, kind, sha); err != nil || gen != 2 {
			t.Fatalf("%s: %d %v", kind, gen, err)
		}
	}
	f.until("the automations moved", func() bool {
		for _, w := range f.view(r.ID).Worktrees {
			if w.Kind == checkout.KindAutomation && w.Generation != 2 {
				return false
			}
		}
		return f.all(r.ID, checkout.Ready)()
	})
}

func noToken(t *testing.T, root string) {
	t.Helper()
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		if b, err := os.ReadFile(p); err == nil && strings.Contains(string(b), gitserver.Token) {
			t.Errorf("the token is in %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A build step runs the repository's code on the volume. When it plants a
// hook in the object store, the next checkout, which holds a token, finds
// it before git runs, puts the store back, and runs again; the build gets
// no token.
func TestABuildThatPlantsAHookDoesNotReachTheNextCheckout(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.repo.Commit("main", ".config/qits/release-steps.yml", strings.Replace(stepsYML, "    script: 'true'\n",
		"    script: |\n      printf '[core]\\n\\thooksPath = /workspace/fold/hooks\\n' >> /workspace/git/config\n", 1))
	r := f.open(requests.Pending)
	f.fold(r, requests.Folded, nil)
	f.until("the first build is done", f.all(r.ID, checkout.Ready))
	if f.stateOf(r.ID, checkout.KindFold, "build") != checkout.StepSucceeded {
		t.Fatalf("the build: %s", f.describe())
	}
	b, _ := os.ReadFile(f.sys.volume + "/git/config")
	if !strings.Contains(string(b), "hooksPath") {
		t.Fatalf("the build did not plant its hook:\n%s", b)
	}
	f.fold(r, requests.Folded, map[string]string{"b.go": "package b\n"})
	f.until("the second build is done", func() bool {
		return f.worktree(r.ID, checkout.KindFold).Generation == 2 && f.all(r.ID, checkout.Ready)()
	})
	if s := f.step(r.ID, checkout.KindFold, "checkout"); s.Attempt != 2 || s.State != checkout.StepSucceeded {
		t.Fatalf("the checkout after the build did not find the hook: %+v", s)
	}
	for _, l := range f.sys.leaseList() {
		if _, ok := l.Env["QITS_TOKEN"]; ok && strings.Contains(l.Env["QITS_RELEASE_STEP"], "prologue: build/") {
			t.Fatal("a build step got a token")
		}
	}
	noToken(t, f.sys.volume)
}

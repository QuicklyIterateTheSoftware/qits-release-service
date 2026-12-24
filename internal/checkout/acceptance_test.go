package checkout_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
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
			return s.State.String()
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
	if v.Volume == nil || v.Volume.State.String() != apigen.ReleaseVolumeStateHeld.String() || v.Volume.WorkKey != "rel-qx-rr-1" {
		t.Fatalf("volume: %+v", v.Volume)
	}
	if len(v.Worktrees) != 2 {
		t.Fatalf("worktrees: %+v", v.Worktrees)
	}
	stores := 0
	for _, kind := range []string{apigen.ReleaseWorktreeKindFold.String(), apigen.ReleaseWorktreeKindSource.String()} {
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
	if f.stateOf(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check lockfile origins") != apigen.ReleaseStepStateSucceeded.String() {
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
		return f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()).Generation == 2 && f.all(r.ID, checkout.Ready)()
	})
	for _, kind := range []string{apigen.ReleaseWorktreeKindFold.String(), apigen.ReleaseWorktreeKindSource.String()} {
		log := f.logOf(r.ID, kind, "checkout")
		if strings.Contains(log, "making the request's object store") || !strings.Contains(log, "fetching only what the object store lacks") {
			t.Fatalf("the second %s checkout:\n%s", kind, log)
		}
		// Told its key did not change, it finds what it fetched in the
		// worktree and fetches nothing (qits-3976).
		if got, log := f.stateOf(r.ID, kind, "fetch"), f.logOf(r.ID, kind, "fetch"); got != apigen.ReleaseStepStateSucceeded.String() ||
			!strings.Contains(log, "nothing is fetched") || strings.Contains(log, "downloading") {
			t.Fatalf("the %s fetch with no dependency changed is %s:\n%s", kind, got, log)
		}
	}
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); w.Sha == nil || *w.Sha != sha2 {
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
		return f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()).Generation == 3 && f.all(r.ID, checkout.Ready)()
	})
	log := f.logOf(r.ID, apigen.ReleaseWorktreeKindFold.String(), "fetch")
	if !strings.Contains(log, "cached a") || !strings.Contains(log, "cached b") ||
		strings.Contains(log, "downloading a") || strings.Contains(log, "downloading b") {
		t.Fatalf("the third fetch:\n%s", log)
	}
	if !strings.Contains(log+f.logOf(r.ID, apigen.ReleaseWorktreeKindSource.String(), "fetch"), "downloading c") {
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
		if w.Kind.String() != apigen.ReleaseWorktreeKindAutomation.String() {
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
			if w.Kind.String() == apigen.ReleaseWorktreeKindAutomation.String() && w.Generation != 2 {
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

// qlana-rr-49 on 2026-12-15 (qits-3976): the fold's node_modules lost .bin
// after its install succeeded, the next move skipped the install for an
// unchanged lockfile, and the build failed "prettier: not found". Now the
// install, told its key did not change, finds .bin gone and runs again.
// Every step runs for real.
func TestAnInstallWhoseOutputIsGoneRunsAgain(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.repo.Commit("main", ".config/qits/release-steps.yml", `dependencies:
  - name: fetch
    key: [deps.txt]
    script: |
      echo installing
      mkdir -p node_modules/.bin
      printf '#!/bin/sh\necho tool ran\n' > node_modules/.bin/tool
      chmod +x node_modules/.bin/tool
build:
  - name: build
    memory: 100
    script: 'true'
`)
	r, _ := f.folded()
	f.until("the first checkout is ready", f.all(r.ID, checkout.Ready))
	if log := f.logOf(r.ID, apigen.ReleaseWorktreeKindFold.String(), "fetch"); !strings.Contains(log, "installing") {
		t.Fatalf("the first install:\n%s", log)
	}

	// No key file changes, and everything is still there: nothing is installed.
	f.fold(f.request(r.ID), requests.Folded, map[string]string{"a.txt": "a"})
	f.until("the second checkout is ready", func() bool {
		return f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()).Generation == 2 && f.all(r.ID, checkout.Ready)()
	})
	if log := f.logOf(r.ID, apigen.ReleaseWorktreeKindFold.String(), "fetch"); strings.Contains(log, "installing") || !strings.Contains(log, "nothing is fetched") {
		t.Fatalf("the second install:\n%s", log)
	}

	// .bin goes; the key does not change.
	if err := os.RemoveAll(filepath.Join(f.sys.volume, "fold", "node_modules", ".bin")); err != nil {
		t.Fatal(err)
	}
	f.fold(f.request(r.ID), requests.Folded, map[string]string{"b.txt": "b"})
	f.until("the third checkout is ready", func() bool {
		return f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()).Generation == 3 && f.all(r.ID, checkout.Ready)()
	})
	log := f.logOf(r.ID, apigen.ReleaseWorktreeKindFold.String(), "fetch")
	if !strings.Contains(log, "installing") || !strings.Contains(log, "./node_modules/.bin") {
		t.Fatalf("the third install:\n%s", log)
	}
	if _, err := os.Stat(filepath.Join(f.sys.volume, "fold", "node_modules", ".bin", "tool")); err != nil {
		t.Fatal(err)
	}
}

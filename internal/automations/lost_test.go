package automations

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// borrowed is a release fixture whose filled store borrows the mirror (the
// fold's worktree ref). No pause of a fetch waits.
func borrowed(t *testing.T) *releaseFixture {
	t.Helper()
	was := fetchPauses
	fetchPauses = []time.Duration{0, 0, 0}
	t.Cleanup(func() { fetchPauses = was })
	f := newReleaseFixture(t)
	f.ref("refs/qits/worktrees/fold", f.fold)
	return f
}

func (f *releaseFixture) ref(name, commit string) {
	f.t.Helper()
	gitserver.Git(f.t, f.store, "update-ref", name, commit)
}

// sync brings the mirror up to the githost.
func (f *releaseFixture) sync() {
	f.t.Helper()
	setWritable(f.t, f.mirror, true)
	gitserver.Git(f.t, f.mirror, "fetch", "--quiet", "origin")
}

// unmount takes the mirror away; mount brings it back.
func (f *releaseFixture) unmount() {
	f.t.Helper()
	setWritable(f.t, f.mirror, true)
	if err := os.Rename(f.mirror, f.mirror+".gone"); err != nil {
		f.t.Fatal(err)
	}
}

func (f *releaseFixture) mount() {
	f.t.Helper()
	if err := os.Rename(f.mirror+".gone", f.mirror); err != nil {
		f.t.Fatal(err)
	}
}

// worktree makes the store's worktree of a commit, with its ref, and answers
// its HEAD's file.
func (f *releaseFixture) worktree(name, commit string) string {
	f.t.Helper()
	gitserver.Git(f.t, f.store, "worktree", "add", "--quiet", "--no-checkout", "--detach", filepath.Join(f.t.TempDir(), name), commit)
	f.ref("refs/qits/worktrees/src/"+name, commit)
	return filepath.Join(f.store, "worktrees", name, "HEAD")
}

func (f *releaseFixture) file(path string) string {
	f.t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		f.t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func (f *releaseFixture) has(name string) bool {
	f.t.Helper()
	_, err := os.Lstat(filepath.Join(f.store, name))
	return err == nil
}

// passes runs the step: the release commit is pushed.
func (f *releaseFixture) passes() {
	f.t.Helper()
	if code := f.run(); code != 0 {
		f.t.Fatalf("%d %s", code, f.stderr.String())
	}
}

// fails runs the step against a githost that does not serve it: what the
// next try needs is still there.
func (f *releaseFixture) fails() {
	f.t.Helper()
	if code := f.run(); code != ExitPushRefused {
		f.t.Fatalf("%d %s", code, f.stderr.String())
	}
	if !f.has("objects/info/alternates") || !f.has(lostFile) {
		f.t.Fatal("a failed step left no alternates line or no record")
	}
	if strings.Contains(f.stderr.String(), "alternate object path") {
		f.t.Fatalf("the failure is told as the missing mirror's: %s", f.stderr.String())
	}
}

// standsAlone checks that the store holds all it names, without a mirror.
func (f *releaseFixture) standsAlone() {
	f.t.Helper()
	for _, name := range []string{"objects/info/alternates", lostFile, lostFile + ".new"} {
		if f.has(name) {
			f.t.Fatalf("the store keeps %s", name)
		}
	}
	gitserver.Git(f.t, f.store, "fsck", "--connectivity-only")
}

// names checks what a ref of the store names; "" is no ref.
func (f *releaseFixture) names(ref, commit string) {
	f.t.Helper()
	if got := gitserver.Git(f.t, f.store, "rev-parse", "--verify", "--quiet", ref); got != commit {
		f.t.Fatalf("%s is at %q, want %q", ref, got, commit)
	}
}

// The mirror goes, and nothing the store names was in it alone but the fold.
func TestAStoreWhoseMirrorIsGoneStandsAlone(t *testing.T) {
	f := borrowed(t)
	f.unmount()
	f.passes()
	f.standsAlone()
	f.names("refs/qits/worktrees/fold", f.fold)
	if f.isShallow() || f.commits(f.store, f.fold) != f.commits(f.remote.Bare(), f.fold) {
		t.Fatal("the store was cut")
	}
	f.passes() // a repeat
	if strings.Contains(f.stderr.String(), "mirror") {
		t.Fatalf("a whole store was repaired again: %s", f.stderr.String())
	}
}

// Also where the line dangles and no ref or HEAD is broken.
func TestADanglingLineWithNothingLost(t *testing.T) {
	f := borrowed(t)
	gitserver.Git(t, f.store, "repack", "-a", "-d", "-q")
	f.unmount()
	f.passes()
	f.standsAlone()
	f.names("refs/qits/worktrees/fold", f.fold)
}

// main was ahead of the fold in the mirror alone: the checkout's own ref goes
// (its next run fetches it).
func TestTheCheckoutsMainOnlyInTheGoneMirror(t *testing.T) {
	f := borrowed(t)
	main := f.remote.Commit("main", "other", "ahead\n")
	f.sync()
	f.ref(checkMain, main)
	f.unmount()
	f.passes()
	f.standsAlone()
	f.names(checkMain, "")
}

// Another worktree's commits were in the mirror alone: its ref and HEAD come
// back whole, a symbolic HEAD and one behind a link stay as they are.
func TestAnotherWorktreeOnlyInTheGoneMirror(t *testing.T) {
	f := borrowed(t)
	commit := f.remote.Commit("ticket/a", "a", "1\n")
	f.sync()
	head := f.worktree("a", commit)
	headOnly := f.worktree("b", commit)
	gitserver.Git(t, f.store, "update-ref", "-d", "refs/qits/worktrees/src/b")
	symbolic := f.worktree("c", f.fold)
	if err := os.WriteFile(symbolic, []byte("ref: refs/heads/none\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "HEAD")
	if err := os.WriteFile(outside, []byte(strings.Repeat("ab", 20)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	linked := f.worktree("d", f.fold)
	if err := os.Remove(linked); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../HEAD", linked); err != nil {
		t.Fatal(err)
	}
	f.unmount()
	f.passes()
	f.standsAlone()
	f.names("refs/qits/worktrees/src/a", commit)
	f.names("refs/qits/worktrees/src/b", "")
	if f.file(head) != commit || f.file(headOnly) != commit || f.file(symbolic) != "ref: refs/heads/none" {
		t.Fatalf("the HEADs: %s, %s, %s", f.file(head), f.file(headOnly), f.file(symbolic))
	}
	if to, err := os.Readlink(linked); err != nil || to != "../../HEAD" {
		t.Fatalf("the link: %q %v", to, err)
	}
}

// ownTip gives the store a worktree whose tip it holds itself and whose
// parent is in the mirror alone.
func (f *releaseFixture) ownTip() (head, tip string) {
	f.t.Helper()
	f.remote.Commit("ticket/a", "big", strings.Repeat("a line\n", 1000))
	f.sync()
	tip = f.remote.Commit("ticket/a", "a", "2\n")
	gitserver.Git(f.t, f.store, "fetch", "--quiet", "--no-tags", f.remote.Bare(), "+refs/heads/ticket/a:refs/qits/worktrees/src/a")
	return f.worktree("a", tip), tip
}

// git's check passes a tip that is there; the history below it is looked at.
func TestATipWhoseParentWasOnlyInTheGoneMirror(t *testing.T) {
	f := borrowed(t)
	head, tip := f.ownTip()
	f.unmount()
	f.passes()
	f.standsAlone()
	f.names("refs/qits/worktrees/src/a", tip)
	if f.file(head) != tip || f.commits(f.store, tip) != f.commits(f.remote.Bare(), tip) {
		t.Fatal("the worktree's history is not whole")
	}
}

// A shallow store whose first ref dangles is still seen as a shallow one: its
// fold comes with its parent alone, and what else it names is whole.
func TestAShallowStoreWhoseFirstRefDangles(t *testing.T) {
	f := history(t)
	f.passes()
	if !f.isShallow() {
		t.Fatal("the fixture's store is not shallow")
	}
	commit := f.remote.Commit("ticket/a", "a", "1\n")
	f.sync()
	alternates := filepath.Join(f.store, "objects", "info", "alternates")
	if err := os.WriteFile(alternates, []byte(f.mirror+"/objects\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.ref("refs/first", commit)
	head := f.worktree("a", commit)
	f.unmount()
	for range 3 {
		f.fold = f.remote.Commit(foldBranch, "g", f.fold)
	}
	f.env["QITS_CI_SHA"] = f.fold
	f.passes()
	f.standsAlone()
	if !f.isShallow() || f.commits(f.store, f.fold) != 2 {
		t.Fatalf("the store holds %d commits of the fold, want 2", f.commits(f.store, f.fold))
	}
	f.names("refs/first", commit)
	if f.file(head) != commit || f.commits(f.store, commit) != f.commits(f.remote.Bare(), commit) {
		t.Fatal("the worktree's history is not whole")
	}
}

// The githost is away at the fold's fetch, refuses it, or goes between it
// and a lost commit's: the step fails, and the next try repairs all.
func TestARepairCutShortIsRepeated(t *testing.T) {
	for name, away := range map[string]func(*front){
		"down":               func(fr *front) { fr.status.Store(http.StatusServiceUnavailable) },
		"refuses":            func(fr *front) { fr.status.Store(http.StatusForbidden) },
		"cut off":            func(fr *front) { fr.cut.Store(100) },
		"cut off in between": func(fr *front) { fr.pass.Store(1); fr.cut.Store(100) },
	} {
		t.Run(name, func(t *testing.T) {
			f := borrowed(t)
			head, tip := f.ownTip()
			fr := f.behind()
			f.unmount()
			away(fr)
			f.fails()
			if f.file(head) != strings.TrimSpace(lostHead) {
				t.Fatalf("HEAD: %s", f.file(head))
			}
			record := f.file(filepath.Join(f.store, lostFile))
			for _, line := range []string{tip + " refs/qits/worktrees/src/a", tip + " worktrees/a/HEAD"} {
				if !strings.Contains(record+"\n", line+"\n") {
					t.Fatalf("the record lacks %q:\n%s", line, record)
				}
			}
			f.fails() // the same again, from the record
			if got := f.file(filepath.Join(f.store, lostFile)); got != record && name != "cut off in between" {
				t.Fatalf("the record was\n%s\nand is\n%s", record, got)
			}
			// A lock that a killed step left.
			lock := filepath.Join(f.store, "refs/qits/worktrees/src/a.lock")
			if err := os.MkdirAll(filepath.Dir(lock), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(lock, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			fr.status.Store(0)
			fr.pass.Store(0)
			fr.cut.Store(0)
			f.passes()
			f.standsAlone()
			f.names("refs/qits/worktrees/src/a", tip)
			if f.file(head) != tip {
				t.Fatalf("HEAD: %s", f.file(head))
			}
		})
	}
}

// The next try runs where the mirror is mounted: what was taken out is back,
// and the store borrows on.
func TestARepairCutShortEndsWithTheMirrorBack(t *testing.T) {
	f := borrowed(t)
	head, tip := f.ownTip()
	fr := f.behind()
	f.unmount()
	fr.status.Store(http.StatusServiceUnavailable)
	f.fails()
	fr.status.Store(0)
	f.mount()
	f.passes()
	f.names("refs/qits/worktrees/src/a", tip)
	if f.file(head) != tip || f.has(lostFile) || !f.has("objects/info/alternates") {
		t.Fatalf("HEAD %s, record %t", f.file(head), f.has(lostFile))
	}
}

// A record with no alternates line: it is repaired too. A ref and a HEAD that
// name a commit by now stay, a worktree that went stays away, and a line that
// is no entry is passed over.
func TestWhatARecordPutsBack(t *testing.T) {
	f := borrowed(t)
	gitserver.Git(t, f.store, "repack", "-a", "-d", "-q")
	if err := os.Remove(filepath.Join(f.store, "objects", "info", "alternates")); err != nil {
		t.Fatal(err)
	}
	lost := f.remote.Commit("ticket/a", "a", "1\n")
	moved, taken := f.worktree("moved", f.fold), f.worktree("taken", f.fold)
	if err := os.WriteFile(taken, []byte(lostHead), 0o644); err != nil {
		t.Fatal(err)
	}
	config := f.file(filepath.Join(f.store, "config"))
	record := ""
	for _, name := range []string{
		"refs/qits/worktrees/src/moved", "worktrees/moved/HEAD", "worktrees/taken/HEAD", "worktrees/went/HEAD", "refs/qits/worktrees/src/a",
		"config", "refs/../config", "refs/x/../../config", "/etc/x", "worktrees/../HEAD", "worktrees/a/b/HEAD", "refs/", "refs//x", "",
	} {
		record += lost + " " + name + "\n"
	}
	record += "HEAD refs/short\n" + lost + "\n" + lost[:39] + " refs/short\n"
	if err := os.WriteFile(filepath.Join(f.store, lostFile), []byte(record), 0o644); err != nil {
		t.Fatal(err)
	}
	f.passes()
	f.standsAlone()
	f.names("refs/qits/worktrees/src/moved", f.fold)
	f.names("refs/qits/worktrees/src/a", lost)
	f.names("refs/short", "")
	if f.file(moved) != f.fold || f.file(taken) != lost || f.has("worktrees/went") || f.has("refs/x") {
		t.Fatalf("moved %s, taken %s", f.file(moved), f.file(taken))
	}
	if f.file(filepath.Join(f.store, "config")) != config {
		t.Fatal("the store's configuration was written")
	}
}

// A commit the githost no longer has is left out, and said; the others come.
func TestALostCommitTheGithostNoLongerHas(t *testing.T) {
	f := borrowed(t)
	rewritten := f.remote.Commit("ticket/a", "a", "1\n")
	kept := f.remote.Commit("ticket/b", "b", "1\n")
	f.sync()
	head, other := f.worktree("a", rewritten), f.worktree("b", kept)
	gitserver.Git(t, f.remote.Bare(), "update-ref", "-d", "refs/heads/ticket/a")
	gitserver.Git(t, f.remote.Bare(), "prune", "--expire=now")
	f.unmount()
	f.passes()
	// Not fsck: it minds the HEAD of the worktree that is left out, and its reflog.
	gitserver.Git(t, f.store, "rev-list", "--objects", "--all", "--quiet")
	if f.has("objects/info/alternates") || f.has(lostFile) {
		t.Fatal("the store keeps the alternates line or the record")
	}
	f.names("refs/qits/worktrees/src/a", "")
	f.names("refs/qits/worktrees/src/b", kept)
	if f.file(head) != strings.TrimSpace(lostHead) || f.file(other) != kept {
		t.Fatalf("the HEADs: %s, %s", f.file(head), f.file(other))
	}
	for _, name := range []string{"refs/qits/worktrees/src/a", "worktrees/a/HEAD"} {
		if !strings.Contains(f.stderr.String(), "\nqits-release: the githost no longer has "+rewritten+" ("+name+")") {
			t.Fatalf("%s is not told: %s", name, f.stderr.String())
		}
	}
	if strings.Contains(f.stderr.String(), "trying again") {
		t.Fatalf("a missing commit is taken for a cut-off: %s", f.stderr.String())
	}
}

// The repair stays within the step's time, and a call that the time ended
// takes no ref for lost.
func TestARepairOutOfTimeTakesNothingOut(t *testing.T) {
	f := borrowed(t)
	f.unmount()
	r := &repo{dir: f.store, timeout: time.Minute, end: time.Now().Add(-time.Second)}
	if _, err := r.whole(f.fold); err == nil {
		t.Fatal("a call out of time says that the commit is lost")
	}
	if _, err := r.takeOut(); err == nil || f.has(lostFile) {
		t.Fatalf("%v, record %t", err, f.has(lostFile))
	}
}

// The publish step repairs the store as the release commit step does.
func TestThePublishStandsAloneWhereTheMirrorIsGone(t *testing.T) {
	f := newFixture(t, "entity-diagram", []string{"docs/entities.puml"}, "docs/entities.puml", "old\n")
	mirror := filepath.Join(t.TempDir(), "x.git")
	lost := f.remote.Commit("ticket/a", "a", "1\n")
	gitserver.Git(t, "", "clone", "--quiet", "--mirror", "--", f.remote.Bare(), mirror)
	store := filepath.Join(f.volume, "git")
	alternates := filepath.Join(store, "objects", "info", "alternates")
	f.write(store, "objects/info/alternates", mirror+"/objects\n")
	gitserver.Git(t, store, "update-ref", "refs/qits/worktrees/src/a", lost)
	if err := os.RemoveAll(mirror); err != nil {
		t.Fatal(err)
	}
	f.write(f.wt, "docs/entities.puml", "new\n")
	if code := f.publish(); code != 0 || f.summary().Commit == nil {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	if _, err := os.Stat(alternates); err == nil {
		t.Fatal("the store keeps the alternates line")
	}
	gitserver.Git(t, store, "fsck", "--connectivity-only")
	if got := gitserver.Git(t, store, "rev-parse", "refs/qits/worktrees/src/a"); got != lost {
		t.Fatalf("the worktree's ref is at %s", got)
	}
}

// What git says of the missing mirror is not told as why a call failed, and
// a repository's name in it is no cut-off.
func TestTheMissingMirrorIsNotWhyACallFailed(t *testing.T) {
	f := borrowed(t)
	gone := filepath.Join(t.TempDir(), "ssl_error_syscall.git", "objects")
	if err := os.WriteFile(filepath.Join(f.store, "objects", "info", "alternates"), []byte(gone+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := &repo{dir: f.store, timeout: time.Minute}
	_, err := r.git(nil, "cat-file", "commit", f.fold)
	if err == nil || cutOff(err) || !strings.Contains(err.Error(), "fatal: ") || strings.Contains(err.Error(), gone) {
		t.Fatalf("%v", err)
	}
	said := "fatal: early EOF\nerror: unable to normalize alternate object path: " + gone + "\n" +
		"error: object directory " + gone + " does not exist; check .git/objects/info/alternates\n"
	if got := alternatesRule.ReplaceAllString(said, ""); got != "fatal: early EOF\n" {
		t.Fatalf("%q", got)
	}
}

package checkout_test

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// mount is the node git mirror path the store borrows in these tests.
const mount = dsl.NodeGitDir + "/p/r.git/objects"

// lackingBorrowed is the 2026-12-16 qplam-rr-47 case (qits-4030): the
// request's store borrows the node git mirror's objects, and the container
// made for it on ws-proof (target-2 here) while the runner updated does
// not see them. lacks says which container start lacks them, asked at each
// new request container by node and by how many were made there; the
// step "fetch" then stops as the prologue does (dsl.borrowedPrologue,
// tested in internal/dsl), naming path.
func lackingBorrowed(t *testing.T, path string, lacks func(node string, made int) bool) (*fixture, string, func(node string) int) {
	f := newFixture(t)
	tgt := onNodes(t, f, 2)
	f.clock()
	flag := filepath.Join(t.TempDir(), "lacks")
	f.repo.Commit("main", ".config/qits/release-steps.yml", "build:\n"+
		"  - name: fetch\n    memory: 1\n    script: |\n"+
		"      if [ -f '"+flag+"' ]; then echo \""+dsl.LacksBorrowedNote+" ("+path+"); it is made again\" >&2; exit "+
		"76; fi\n")
	f.sys.bound(map[string]int{"target-1": 0, "target-2": 1, "target-3": 0})
	var made [4]atomic.Int32
	tgt.Refuse = func(s target.Spec) error {
		node := f.sys.targetOf(s.WorkKey)
		i := int(node[len(node)-1] - '0')
		if lacks(node, int(made[i].Add(1))) {
			if err := os.WriteFile(flag, nil, 0o644); err != nil {
				t.Error(err)
			}
		} else {
			_ = os.Remove(flag)
		}
		return nil
	}
	r, _ := f.folded()
	f.until("it is held on ws-proof", func() bool {
		v := f.view(r.ID).Volume
		return v != nil && v.TargetName != nil && *v.TargetName == "target-2"
	})
	// fakeSystem counts held volumes even when their container ended, so allow 2
	// places to keep the node open for a replacement container.
	f.sys.bound(map[string]int{"target-1": 0, "target-2": 2, "target-3": 2})
	return f, r.ID, func(node string) int { return int(made[node[len(node)-1]-'0'].Load()) }
}

// A container that lacks what the store borrows is made again, and the
// step runs again in the new one; it never fails for it.
func TestAContainerThatLacksTheBorrowedObjectsIsMadeAgain(t *testing.T) {
	f, id, made := lackingBorrowed(t, mount, func(node string, n int) bool { return n == 1 })
	f.until("the request is ready", f.all(id, checkout.Ready))
	fetch := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "fetch")
	if fetch.State.String() != apigen.ReleaseStepStateSucceeded.String() || fetch.Attempt != 2 || made("target-2") != 2 || made("target-3") != 0 {
		t.Fatalf("fetch %+v; containers on ws-proof %d, elsewhere %d", fetch, made("target-2"), made("target-3"))
	}
	if v := f.view(id).Volume; *v.TargetName != "target-2" {
		t.Fatalf("moved: %+v", v)
	}
}

// A new container that lacks them too: the node cannot give them, so the
// request moves to a node with a free place and finishes there.
func TestARequestWhoseNewContainerLacksTheBorrowedObjectsTooMoves(t *testing.T) {
	f, id, made := lackingBorrowed(t, mount, func(node string, _ int) bool { return node == "target-2" })
	f.until("the request is ready", f.all(id, checkout.Ready))
	v := f.view(id).Volume
	if *v.TargetName != "target-3" || made("target-2") != 2 || made("target-3") == 0 {
		t.Fatalf("%+v; containers on ws-proof %d, elsewhere %d", v, made("target-2"), made("target-3"))
	}
	if fetch := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "fetch"); fetch.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("fetch %+v", fetch)
	}
	f.sys.mu.Lock()
	defer f.sys.mu.Unlock()
	if strings.Join(f.sys.named, ",") != "target-3" {
		t.Fatalf("named %v", f.sys.named)
	}
}

// It never loops: a container made again, a move, and then the step fails,
// naming the missing mount. The count is kept in the store and adds up
// over the move.
func TestAStepWhoseContainersNeverSeeTheBorrowedObjectsFails(t *testing.T) {
	f, id, made := lackingBorrowed(t, mount, func(string, int) bool { return true })
	f.until("the fold fails", func() bool {
		return f.worktree(id, apigen.ReleaseWorktreeKindFold.String()).State.String() == checkout.Failed
	})
	fetch := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "fetch")
	if fetch.State.String() != apigen.ReleaseStepStateFailed.String() || !strings.Contains(detail(fetch.Detail), mount) || !strings.Contains(detail(fetch.Detail), "ran again 2 times") {
		t.Fatalf("fetch %+v %s", fetch, detail(fetch.Detail))
	}
	if made("target-2") != 2 || made("target-3") != 1 {
		t.Fatalf("containers on ws-proof %d, elsewhere %d", made("target-2"), made("target-3"))
	}
	run, err := f.q.GetStepRun(f.ctx, fetch.ID)
	if err != nil {
		t.Fatal(err)
	}
	sum, err := f.q.StepBorrowRetries(f.ctx, store.StepBorrowRetriesParams{WorktreeID: run.WorktreeID, Phase: run.Phase, Step: run.Step, Owner: run.Owner})
	if err != nil || sum != 2 {
		t.Fatalf("borrow retries %d %v", sum, err)
	}
}

// A path the step names that is no mount of the node git mirror is not
// acted on: the step fails as any step that exited 76, in its one
// container.
func TestAPathOutsideTheNodeMirrorIsNoMissingMount(t *testing.T) {
	f, id, made := lackingBorrowed(t, "/elsewhere/r.git/objects", func(string, int) bool { return true })
	f.until("the fold fails", func() bool {
		return f.worktree(id, apigen.ReleaseWorktreeKindFold.String()).State.String() == checkout.Failed
	})
	fetch := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "fetch")
	if fetch.State.String() != apigen.ReleaseStepStateFailed.String() || fetch.Attempt != 1 || !strings.Contains(detail(fetch.Detail), "exited with 76") || made("target-2") != 1 {
		t.Fatalf("fetch %+v %s; containers %d", fetch, detail(fetch.Detail), made("target-2"))
	}
}

package checkout_test

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// lackingBorrowed is the 2026-12-16 qplam-rr-47 case (qits-4030): the
// request's store borrows the node git mirror's objects, and the container
// made for it on ws-proof (target-2 here) while the runner updated does
// not see them. seen says which container start sees them: it is asked at
// each new request container, by node and by how many were made there.
func lackingBorrowed(t *testing.T, seen func(node string, made int) bool) (*fixture, string, func(node string) int) {
	f := newFixture(t)
	tgt := onNodes(t, f, 2)
	f.clock()
	mirror := filepath.Join(t.TempDir(), "qits-node-git", "p", "r.git", "objects")
	f.repo.Commit("main", ".config/qits/release-steps.yml", "build:\n"+
		"  - name: borrow\n    memory: 1\n    script: |\n"+
		"      mkdir -p \"$QITS_RELEASE_ROOT/git/objects/info\"\n"+
		"      echo '"+mirror+"' > \"$QITS_RELEASE_ROOT/git/objects/info/alternates\"\n"+
		"  - name: fetch\n    memory: 1\n    script: 'true'\n")
	f.sys.bound(map[string]int{"target-1": 0, "target-2": 1, "target-3": 0})
	var made [4]atomic.Int32
	tgt.Refuse = func(s target.Spec) error {
		node := f.sys.targetOf(s.WorkKey)
		i := int(node[len(node)-1] - '0')
		if seen(node, int(made[i].Add(1))) {
			if err := os.MkdirAll(mirror, 0o755); err != nil {
				t.Error(err)
			}
		} else {
			_ = os.RemoveAll(mirror)
		}
		return nil
	}
	r, _ := f.folded()
	f.until("it is held on ws-proof", func() bool {
		v := f.view(r.ID).Volume
		return v != nil && v.TargetID != nil && *v.TargetID == "target-2"
	})
	f.sys.bound(map[string]int{"target-1": 0, "target-2": 1, "target-3": 1})
	return f, r.ID, func(node string) int { return int(made[node[len(node)-1]-'0'].Load()) }
}

// A container that lacks what the store borrows is made again, and the
// step runs again in the new one; it never fails for it.
func TestAContainerThatLacksTheBorrowedObjectsIsMadeAgain(t *testing.T) {
	f, id, made := lackingBorrowed(t, func(node string, n int) bool { return n > 1 })
	f.until("the request is ready", f.all(id, checkout.Ready))
	fetch := f.step(id, checkout.KindFold, "fetch")
	if fetch.State != checkout.StepSucceeded || fetch.Attempt != 2 || made("target-2") != 2 || made("target-3") != 0 {
		t.Fatalf("fetch %+v; containers on ws-proof %d, elsewhere %d", fetch, made("target-2"), made("target-3"))
	}
	if v := f.view(id).Volume; *v.TargetID != "target-2" {
		t.Fatalf("moved: %+v", v)
	}
}

// A new container that lacks them too: the node cannot give them, so the
// request moves to a node with a free place and finishes there.
func TestARequestWhoseNewContainerLacksTheBorrowedObjectsTooMoves(t *testing.T) {
	f, id, made := lackingBorrowed(t, func(node string, _ int) bool { return node != "target-2" })
	f.until("the request is ready", f.all(id, checkout.Ready))
	v := f.view(id).Volume
	if *v.TargetID != "target-3" || made("target-2") != 2 || made("target-3") == 0 {
		t.Fatalf("%+v; containers on ws-proof %d, elsewhere %d", v, made("target-2"), made("target-3"))
	}
	if fetch := f.step(id, checkout.KindFold, "fetch"); fetch.State != checkout.StepSucceeded {
		t.Fatalf("fetch %+v", fetch)
	}
	f.sys.mu.Lock()
	defer f.sys.mu.Unlock()
	if strings.Join(f.sys.named, ",") != "target-3" {
		t.Fatalf("named %v", f.sys.named)
	}
}

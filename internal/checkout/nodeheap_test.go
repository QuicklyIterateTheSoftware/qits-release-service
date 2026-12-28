package checkout_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// heapLog is the log of a real step that ended by node's heap limit.
func heapLog(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("../failures/testdata/node-heap-561880.log")
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// qits-5647: a build that ends by node's own heap limit runs again once. When
// it ends so again, the reason of the step and of the request says so, and
// that this limit has to change.
func TestABuildOutOfNodesHeapRunsAgainOnceAndThenSaysSo(t *testing.T) {
	log := heapLog(t)
	f := newFixture(t)
	r, sha := f.building()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	f.red(r.ID, log)
	if run := f.run(s); run.Attempt != 2 || run.HeapRetries != 1 || run.State == apigen.ReleaseStepStateFailed.String() {
		t.Fatalf("it does not run again: %+v", run)
	}
	f.red(r.ID, log)
	run := f.run(s)
	if run.State != apigen.ReleaseStepStateFailed.String() || text(run.Failure) != checkout.FailMemory || run.Attempt != 2 {
		t.Fatalf("%+v %s", run, text(run.Failure))
	}
	v := f.verdictOf(r.ID, sha)
	if v.State != requests.VerdictRed || text(v.Reason) != checkout.FailMemory {
		t.Fatalf("%+v", v)
	}
	for _, d := range []string{text(run.Detail), text(v.Detail)} {
		if !strings.Contains(d, "it exited with 1: out of memory inside the process: node reached its own JavaScript heap limit") ||
			!strings.Contains(d, "Raise the heap limit") || !strings.Contains(d, "ended the same way") ||
			!strings.Contains(d, "ERR_WORKER_OUT_OF_MEMORY") || strings.Contains(d, "compiler error") {
			t.Fatalf("%s", d)
		}
	}
}

// One repeat in all: a step that ran again for its tests does not for node's
// heap, nor the other way round.
func TestNodesHeapAndFailedTestsGiveOneRepeatInAll(t *testing.T) {
	tests := "=== RUN   TestA\n    a_test.go:3: boom\n--- FAIL: TestA (0.00s)\nFAIL\n"
	for name, logs := range map[string][2]string{"tests first": {tests, heapLog(t)}, "heap first": {heapLog(t), tests}} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			r, _ := f.building()
			s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
			f.red(r.ID, logs[0])
			f.red(r.ID, logs[1])
			if run := f.run(s); run.State != apigen.ReleaseStepStateFailed.String() || run.Attempt != 2 {
				t.Fatalf("%+v", run)
			}
		})
	}
}

// A step that failed for a compiler error does not run again, though node ran
// out of heap beside it.
func TestACompilerErrorBesideNodesHeapDoesNotRunAgain(t *testing.T) {
	f := newFixture(t)
	r, _ := f.building()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	f.red(r.ID, "src/a.ts:3:1 - error TS2304: Cannot find name 'x'.\n"+heapLog(t))
	run := f.run(s)
	if run.State != apigen.ReleaseStepStateFailed.String() || run.Attempt != 1 || text(run.Failure) != checkout.FailStep || !strings.Contains(text(run.Detail), "TS2304") {
		t.Fatalf("%+v %s", run, text(run.Detail))
	}
}

// nodeHeapSteps is a step that declares 6000 MB and uses 600 MB. Told the
// memory it runs under (heapFixture.request), it is a node whose heap is half
// of that: once the test left grown there, it needs 500 MB of heap. With
// always there it ends by node's heap whatever it has; the run after that
// fails with what the test left in then.
const nodeHeapSteps = "build:\n  - name: test\n    memory: 6000\n    script: |\n" +
	"      c=$QITS_MEMORY_CGROUP; echo 734003200 > \"$c/memory.current\"\n" +
	"      until [ -f \"$c/limit\" ]; do sleep 0.02; done\n" +
	"      read -r mb < \"$c/limit\"; rm \"$c/limit\"\n" +
	"      if [ -f \"$c/always\" ] || { [ -f \"$c/grown\" ] && [ \"$mb\" -lt 1000 ]; }; then\n" +
	"        if [ -f \"$c/then\" ]; then rm -f \"$c/always\" \"$c/grown\"; mv \"$c/then\" \"$c/now\"; fi\n" +
	"        echo 'FATAL ERROR: Reached heap limit Allocation failed - JavaScript heap out of memory'; exit 134\n" +
	"      fi\n" +
	"      if [ -f \"$c/now\" ]; then cat \"$c/now\"; exit 2; fi\n"

type heapFixture struct {
	*fixture
	cg string
	// during is called while the first attempt of a request runs.
	during func(store.ReleaseRequest)
}

func newHeapFixture(t *testing.T) *heapFixture {
	t.Helper()
	f := newFixture(t)
	tgt := f.usePipeline(4)
	tgt.Capacity = 20000
	ownVolumes(t, tgt)
	cg := fakeCgroup(t)
	tgt.Env = append(tgt.Env, "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
	f.repo.Commit("main", ".config/qits/release-steps.yml", nodeHeapSteps)
	return &heapFixture{fixture: f, cg: cg}
}

func (f *heapFixture) put(name, text string) {
	f.t.Helper()
	tmp := filepath.Join(f.cg, name+".tmp")
	if err := os.WriteFile(tmp, []byte(text), 0o644); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(f.cg, name)); err != nil {
		f.t.Fatal(err)
	}
}

// request runs the test step of a new request to its end, telling each
// attempt the memory it runs under, and answers the step and those figures.
func (f *heapFixture) request() (checkout.StepView, []int) {
	f.t.Helper()
	r, _ := f.folded()
	var ran []int
	f.untilLong("the test step ended", func() bool {
		for _, s := range f.steps(r.ID) {
			if s.Step != "test" {
				continue
			}
			if s.State == apigen.ReleaseStepStateRunning && s.MemoryMb != nil && int(s.Attempt) > len(ran) {
				ran = append(ran, int(*s.MemoryMb))
				if len(ran) == 1 && f.during != nil {
					f.during(r)
				}
				f.put("limit", fmt.Sprintln(*s.MemoryMb))
			}
			return s.State == apigen.ReleaseStepStateFailed || s.State == apigen.ReleaseStepStateSucceeded
		}
		return false
	})
	return f.testStep(r.ID), ran
}

// A node without a heap limit of its own sizes its heap by the container. Out
// of heap below the declared figure, the step runs again at that, and the next
// request starts with enough.
func TestNodesHeapBelowTheDeclaredFigureRunsAgainAtItAndTeaches(t *testing.T) {
	f := newHeapFixture(t)
	f.request()
	if s, ran := f.request(); s.State != apigen.ReleaseStepStateSucceeded || !slices.Equal(ran, []int{896}) {
		t.Fatalf("after a 600 MB peak it asks 896 MB: %v %+v", ran, s)
	}
	f.put("grown", "")
	if s, ran := f.request(); s.State != apigen.ReleaseStepStateSucceeded || !slices.Equal(ran, []int{896, 6000}) {
		t.Fatalf("it runs again once, at 6000 MB: %v %+v", ran, s)
	}
	if s, ran := f.request(); s.State != apigen.ReleaseStepStateSucceeded || len(ran) != 1 || ran[0] < 1000 || ran[0] >= 6000 {
		t.Fatalf("the next request starts with enough, below 6000 MB: %v %+v", ran, s)
	}
}

// One repeat in all, below the declared figure too, whatever ends the second
// run; the reason says at what memory it ran again.
func TestNodesHeapBelowTheDeclaredFigureGivesOneRepeatInAll(t *testing.T) {
	for name, then := range map[string]string{
		"heap":   "",
		"memory": "fatal error: runtime: out of memory\n",
		"test":   "=== RUN   TestA\n    a_test.go:3: boom\n--- FAIL: TestA (0.00s)\nFAIL\n",
	} {
		t.Run(name, func(t *testing.T) {
			f := newHeapFixture(t)
			f.request()
			f.put("always", "")
			if then != "" {
				f.put("then", then)
			}
			s, ran := f.request()
			if s.State != apigen.ReleaseStepStateFailed || !slices.Equal(ran, []int{896, 6000}) || s.Attempt != 2 {
				t.Fatalf("%v %+v", ran, s)
			}
			if d := detail(s.Detail); then == "" && (!strings.Contains(d, "It ran again once, at the 6000 MB it declares, and ended the same way") ||
				!strings.Contains(d, "more memory for the step may help too")) {
				t.Fatalf("%s", d)
			}
		})
	}
}

// At its declared figure the step runs again with the same memory, though
// another request taught it less meanwhile, and teaches nothing itself.
func TestNodesHeapAtTheDeclaredFigureKeepsTheMemoryAndTeachesNothing(t *testing.T) {
	f := newHeapFixture(t)
	f.put("always", "")
	f.during = func(r store.ReleaseRequest) {
		if _, err := f.s.DB.Exec(f.ctx, "insert into release_step_memory (repo_id, phase, step, owner, peak_mb, limit_mb, oom_killed, raise, probe) "+
			"values ($1, 'build', 'test', 'repository', 600, 6000, false, false, false)", r.RepoID); err != nil {
			t.Fatal(err)
		}
	}
	s, ran := f.request()
	if s.State != apigen.ReleaseStepStateFailed || !slices.Equal(ran, []int{6000, 6000}) {
		t.Fatalf("%v %+v", ran, s)
	}
	if d := detail(s.Detail); !strings.Contains(d, "It ran again once with the same memory and ended the same way") {
		t.Fatalf("%s", d)
	}
	if n := f.stepMemoryRows("test"); n != 1 {
		t.Fatalf("only the other request taught the step: %d samples", n)
	}
}

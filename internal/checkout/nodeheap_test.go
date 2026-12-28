package checkout_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/requests"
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

// nodeHeapSteps is a step that uses 700 MB, and once ends by node's heap when
// the test left heap-once there.
const nodeHeapSteps = "build:\n  - name: test\n    memory: 6000\n    script: |\n" +
	"      echo 734003200 > \"$QITS_MEMORY_CGROUP/memory.current\"\n" +
	"      if [ -f \"$QITS_MEMORY_CGROUP/heap-once\" ]; then rm \"$QITS_MEMORY_CGROUP/heap-once\"; echo 'FATAL ERROR: Reached heap limit Allocation failed - JavaScript heap out of memory'; exit 134; fi\n"

// The repeat asks the same memory, below what the step declares, and changes
// nothing in what it learned.
func TestTheRepeatForNodesHeapKeepsTheStepsMemory(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(4)
	tgt.Capacity = 20000
	ownVolumes(t, tgt)
	cg := fakeCgroup(t)
	tgt.Env = append(tgt.Env, "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
	f.repo.Commit("main", ".config/qits/release-steps.yml", nodeHeapSteps)
	for range checkout.LearnMinRuns {
		f.readyRequest()
	}
	learned := f.testStep(f.readyRequest())
	if learned.MemoryMb == nil || *learned.MemoryMb >= 6000 {
		t.Fatalf("it learned nothing: %+v", learned)
	}
	samples := func() (n int) {
		t.Helper()
		if err := f.s.DB.QueryRow(f.ctx, "select count(*) from release_step_memory where step = 'test'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := samples()
	if err := os.WriteFile(filepath.Join(cg, "heap-once"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	again := f.testStep(f.readyRequest())
	if again.State.String() != apigen.ReleaseStepStateSucceeded.String() || again.Attempt != 2 || again.MemoryMb == nil || *again.MemoryMb != *learned.MemoryMb {
		t.Fatalf("it runs again once at %d MB: %+v", *learned.MemoryMb, again)
	}
	if after := samples(); after != before {
		t.Fatalf("the repeat taught the step: %d samples, before %d", after, before)
	}
}

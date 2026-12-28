package checkout

import (
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/store"
)

// A run that ran again for node's heap has had its one repeat, whatever memory
// it had (qits-5647): a run queued by an older version kept the small figure.
func TestARunAgainForNodesHeapHasNoRepeatForItsMemory(t *testing.T) {
	run := store.ReleaseStepRun{MemoryMb: ptr(int32(896)), MemoryDeclaredMb: ptr(int32(6000))}
	if !underLearned(run) {
		t.Fatal("896 of 6000 MB is below the declared figure")
	}
	run.HeapRetries = 1
	if underLearned(run) {
		t.Fatal("it would run a third time")
	}
}

package checkout

import (
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// Which waits a move can end (qits-5342): at nodes-control a field says it, whatever the words
// name, and for a step's own memory the words do. The texts are those of nodes-control
// 2026.1229.73343.
func TestWaitsForRoomAtNodesControl(t *testing.T) {
	const asked = "no space available: 2048 MiB were asked for, and the most that a fitting node has free is "
	allotment := asked + "0 MiB for dev-qits-release. Its allotment on the node ws-proof is the reason: 45 %, which is 18432 MiB, "
	for _, c := range []struct {
		name, detail string
		room, step   int32
		need         int // 0: it waits for no room
		node         bool
	}{
		{"its container finds no memory", asked + "1200 MiB", 2048, 0, 2048, false},
		{"and its step needs more", asked + "1200 MiB", 2048, 6000, 6000, false},
		{"the allotment", allotment + "and its other containers have 17408 MiB of it", 2048, 0, 2048, false},
		{"the turn of another service", allotment + "is used up, and it is the turn of dev-qits-image-builder, which waits for memory there", 2048, 0, 2048, false},
		{"one named like a preparer", allotment + "is used up, and it is the turn of dev-qits-preparer, which waits for memory there", 2048, 0, 2048, false},
		{"its step finds no memory", "its container waits for 6000 MB of release memory: no space available: 6000 MiB were asked for, and the most that a fitting node has free is 1200 MiB", 6000, 6000, 6000, false},
		{"a maintenance", "no space available. The node ws-proof is in maintenance until 18:00Z", 2048, 0, 1000, true},
		{"the same words without the field", asked + "1200 MiB", 0, 0, 0, false},
		{"a step without the field", "its container waits for 6000 MB of release memory", 0, 6000, 6000, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			run := store.ReleaseStepRun{State: apigen.ReleaseStepStateLeased.String(), Detail: ptr("Waiting: " + c.detail)}
			if c.room > 0 {
				run.WaitRoomMb = &c.room
			}
			if c.step > 0 {
				run.MemoryMb = &c.step
			}
			got, ok := waitsForRoom([]store.ReleaseStepRun{run})
			if ok != (c.need > 0) || got.needMB != c.need || got.node != c.node {
				t.Errorf("%+v, %v", got, ok)
			}
		})
	}
}

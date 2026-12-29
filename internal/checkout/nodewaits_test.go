package checkout

import (
	"context"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// Which waits a move can end (qits-5342): at nodes-control a field says it, whatever the words
// name, and in a lease the words do, as before. The texts are those of nodes-control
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
		{"in a lease", "its container waits for 6000 MB of release memory", 0, 6000, 6000, false},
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
			if ok != (c.need > 0) || got.needMB != c.need || got.node != c.node || got.imageBuild {
				t.Errorf("%+v, %v", got, ok)
			}
		})
	}
}

// twoPreparers is a node with a preparer of each home, of which one is asked for.
type twoPreparers struct {
	target.Target
	asked target.Container
	all   []target.Container
}

func (p twoPreparers) PreparerOf(context.Context, string, string) (target.Container, error) {
	return p.asked, nil
}
func (p twoPreparers) Preparers(context.Context) ([]target.Container, error) { return p.all, nil }

// A command is only looked for in the preparer of its request's home: in the other one it would
// not be found, and run a second time.
func TestThePreparerOfARequestsHome(t *testing.T) {
	lease := target.Container{ID: "lease-preparer", TargetID: "n1"}
	other := target.Container{ID: "prep", TargetID: "n1", Home: target.AtNodesControl}
	replaced := target.Container{TargetID: "n1", State: target.Queued, Detail: target.ReplacingDetail}
	at := func(home, id string) target.Container { c := replaced; c.Home, c.ID = home, id; return c }
	for _, c := range []struct {
		name  string
		asked target.Container
		all   []target.Container
		want  string
	}{
		{"at nodes-control, while it is exchanged", at(target.AtNodesControl, "prep"), []target.Container{lease, other}, "prep"},
		{"at nodes-control, without its id", at(target.AtNodesControl, ""), []target.Container{lease, other}, "prep"},
		{"at nodes-control, where none is", at(target.AtNodesControl, ""), []target.Container{lease}, ""},
		{"in a lease, while it is exchanged", replaced, []target.Container{other, lease}, "lease-preparer"},
		{"in a lease, where none is", replaced, []target.Container{other}, ""},
	} {
		p := &pipeline{t: twoPreparers{asked: c.asked, all: c.all}}
		if id, err := p.preparerID(t.Context(), "n1", "rel-a"); err != nil || id != c.want {
			t.Errorf("%s: %q, %v; want %q", c.name, id, err, c.want)
		}
	}
}

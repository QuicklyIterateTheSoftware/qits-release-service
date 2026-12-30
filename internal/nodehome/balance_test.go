package nodehome_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/room"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// twoHomes is the estate of 2026-12-30: workstation, listed, with 24 CPUs and the most
// memory, and ws-proof at qits-system with 12. The laptop takes nothing.
func twoHomes(t *testing.T) *env {
	e := setup(t)
	e.api.Node(n2, "workstation", 45000)
	e.api.CPUs(n2, 24)
	e.api.CPUs(n1, 12)
	e.api.Busy(n2, 3)
	e.api.Busy(n1, 3)
	e.first.rooms[0].FreeMB = 17000
	e.first.rooms[2].RequestsFree = 0
	e.list("workstation")
	return e
}

// New requests go where the least work is for the size of the node, over both homes: the
// faster one first, and never all to the one with the most memory (qits-5342).
func TestNewRequestsAreSharedByTheWorkOfTheNodes(t *testing.T) {
	e := twoHomes(t)
	got := ""
	for i := range 9 {
		switch v := e.hold(fmt.Sprintf("rel-%d", i)); v.TargetID {
		case n2:
			got += "w"
		case n1:
			got += "p"
			// qits-system counts it from now on.
			e.first.rooms[0].Provisioned++
		}
		e.pass(time.Minute)
	}
	if got != "wwpwwpwwp" {
		t.Errorf("they went to %s", got)
	}
}

// What others do on a node counts as well, also on one of the other home.
func TestTheLoadOfOthersCounts(t *testing.T) {
	for _, c := range []struct {
		name                 string
		workstation, wsProof float64
		want                 string
	}{
		{"both idle", 3, 3, n2},
		{"a little more to do", 8, 3, n2},
		{"workstation is busy", 70, 3, n1},
		{"both are", 70, 80, n2},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := twoHomes(t)
			e.api.Busy(n2, c.workstation)
			e.api.Busy(n1, c.wsProof)
			if v := e.hold("rel-a"); v.TargetID != c.want {
				t.Errorf("%+v", v)
			}
		})
	}
}

// A node whose load is not known is not preferred, and one without the memory for the
// largest step is not taken for being idle.
func TestAnIdleNodeThatIsNotKnownOrTooSmall(t *testing.T) {
	e := twoHomes(t)
	e.api.Busy(n2, 70)
	e.api.CPUs(n1, 0)
	if v := e.hold("rel-a"); v.TargetID != n2 {
		t.Errorf("the load of ws-proof is not known: %+v", v)
	}
	e.pass(time.Minute)
	e.api.CPUs(n1, 12)
	e.first.rooms[0].FreeMB = 0
	if v := e.hold("rel-b"); v.TargetID != n2 {
		t.Errorf("ws-proof has no memory: %+v", v)
	}
	e.pass(time.Minute)
	e.first.rooms[0].FreeMB = 17000
	if v := e.hold("rel-c"); v.TargetID != n1 {
		t.Errorf("ws-proof is idle and has room: %+v", v)
	}
}

// begins is one listed node, ws-proof, with the 640 MB that always run there, where a typical request needs 1500 MB.
func begins(t *testing.T, usableMB int) *env {
	e := setup(t)
	e.api.Node(n1, "ws-proof", usableMB)
	e.TypicalMB = func(context.Context) (int, error) { return 1500, nil }
	e.first.rooms = nil
	e.files.PreparerID = map[string]string{n1: "prep"}
	for id, mb := range map[string]int{"prep": 512, "keeper": 128} {
		_, err := e.api.Put(t.Context(), id, nodescontrol.Request{Node: n1, MemoryMB: mb})
		e.ok(err)
	}
	e.list("ws-proof")
	return e
}

// A request's container is asked for with 2048 MB, whatever its first step needs, so a new
// request waits in the queue while no node has that free, and gets no place where it could
// not begin.
func TestANewRequestGoesWhereItCanBegin(t *testing.T) {
	e := begins(t, 5000)
	e.api.Others(n1, 5000-640-1780)
	if _, err := e.System().HoldVolume(t.Context(), "rel-a", nil); !errors.Is(err, system.ErrTargetsBusy) {
		t.Fatalf("with 1780 MB free: %v", err)
	}
	e.api.Others(n1, 5000-640-room.BeginMB)
	if v := e.hold("rel-a"); v.TargetID != n1 {
		t.Fatalf("%+v", v)
	}
	if c := e.start("rel-a", 1); c.State != target.Running {
		t.Fatalf("it does not begin there: %+v", c)
	}
}

// When no node can ever have those 2048 MB, the step fails and says so, and does not wait
// without end.
func TestARequestThatCanBeginOnNoNodeFails(t *testing.T) {
	e := begins(t, 2500)
	e.hold("rel-a")
	_, err := e.Containers().Start(t.Context(), spec("rel-a", 1))
	refused, _ := errors.AsType[*target.RefusedError](err)
	if refused == nil || !strings.Contains(refused.Detail, "no node can ever give a release request the 2048 MB") || !strings.Contains(refused.Detail, "ws-proof has at most") {
		t.Fatalf("%v", err)
	}
	// It can at qits-system, where a container begins with less.
	e = begins(t, 2500)
	e.hold("rel-a")
	e.first.rooms = []system.Room{{TargetID: n3, Name: "laptop", TotalMB: 1600}}
	if c := e.start("rel-a", 1); c.State != target.Queued || c.RoomMB != room.BeginMB {
		t.Errorf("with a node at qits-system: %+v", c)
	}
}

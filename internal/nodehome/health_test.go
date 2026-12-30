package nodehome_test

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// A node whose health check fails at nodes-control gets no new request and says why. What runs
// there goes on with its memory, and a container that it needs yet is waited for, however long
// that takes: internal/checkout moves the request off in time, as from a quarantine (nodes-145).
func TestANodeWhoseHealthCheckFails(t *testing.T) {
	e := setup(t)
	e.list("ws-proof")
	a := e.request("rel-a")
	e.hold("rel-b")
	e.api.Unwell(n1, "the disk has 3 GiB free. "+strings.Repeat("More of it. ", 300))
	e.looks(time.Minute)

	rooms, err := e.System().Room(t.Context(), false)
	e.ok(err)
	if r := rooms[0]; r.TargetID != n1 || !r.Held || !strings.Contains(r.Away, "3 GiB free") {
		t.Errorf("%+v", r)
	}
	if v, err := e.System().HoldVolume(t.Context(), "rel-c", nil); err != nil || v.TargetID == n1 {
		t.Errorf("a new request: %+v, %v", v, err)
	}
	if _, err := e.System().HoldVolumeOn(t.Context(), "rel-d", n1, true, nil); !system.Unavailable(err) {
		t.Errorf("a new request by name: %v", err)
	}
	if c := e.resize(a, 3000); c.State != target.Running || !has(c) {
		t.Errorf("the one that runs: %+v", c)
	}
	for range 5 {
		c, err := e.Containers().Start(t.Context(), spec("rel-b", 1))
		if err != nil || c.State != target.Queued || c.RoomMB != 0 || !strings.Contains(c.Detail, "3 GiB free") || !strings.HasSuffix(c.Detail, "the node ws-proof is quarantined") {
			t.Fatalf("one that has its place there: %+v, %v", c, err)
		}
		e.looks(3 * time.Minute)
	}
	if v := e.hold("rel-b"); v.TargetID != n1 {
		t.Errorf("its place: %+v", v)
	}

	e.api.Unwell(n1, "")
	e.looks(time.Minute)
	if c := e.start("rel-b", 1); c.State != target.Running {
		t.Errorf("when it is well again: %+v", c)
	}
	if rooms, err := e.System().Room(t.Context(), false); err != nil || rooms[0].Away != "" {
		t.Errorf("%+v, %v", rooms[0], err)
	}
}

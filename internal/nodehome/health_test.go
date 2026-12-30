package nodehome_test

import (
	"errors"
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
	e.list("ws-proof", "workstation")
	e.api.Unwell(n1, "the disk has 3 GiB free. "+strings.Repeat("More of it. ", 300))
	e.looks(time.Minute)

	rooms, err := e.Places().Room(t.Context())
	e.ok(err)
	if r := rooms[0]; r.TargetID != n1 || !r.Held || !strings.Contains(r.Away, "3 GiB free") {
		t.Errorf("%+v", r)
	}
	if v, err := e.Places().HoldVolume(t.Context(), "rel-c", nil); err != nil || v.TargetID == n1 {
		t.Errorf("a new request: %+v, %v", v, err)
	}
	if _, err := e.Places().HoldVolumeOn(t.Context(), "rel-d", n1, true, nil); !system.Unavailable(err) {
		t.Errorf("a new request by name: %v", err)
	}
	if c := e.resize(a, 3000); c.State != target.Running || !has(c) {
		t.Errorf("the one that runs: %+v", c)
	}
	// Its directory cannot be made there either, which must not hide the reason.
	e.Files = unmade{e.files, "rel-b"}
	for range 5 {
		_, err := e.Containers().Start(t.Context(), spec("rel-b", 1))
		var waits *target.WaitsError
		if !errors.As(err, &waits) || !strings.Contains(waits.Detail, "3 GiB free") || !strings.HasSuffix(waits.Detail, "the node ws-proof is quarantined") {
			t.Fatalf("one that has its place there: %v", err)
		}
		e.looks(3 * time.Minute)
	}
	if v := e.hold("rel-b"); v.TargetID != n1 {
		t.Errorf("its place: %+v", v)
	}

	e.Files = e.files
	e.api.Unwell(n1, "")
	e.looks(time.Minute)
	if c := e.start("rel-b", 1); c.State != target.Running {
		t.Errorf("when it is well again: %+v", c)
	}
	if rooms, err := e.Places().Room(t.Context()); err != nil || rooms[0].Away != "" {
		t.Errorf("%+v, %v", rooms[0], err)
	}
}

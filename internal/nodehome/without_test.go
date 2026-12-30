package nodehome_test

import (
	"slices"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/system"
	systemleases "qits.wohlben.eu/qits-system-golib/leases"
)

// While qits-system is silent the listed nodes answer everything, and what is not known of the
// others is said (qits-5960). It is not asked again each time.
func TestListedNodesWithoutQitsSystem(t *testing.T) {
	e, ctx := setup(t), t.Context()
	e.first.down = system.Unreachable("ask")
	e.list("ws-proof")
	e.files.PreparerID = map[string]string{n1: "prep"}
	if v := e.hold("rel-a"); v.TargetID != n1 {
		t.Fatalf("%+v", v)
	}
	c := e.start("rel-a", 1)
	if c = e.resize(c.ID, 5000); !has(c) {
		t.Errorf("%+v", c)
	}
	rooms, err := e.System().Room(ctx, false)
	if !system.IsPartial(err) || len(rooms) != 1 || rooms[0].TargetID != n1 || rooms[0].Name != "ws-proof" || rooms[0].Away != "" {
		t.Errorf("the rooms: %+v, %v", rooms, err)
	}
	uses, err := e.Reads().Uses(ctx)
	if !system.IsPartial(err) || len(uses) != 1 || uses[0].ID != c.ID {
		t.Errorf("the uses: %+v, %v", uses, err)
	}
	preparers, err := e.Containers().Preparers(ctx)
	if !system.IsPartial(err) || len(preparers) != 1 || preparers[0].ID != "prep" {
		t.Errorf("the preparers: %+v, %v", preparers, err)
	}
	if read, err := e.Reads().Preparers(ctx); !system.IsPartial(err) || len(read) != 1 {
		t.Errorf("the preparers as read: %+v, %v", read, err)
	}
	if said := e.first.take(); len(said) > 2 {
		t.Errorf("without any time gone it was asked %q", said)
	}
	// A maintenance at nodes-control keeps releases away without qits-system.
	e.api.Maintain(n1, &nodescontrol.Maintenance{})
	e.pass(time.Minute)
	if rooms, err := e.System().Room(ctx, false); !system.IsPartial(err) || rooms[0].Away == "" {
		t.Errorf("in maintenance: %+v, %v", rooms, err)
	}
	if v, err := e.System().HoldVolume(ctx, "rel-c", nil); err == nil {
		t.Errorf("a release was placed in a maintenance: %+v", v)
	}
	e.api.Maintain(n1, nil)
	e.pass(time.Minute)
	e.first.take()
	if on, err := e.Containers().Online(ctx); err != nil {
		t.Errorf("which nodes are there: %v, %v", on, err)
	}
	if names, err := e.Targets().TargetNames(ctx); err != nil || names[n1] != "ws-proof" {
		t.Errorf("the names: %v, %v", names, err)
	}
	if said := e.first.take(); len(said) > 2 {
		t.Errorf("it was asked all of %q", said)
	}
	// What only another node can do is not failed.
	if never := e.never(c.ID, 50000); never == nil || never.Nowhere {
		t.Errorf("%+v", never)
	}
	if _, err := e.System().HoldVolume(ctx, "rel-b", []string{"kvm"}); !system.IsPartial(err) {
		t.Errorf("a capability that another node may have: %v", err)
	}
	if err := e.System().ReleaseVolume(ctx, "rel-a"); err != nil {
		t.Errorf("its end: %v", err)
	}
	// A node that is not listed, and a list without nodes, are as before.
	if _, err := e.Containers().Preparers(ctx); err == nil {
		t.Error("the preparers in leases")
	}
	e.list()
	if _, err := e.System().Room(ctx, false); err != e.first.down {
		t.Errorf("without a list: %v", err)
	}
	if err := e.System().ReleaseVolume(ctx, "rel-z"); err != e.first.down {
		t.Errorf("a volume at qits-system: %v", err)
	}
}

// A quarantine, which nodes-control does not have yet (nodes-145), and a window of qits-system
// hold on a listed node, also while qits-system is silent: what it said last counts.
func TestWhatQitsSystemSaidLastHolds(t *testing.T) {
	until := time.Date(2026, 12, 29, 12, 30, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		close  func(r *system.ReleaseTarget)
		passes bool
	}{
		"a quarantine": {func(r *system.ReleaseTarget) { r.Quarantined = true }, false},
		"a window": {func(r *system.ReleaseTarget) {
			r.Maintenance = &systemleases.TargetMaintenance{Active: true, Until: &until}
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			e, ctx := setup(t), t.Context()
			e.list("ws-proof")
			c.close(&e.first.targets[0])
			away := func() bool {
				rooms, err := e.System().Room(ctx, false)
				if err != nil && !system.IsPartial(err) {
					t.Fatal(err)
				}
				at := slices.IndexFunc(rooms, func(r system.Room) bool { return r.TargetID == n1 })
				return rooms[at].Away != ""
			}
			if !away() {
				t.Fatal("while it answers")
			}
			e.first.down = system.Unreachable("ask")
			e.pass(time.Minute)
			if !away() {
				t.Error("once it is silent")
			}
			if _, err := e.System().HoldVolume(ctx, "rel-a", nil); err == nil {
				t.Error("a release was placed there")
			}
			e.pass(time.Hour)
			if away() == c.passes {
				t.Errorf("after the window: away %v", !c.passes)
			}
			e.first.down, e.first.targets[0].Quarantined, e.first.targets[0].Maintenance = nil, false, nil
			e.pass(time.Minute)
			if away() {
				t.Error("once it is open again")
			}
		})
	}
}

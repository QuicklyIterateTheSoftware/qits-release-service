package room_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/room"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-system-golib/leases"
)

func ptr[T any](v T) *T { return &v }

// row is a node's answer in short: "running/atMost fits reason".
func check(t *testing.T, got apigen.ReleaseNodeDto, running, atMost, fits int32, reason, detail string) {
	t.Helper()
	why, words := "", ""
	if got.Reason != nil {
		why = got.Reason.String()
	}
	if got.Detail != nil {
		words = *got.Detail
	}
	if got.Running != running || got.AtMost != atMost || got.Fits != fits || why != reason || !strings.Contains(words, detail) {
		t.Errorf("%s: %d of %d run, %d fit, %q %q; want %d of %d, %d, %q %q", got.Node, got.Running, got.AtMost, got.Fits, why, words,
			running, atMost, fits, reason, detail)
	}
	if got.TakesRequests != (fits > 0) || got.TakesRequests != (got.Reason == nil) {
		t.Errorf("%s takes requests: %v with %d places and the reason %q", got.Node, got.TakesRequests, got.Fits, why)
	}
}

// At qits-system its own figures are passed on, and a node that takes nothing has
// no place, though qits-system still counts some.
func TestANodeAtQitsSystem(t *testing.T) {
	until := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name                  string
		target                system.ReleaseTarget
		running, atMost, fits int32
		reason, detail        string
	}{
		{"with room", system.ReleaseTarget{Connected: true, AtOnce: 6, Provisioned: 1, Free: 2}, 1, 6, 2, "", ""},
		{"full", system.ReleaseTarget{Connected: true, AtOnce: 3, Provisioned: 3}, 3, 3, 0, "FULL", "is given 3 at once"},
		{"its memory or CPUs say no", system.ReleaseTarget{Connected: true, AtOnce: 3, Provisioned: 1}, 1, 3, 0, "BUSY", "CPUs"},
		{"away", system.ReleaseTarget{AtOnce: 3, Free: 3}, 0, 0, 0, "AWAY", "not connected"},
		{"quarantined", system.ReleaseTarget{Connected: true, Quarantined: true, AtOnce: 3, Provisioned: 1, Free: 2}, 1, 0, 0, "QUARANTINED", ""},
		{"in maintenance", system.ReleaseTarget{Connected: true, AtOnce: 3, Free: 3, Maintenance: &leases.TargetMaintenance{Active: true, Reason: "new disk", Until: &until}},
			0, 0, 0, "MAINTENANCE", "until 2026-12-29 18:00Z: new disk"},
		{"no release memory", system.ReleaseTarget{Connected: true}, 0, 0, 0, "NOT_OFFERED", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.target.ID, c.target.Name = "n1", "ws-proof"
			got := room.Nodes(room.Facts{Targets: []system.ReleaseTarget{c.target}, Waiting: map[string]int{"n1": 1, "": 4}})
			if len(got) != 1 || got[0].Node != "ws-proof" || got[0].Home != apigen.ReleaseNodeDtoHomeQitsSystem || got[0].Waiting != 1 {
				t.Fatalf("%+v", got)
			}
			check(t, got[0], c.running, c.atMost, c.fits, c.reason, c.detail)
		})
	}
}

const mib = 1 << 20

// idle is the load of a node that has little to do.
func idle() *nodescontrol.Load {
	return &nodescontrol.Load{Seconds: ptr(30), Average: &nodescontrol.LoadAverage{OneMinute: 2, CPUs: ptr(12)}, Busy: &nodescontrol.LoadBusy{Percent: 20}}
}

// facts are of one node at nodes-control with 20000 MB free, where a typical
// request needs 4000 MB.
func facts() room.Facts {
	r := nodescontrol.Resources{NodeID: "n1", Target: "ws-proof", State: nodescontrol.StateCurrent,
		ContainerMemory: &nodescontrol.ContainerMemory{FreeBytes: 20000 * mib}, Load: idle()}
	m := nodescontrol.ServiceMemory{Service: "dev-qits-release", NewJobMB: ptr(int64(20000))}
	m.Node.ID = "n1"
	return room.Facts{Targets: []system.ReleaseTarget{{ID: "n1", Name: "ws-proof", Connected: true}}, TypicalMB: 4000,
		Placed:       room.Placed{Listed: map[string]bool{"n1": true}, HeldMB: map[string][]int{}},
		NodesControl: room.NodesControl{Resources: []nodescontrol.Resources{r}, Memory: []nodescontrol.ServiceMemory{m}}}
}

// At nodes-control the free memory decides, by a typical request, and there is no
// fixed number. What is overloaded or not known has no room.
func TestANodeAtNodesControl(t *testing.T) {
	for _, c := range []struct {
		name                  string
		change                func(f *room.Facts)
		running, atMost, fits int32
		reason, detail        string
	}{
		{"empty", func(*room.Facts) {}, 0, 5, 5, "", ""},
		{"the allotment leaves less than the node", func(f *room.Facts) { f.NodesControl.Memory[0].NewJobMB = ptr(int64(9000)) }, 0, 2, 2, "", ""},
		{"the node leaves less than the allotment", func(f *room.Facts) { f.NodesControl.Resources[0].ContainerMemory.FreeBytes = 5000 * mib }, 0, 1, 1, "", ""},
		// Each holds 128 MB while it waits, and will take 3872 more.
		{"requests that hold little yet", func(f *room.Facts) { f.Placed.HeldMB["n1"] = []int{128, 128, 128} }, 3, 5, 2, "", ""},
		{"a request that has all it needs", func(f *room.Facts) { f.Placed.HeldMB["n1"] = []int{6000} }, 1, 6, 5, "", ""},
		{"requests that are still leases", func(f *room.Facts) { f.Targets[0].Provisioned = 2 }, 2, 5, 3, "", ""},
		{"no memory left", func(f *room.Facts) { f.NodesControl.Memory[0].NewJobMB = ptr(int64(3999)) }, 0, 0, 0, "FULL", "3999 MB are free"},
		{"promised to the requests there", func(f *room.Facts) { f.Placed.HeldMB["n1"] = []int{0, 0, 0, 0, 0} }, 5, 5, 0, "FULL", "expected to take 20000 MB"},
		{"the allotment used up", func(f *room.Facts) {
			m := &f.NodesControl.Memory[0]
			m.Applies, m.AllottedMB, m.UsedMB, m.NewJobMB = true, ptr(int64(8000)), 9000, ptr(int64(0))
		}, 0, 0, 0, "FULL", "The node has 20000 MB free, but the allotment of this service (9000 of 8000 MB used)"},

		{"CPUs at 90 %", func(f *room.Facts) { f.NodesControl.Resources[0].Load.Busy.Percent = 90 }, 0, 5, 0, "BUSY", "CPUs are 90 % busy"},
		// ws-proof once: the CPUs idle, the disk behind.
		{"a load as high as the CPUs", func(f *room.Facts) { f.NodesControl.Resources[0].Load.Average.OneMinute = 12 }, 0, 5, 0, "BUSY", "load is 12.0 on 12 CPUs"},
		{"overloaded by the one figure that is known", func(f *room.Facts) {
			f.NodesControl.Resources[0].Load = &nodescontrol.Load{Average: &nodescontrol.LoadAverage{OneMinute: 23.7, CPUs: ptr(12)}}
		}, 0, 5, 0, "BUSY", "load is 23.7"},
		{"just below both", func(f *room.Facts) {
			l := f.NodesControl.Resources[0].Load
			l.Busy.Percent, l.Average.OneMinute = 89.9, 11.9
		}, 0, 5, 5, "", ""},

		{"no load", func(f *room.Facts) { f.NodesControl.Resources[0].Load = nil }, 0, 0, 0, "UNKNOWN", "load is not known"},
		{"no load average", func(f *room.Facts) { f.NodesControl.Resources[0].Load.Average = nil }, 0, 0, 0, "UNKNOWN", "load"},
		{"no number of CPUs", func(f *room.Facts) { f.NodesControl.Resources[0].Load.Average.CPUs = nil }, 0, 0, 0, "UNKNOWN", "load"},
		{"no share of the CPUs", func(f *room.Facts) { f.NodesControl.Resources[0].Load.Busy = nil }, 0, 0, 0, "UNKNOWN", "load"},
		{"averaged over too short a time", func(f *room.Facts) { f.NodesControl.Resources[0].Load.Seconds = ptr(9) }, 0, 0, 0, "UNKNOWN", "load"},
		{"an old report", func(f *room.Facts) { f.NodesControl.Resources[0].State = "out-of-date" }, 0, 0, 0, "UNKNOWN", "too old"},
		{"no memory in the report", func(f *room.Facts) { f.NodesControl.Resources[0].ContainerMemory = nil }, 0, 0, 0, "UNKNOWN", "report"},
		{"nodes-control does not answer", func(f *room.Facts) { f.NodesControl = room.NodesControl{Err: errors.New("502")} }, 0, 0, 0, "UNKNOWN", "nodes-control"},
		{"no typical request", func(f *room.Facts) { f.TypicalMB = 0 }, 0, 0, 0, "UNKNOWN", "typical"},
		{"no row of this service", func(f *room.Facts) { f.NodesControl.Memory = nil }, 0, 0, 0, "NOT_OFFERED", "allotment"},
		{"it takes no container", func(f *room.Facts) { f.NodesControl.Memory[0].NewJobMB = nil }, 0, 0, 0, "AWAY", "no container"},
		{"not a node of nodes-control", func(f *room.Facts) { f.NodesControl.Resources = nil }, 0, 0, 0, "AWAY", "does not have it"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := facts()
			c.change(&f)
			got := room.Nodes(f)
			if len(got) != 1 || got[0].Node != "ws-proof" || got[0].Home != apigen.ReleaseNodeDtoHomeNodesControl {
				t.Fatalf("%+v", got)
			}
			check(t, got[0], c.running, c.atMost, c.fits, c.reason, c.detail)
		})
	}
}

// During the move each node has one home for new requests, and the requests of both
// count there, also on a node that was taken off the list again.
func TestBothHomesCountDuringTheMove(t *testing.T) {
	f := facts()
	f.Targets = []system.ReleaseTarget{
		{ID: "n2", Name: "workstation", Connected: true, AtOnce: 6, Provisioned: 2, Free: 4},
		// Its release budget is 0 already, and one lease still runs.
		{ID: "n1", Name: "ws-proof", Connected: true, Provisioned: 1},
	}
	f.Placed.HeldMB = map[string][]int{"n1": {4000}, "n2": {128, 6000, 128}}
	got := room.Nodes(f)
	if len(got) != 2 {
		t.Fatalf("%+v", got)
	}
	// Taken off the list: three more than qits-system knows of.
	check(t, got[0], 5, 6, 1, "", "")
	check(t, got[1], 2, 6, 4, "", "")

	f.Placed.HeldMB["n2"] = append(f.Placed.HeldMB["n2"], 128)
	check(t, room.Nodes(f)[0], 6, 6, 0, "FULL", "")
}

// Once qits-system has no node any more, the listed ones are still answered.
func TestAListedNodeThatQitsSystemDoesNotHave(t *testing.T) {
	f := facts()
	f.Targets, f.Waiting = nil, map[string]int{"n1": 2}
	got := room.Nodes(f)
	if len(got) != 1 || got[0].Node != "ws-proof" || got[0].Waiting != 2 {
		t.Fatalf("%+v", got)
	}
	check(t, got[0], 0, 5, 5, "", "")
}

// The memory of a typical request is what three of four of the newest 20 need;
// each one that is missing counts as an image build.
func TestTypical(t *testing.T) {
	of := func(n int, mb int32) (out []int32) {
		for range n {
			out = append(out, mb)
		}
		return out
	}
	for _, c := range []struct {
		name   string
		newest []int32
		want   int
	}{
		{"nothing learned", nil, 4000},
		{"a few large ones", of(5, 9000), 4000},
		{"more than a quarter large", append(of(6, 9000), of(14, 1000)...), 9000},
		{"small ones", of(20, 1500), 1500},
		{"only the newest count", append(of(20, 1500), of(100, 9000)...), 1500},
	} {
		if got := room.Typical(c.newest); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}

type api struct {
	asked              []string
	resources, allowed error
}

func (a *api) Resources(context.Context) ([]nodescontrol.Resources, error) {
	return facts().NodesControl.Resources, a.resources
}

func (a *api) Allotments(_ context.Context, service string) ([]nodescontrol.ServiceMemory, error) {
	a.asked = append(a.asked, service)
	other := nodescontrol.ServiceMemory{Service: "dev-qits-workspaces-goservice", NewJobMB: ptr(int64(1))}
	other.Node.ID = "n1"
	return append([]nodescontrol.ServiceMemory{other}, facts().NodesControl.Memory...), a.allowed
}

// nodes-control is asked only while a node is listed, for this service alone, and
// when it does not answer that is no error of the whole read.
func TestContainersRead(t *testing.T) {
	ctx, a := context.Background(), &api{}
	placed, err := facts().Placed, error(nil)
	c := &room.Containers{API: a, Service: "dev-qits-release", Placed: func(context.Context) (room.Placed, error) { return placed, err }}
	_, got, e := c.Read(ctx)
	if e != nil || got.Err != nil || len(got.Resources) != 1 || len(got.Memory) != 1 || got.Memory[0].Service != "dev-qits-release" ||
		strings.Join(a.asked, ",") != "dev-qits-release" {
		t.Errorf("a listed node: %+v, %v, asked %q", got, e, a.asked)
	}
	a.resources = errors.New("502")
	if _, got, e = c.Read(ctx); e != nil || got.Err == nil {
		t.Errorf("no resources: %+v, %v", got, e)
	}
	a.resources, a.allowed = nil, errors.New("502")
	if _, got, e = c.Read(ctx); e != nil || got.Err == nil {
		t.Errorf("no allotments: %+v, %v", got, e)
	}
	a.asked, placed.Listed = nil, nil
	if _, got, e = c.Read(ctx); e != nil || got.Err != nil || len(a.asked) != 0 {
		t.Errorf("no node listed: %+v, %v, asked %q", got, e, a.asked)
	}
	err = errors.New("no database")
	if _, _, e = c.Read(ctx); e == nil {
		t.Error("the list could not be read, and there was no error")
	}
}

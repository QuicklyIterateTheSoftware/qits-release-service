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

// began has requests begin that long ago, seen by figures of that age; -1 when it is not said.
func began(age int64, ago ...time.Duration) func(f *room.Facts) {
	return func(f *room.Facts) {
		f.NodesControl.ReadAt = time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
		if age >= 0 {
			f.NodesControl.Resources[0].AgeSeconds = &age
		}
		f.Placed.Began = map[string][]time.Time{}
		for _, d := range ago {
			f.Placed.Began["n1"] = append(f.Placed.Began["n1"], f.NodesControl.ReadAt.Add(-d))
		}
	}
}

// waits sets how long work waited for a CPU and for the disk, and how long all of it did.
func waits(cpu, disk, all float64) func(f *room.Facts) {
	return func(f *room.Facts) {
		f.NodesControl.Resources[0].Load.Waiting = &nodescontrol.LoadWaiting{CPUPercent: &cpu, IOPercent: &disk, AllIOPercent: &all}
	}
}

// builds has one request at work there, and then what change does.
func builds(change func(f *room.Facts)) func(f *room.Facts) {
	return func(f *room.Facts) {
		f.Placed.HeldMB["n1"] = []int{4000}
		change(f)
	}
}

// cpus gives the node that many.
func cpus(n int, change func(f *room.Facts)) func(f *room.Facts) {
	return func(f *room.Facts) {
		f.NodesControl.Resources[0].Load.Busy.CPUs = &n
		change(f)
	}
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
		{"empty", func(*room.Facts) {}, 0, 5, 2, "", ""},
		{"the allotment leaves less than the node", func(f *room.Facts) { f.NodesControl.Memory[0].NewJobMB = ptr(int64(9000)) }, 0, 2, 2, "", ""},
		{"the node leaves less than the allotment", func(f *room.Facts) { f.NodesControl.Resources[0].ContainerMemory.FreeBytes = 5000 * mib }, 0, 1, 1, "", ""},
		// Each holds 128 MB while it waits, and will take 3872 more.
		{"requests that hold little yet", func(f *room.Facts) { f.Placed.HeldMB["n1"] = []int{128, 128, 128} }, 3, 5, 2, "", ""},
		{"a request that has all it needs", func(f *room.Facts) { f.Placed.HeldMB["n1"] = []int{6000} }, 1, 6, 2, "", ""},
		{"requests that are still leases", func(f *room.Facts) { f.Targets[0].Provisioned = 2 }, 2, 5, 2, "", ""},
		{"no memory left", func(f *room.Facts) { f.NodesControl.Memory[0].NewJobMB = ptr(int64(3999)) }, 0, 0, 0, "FULL", "3999 MB are free"},
		{"promised to the requests there", func(f *room.Facts) { f.Placed.HeldMB["n1"] = []int{0, 0, 0, 0, 0} }, 5, 5, 0, "FULL", "expected to take 20000 MB"},
		{"the allotment used up", func(f *room.Facts) {
			m := &f.NodesControl.Memory[0]
			m.Applies, m.AllottedMB, m.UsedMB, m.NewJobMB = true, ptr(int64(8000)), 9000, ptr(int64(0))
		}, 0, 0, 0, "FULL", "The node has 20000 MB free, but the allotment of this service (9000 of 8000 MB used)"},

		{"CPUs at 90 %", builds(func(f *room.Facts) { f.NodesControl.Resources[0].Load.Busy.Percent = 90 }), 1, 6, 0, "BUSY", "CPUs are 90 % busy"},
		// workstation, 2026-12-29: tasks that hang are in the load average for ever.
		{"a load as high as the CPUs, which are idle", func(f *room.Facts) { f.NodesControl.Resources[0].Load.Average.OneMinute = 12 }, 0, 5, 2, "", ""},
		{"nothing goes on but the disk", builds(waits(0, 80, 50)), 1, 6, 0, "BUSY", "all its work waits for the disk 50 %"},
		// workstation, 2026-12-30, with 2.8 requests at once, and half busy.
		{"work waits for a CPU and for the disk", builds(waits(43, 33, 11)), 1, 6, 0, "BUSY", "It is busy: its work waits for a CPU 43 % of the time, its work waits for the disk 33 % of the time."},
		{"work waits a little", builds(waits(5.3, 15.5, 11)), 1, 6, 2, "", ""},
		{"work waits for a CPU", builds(waits(20, 0, 0)), 1, 6, 0, "BUSY", "waits for a CPU 20 %"},
		{"work waits for the disk", builds(waits(0, 25, 0)), 1, 6, 0, "BUSY", "waits for the disk 25 %"},
		{"just not", builds(waits(19.9, 24.9, 24)), 1, 6, 2, "", ""},
		{"the waiting is not known", builds(func(f *room.Facts) { f.NodesControl.Resources[0].Load.Waiting = &nodescontrol.LoadWaiting{} }), 1, 6, 2, "", ""},
		// Nothing of releases ends there and makes it better.
		{"busy with the work of others", waits(90, 90, 90), 0, 5, 1, "", ""},
		{"busy with others while a request waits for another release", func(f *room.Facts) {
			waits(90, 90, 90)(f)
			f.Placed.HeldMB["n1"] = []int{128}
		}, 1, 5, 1, "", ""},
		{"busy with others, and a request began just now", func(f *room.Facts) {
			waits(90, 90, 90)(f)
			began(3, time.Minute)(f)
		}, 0, 5, 0, "BUSY", "waits for a CPU 90 %"},
		{"busy, with a lease", func(f *room.Facts) {
			waits(90, 90, 90)(f)
			f.Targets[0].Provisioned = 1
		}, 1, 5, 0, "BUSY", "waits for a CPU 90 %"},
		{"just below", func(f *room.Facts) { f.NodesControl.Resources[0].Load.Busy.Percent = 89.9 }, 0, 5, 2, "", ""},

		{"no load", func(f *room.Facts) { f.NodesControl.Resources[0].Load = nil }, 0, 0, 0, "UNKNOWN", "load is not known"},
		{"no load average", func(f *room.Facts) { f.NodesControl.Resources[0].Load.Average = nil }, 0, 5, 2, "", ""},

		// Either home knows only its own windows.
		{"a maintenance in qits-system", func(f *room.Facts) {
			f.Targets[0].Maintenance = &leases.TargetMaintenance{Active: true, Reason: "disk"}
		}, 0, 0, 0, "MAINTENANCE", "in maintenance: disk"},
		{"a maintenance at nodes-control", func(f *room.Facts) {
			f.NodesControl.Maintenance = map[string]nodescontrol.Maintenance{"n1": {Reason: ptr("kernel")}}
			f.NodesControl.Memory[0].NewJobMB = nil
		}, 0, 0, 0, "MAINTENANCE", "in maintenance: kernel"},
		{"its health check fails at nodes-control", func(f *room.Facts) {
			f.NodesControl.Unwell = map[string]string{"n1": "the disk has 3 GiB free"}
			f.NodesControl.Memory[0].NewJobMB = nil
		}, 0, 0, 0, "QUARANTINED", "fails: the disk has 3 GiB free"},
		{"its health is old", func(f *room.Facts) {
			f.NodesControl.Unwell = map[string]string{"n1": "the disk has 3 GiB free"}
			f.NodesControl.Resources[0].State = "old"
		}, 0, 0, 0, "UNKNOWN", "missing or too old"},
		{"quarantined", func(f *room.Facts) { f.Targets[0].Quarantined = true }, 0, 0, 0, "QUARANTINED", "quarantined"},
		{"its runner is not connected", func(f *room.Facts) { f.Targets[0].Connected = false }, 0, 5, 2, "", ""},
		{"its mirror does not serve", func(f *room.Facts) { f.Placed.Unready = map[string]string{"n1": "its mirror does not serve"} }, 0, 0, 0, "AWAY", "its mirror does not serve"},
		{"one began just now", began(10, 0), 0, 5, 1, "", ""},
		{"as many began as may at once", began(10, 0, 0), 0, 5, 0, "BUSY", "2 of its requests began just now"},
		// The figures are 3 to 4 s old, and of up to 5 s before that: 90 s of a request that began 99 s ago are in them.
		{"the load does not show them yet", began(3, 98*time.Second, 98*time.Second), 0, 5, 0, "BUSY", "its load does not show them yet"},
		{"it shows them", began(3, 99*time.Second, 99*time.Second), 0, 5, 2, "", ""},
		{"it shows one of them", began(3, 99*time.Second, 10*time.Second), 0, 5, 1, "", ""},
		{"24 CPUs begin two", cpus(24, began(3, 10*time.Second)), 0, 5, 1, "", ""},
		{"12 CPUs begin one", cpus(12, began(3, 10*time.Second)), 0, 5, 0, "BUSY", "1 of its requests began just now"},
		{"12 CPUs with one that is shown", cpus(12, began(3, 99*time.Second)), 0, 5, 1, "", ""},
		{"4 CPUs begin one", cpus(4, func(*room.Facts) {}), 0, 5, 1, "", ""},
		{"it shows them, and the node is busy", builds(func(f *room.Facts) {
			began(3, 2*time.Minute, 2*time.Minute)(f)
			f.NodesControl.Resources[0].Load.Busy.Percent = 95
		}), 1, 6, 0, "BUSY", "CPUs are 95 % busy"},
		{"figures of an unknown age", began(-1, 150*time.Second, 160*time.Second), 0, 5, 1, "", ""},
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
	check(t, got[1], 2, 6, 2, "", "")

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
	check(t, got[0], 0, 5, 2, "", "")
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
	nodes              []nodescontrol.Node
}

func (a *api) Resources(context.Context) ([]nodescontrol.Resources, error) {
	return facts().NodesControl.Resources, a.resources
}

func (a *api) Nodes(context.Context) ([]nodescontrol.Node, error) { return a.nodes, nil }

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
	c := &room.Containers{API: a, Service: subject, Placed: func(context.Context) (room.Placed, error) { return placed, err }}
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

func subject(context.Context) (string, error) { return "dev-qits-release", nil }

// How much a node has to do (qits-5342): its requests, or its load when that is more.
func TestWork(t *testing.T) {
	load := func(f *room.Facts) *nodescontrol.Load { return f.NodesControl.Resources[0].Load }
	busy := func(percent float64) func(f *room.Facts) {
		return func(f *room.Facts) { load(f).Busy.Percent = percent }
	}
	both := func(all ...func(f *room.Facts)) func(f *room.Facts) {
		return func(f *room.Facts) {
			for _, change := range all {
				change(f)
			}
		}
	}
	for _, c := range []struct {
		name       string
		change     func(f *room.Facts)
		requests   int
		work, cpus int
	}{
		{"nothing", busy(3), 0, 0, 24},
		{"a small difference is none", busy(8), 0, 0, 24},
		{"requests whose load is low now", busy(3), 4, 4, 24},
		{"the load of others", busy(70), 1, 4, 24},
		{"all waits for the disk", both(busy(35), func(f *room.Facts) { load(f).Waiting = &nodescontrol.LoadWaiting{AllIOPercent: ptr(35.0)} }), 1, 4, 24},
		{"requests that the load of others does not show yet", both(busy(70), began(3, 10*time.Second, 15*time.Second)), 2, 6, 24},
		{"the load average does not count", both(busy(3), func(f *room.Facts) { load(f).Average.OneMinute = 61 }), 0, 0, 24},
		{"no load", func(f *room.Facts) { f.NodesControl.Resources[0].Load = nil }, 2, 0, 0},
		{"no CPUs", func(f *room.Facts) { load(f).Busy.CPUs = nil }, 2, 0, 0},
		{"averaged over too little", func(f *room.Facts) { load(f).Seconds = ptr(5) }, 2, 0, 0},
		{"an old report", func(f *room.Facts) { f.NodesControl.Resources[0].State = "out-of-date" }, 2, 0, 0},
		{"no node", func(f *room.Facts) { f.NodesControl.Resources = nil }, 2, 0, 0},
		{"no nodes-control", func(f *room.Facts) { f.NodesControl.Err = errors.New("down") }, 2, 0, 0},
	} {
		f := facts()
		load(&f).Busy.CPUs = ptr(24)
		c.change(&f)
		if work, cpus := f.Work("n1", c.requests); work != c.work || cpus != c.cpus {
			t.Errorf("%s: %d on %d CPUs, want %d on %d", c.name, work, cpus, c.work, c.cpus)
		}
	}
}

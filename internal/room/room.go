// Package room says which nodes take a release request now, and about how many
// more fit (qits-5764). Nobody counts requests at nodes-control, which has their
// containers: the free memory and the load of the node decide, by the rules here.
package room

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// The load at which a node gets no new release request (qits-5342).
const (
	// busyPercent is the share of time in which its CPUs were busy.
	busyPercent = 90
	// stalledPercent is the share of time in which everything that had work waited for
	// the disk.
	stalledPercent = 50
	// waitsCPUPercent and waitsDiskPercent are the share of time in which some work of its
	// containers waited for a CPU or for the disk. On 2026-12-30 they were 43 and 33 on
	// workstation (24 CPUs) with 2.8 requests at once, whose builds took 1.36 times as long as
	// before, and 5 and 15 at a moment when it was half busy. The limits lie between the two.
	waitsCPUPercent  = 20
	waitsDiskPercent = 25
	// busySeconds is over how long that has to be averaged to say anything.
	busySeconds = 10
)

// Placed are the release requests in containers of nodes-control, by node id.
type Placed struct {
	// Listed are the nodes, by id, where a new request gets its place.
	Listed map[string]bool
	// HeldMB has for every request with a place on a node the memory limit that
	// its container has there now, also on a node that is not listed any more.
	HeldMB map[string][]int
	// Began is when each request that has a place on a node got it.
	Began map[string][]time.Time
	// ComingMB is what this service's standing containers will take there yet: an image
	// builder that is switched on and that nodes-control does not have.
	ComingMB map[string]int
	// Unready says why a listed node cannot take a request, whatever is free there:
	// its mirror or its preparer does not serve.
	Unready map[string]string
}

// NodesControl is what nodes-control said of its nodes. Err says why it could not
// be asked: then nothing is known of them, which is no room.
type NodesControl struct {
	Resources []nodescontrol.Resources
	// ReadAt is right before Resources were asked for, by the clock of Placed.Began.
	ReadAt time.Time
	// Memory are the rows of this service alone.
	Memory []nodescontrol.ServiceMemory
	// Maintenance is what holds now, by node id.
	Maintenance map[string]nodescontrol.Maintenance
	// Unwell says of a node whose health check fails what is wrong, by node id.
	Unwell map[string]string
	// KVM are the nodes whose machine has /dev/kvm.
	KVM map[string]bool
	Err error
}

// Facts are what Nodes answers from.
type Facts struct {
	// Nodes are the listed nodes, and those that still have a request.
	Nodes []system.Node
	// Waiting is how many requests only wait, by node id.
	Waiting      map[string]int
	Placed       Placed
	NodesControl NodesControl
	// TypicalMB is the memory a typical request is expected to need.
	TypicalMB int
}

// Nodes says of every node, by name, what it takes. While none is listed no node takes any.
func Nodes(f Facts) []apigen.ReleaseNodeDto {
	out := make([]apigen.ReleaseNodeDto, 0, len(f.Nodes))
	for _, node := range f.Nodes {
		n := f.At(node)
		n.Waiting = int32(f.Waiting[node.ID])
		out = append(out, n)
	}
	slices.SortFunc(out, func(a, b apigen.ReleaseNodeDto) int { return cmp.Compare(a.Node, b.Node) })
	return out
}

// none is a node that takes nothing, and why.
func none(name string, running, atMost int, why apigen.ReleaseNodeDtoReason, detail string) apigen.ReleaseNodeDto {
	return apigen.ReleaseNodeDto{Node: name, Home: apigen.ReleaseNodeDtoHomeNodesControl, TakesRequests: false, Reason: &why, Detail: &detail,
		Running: int32(running), Waiting: 0, AtMost: int32(atMost), Fits: 0, FreeMb: 0}
}

// How many requests may have begun on a node without its load showing them (qits-5342). The
// load decides whether another one may come, so only that is waited for: figures that are newer
// than the beginning by enough to have its build in them.
const (
	// BeginAtOnce is for a node of 24 CPUs or more, and one of which the number is not known.
	// A smaller one begins one for each cpusToBegin, at least one: a build uses 2 to 3 CPUs on
	// average and far more for moments, and workstation with 24 was too slow with three.
	BeginAtOnce = 2
	cpusToBegin = 12
	// showsAfter is how much of a request the figures have to include. Four of five of 201
	// builds of 2026-12-30 began within 95 seconds; seven requests that began within one
	// minute (08:49Z) all went to one node.
	showsAfter = 90 * time.Second
	// sampledEvery is how old the figures may be when nodes-control gets them, and
	// currentFor the age from which it does not call them current.
	sampledEvery = 5 * time.Second
	currentFor   = time.Minute
)

// unseen is how many of the requests on a node its load does not show yet.
func (f Facts) unseen(id string) int {
	age := currentFor
	for _, r := range f.NodesControl.Resources {
		if r.NodeID == id && r.AgeSeconds != nil {
			// Whole seconds, cut off.
			age = time.Duration(*r.AgeSeconds+1) * time.Second
		}
	}
	shown := f.NodesControl.ReadAt.Add(-age - sampledEvery - showsAfter)
	n := 0
	for _, at := range f.Placed.Began[id] {
		if at.After(shown) {
			n++
		}
	}
	return n
}

// beginAtOnce is how many requests may begin on the node before its load shows them.
func (f Facts) beginAtOnce(id string) int {
	for _, r := range f.NodesControl.Resources {
		if r.NodeID == id && r.Load != nil && r.Load.Busy != nil && r.Load.Busy.CPUs != nil {
			return min(BeginAtOnce, max(1, *r.Load.Busy.CPUs/cpusToBegin))
		}
	}
	return BeginAtOnce
}

// waitingMB is what a request has asked for while nothing of it runs.
const waitingMB = 128

// atWork says whether a release request on the node does something, or began just now. One that
// waits for another release does not count: a node that is busy with the work of others would be
// waited for in vain, and a request could wait for one that waits for it. One that waits for memory
// counts, by what it asked for: that much of the node is kept for it anyway.
func (f Facts) atWork(id string) bool {
	return f.unseen(id) > 0 || slices.ContainsFunc(f.Placed.HeldMB[id], func(mb int) bool { return mb > waitingMB })
}

// cpusPerRequest is how many CPUs one release request counts for.
const cpusPerRequest = 4

// Work is how much a node has to do, counted in release requests, and its
// CPUs: what a new request is placed by (system.ForNew). It is the requests there, or the
// load when that is more, with the requests that the load does not show yet. The load is the
// share of time in which its CPUs were busy or all its work waited for the disk, in whole
// requests, so that small differences decide nothing. cpus is 0 when the load is not known.
func (f Facts) Work(id string, requests int) (work, cpus int) {
	if f.NodesControl.Err != nil {
		return 0, 0
	}
	at := slices.IndexFunc(f.NodesControl.Resources, func(r nodescontrol.Resources) bool { return r.NodeID == id })
	if at < 0 || f.NodesControl.Resources[at].State != nodescontrol.StateCurrent {
		return 0, 0
	}
	l := f.NodesControl.Resources[at].Load
	if _, known := overloaded(l); !known || l.Busy == nil || l.Busy.CPUs == nil || *l.Busy.CPUs <= 0 {
		return 0, 0
	}
	cpus = *l.Busy.CPUs
	percent := l.Busy.Percent
	if w := l.Waiting; w != nil && w.AllIOPercent != nil {
		percent += *w.AllIOPercent
	}
	load := int(math.Round(min(percent, 100) / 100 * float64(cpus) / cpusPerRequest))
	return max(requests, load+f.unseen(id)), cpus
}

// maintained says since when, until when and why a node is in maintenance.
func maintained(until *time.Time, reason string) string {
	out := "It is in maintenance"
	if until != nil {
		out += " until " + until.UTC().Format("2006-01-02 15:04Z")
	}
	if reason != "" {
		out += ": " + reason
	}
	return out
}

// At is what a node takes. Only a listed one takes any.
func (f Facts) At(t system.Node) apigen.ReleaseNodeDto {
	if !f.Placed.Listed[t.ID] {
		return none(t.Name, len(f.Placed.HeldMB[t.ID]), 0, apigen.ReleaseNodeDtoReasonNotOffered, "It is not on the list of nodes for releases.")
	}
	n := f.byMemory(t.ID, t.Name)
	no := func(why apigen.ReleaseNodeDtoReason, detail string) apigen.ReleaseNodeDto {
		return none(t.Name, int(n.Running), 0, why, detail)
	}
	if m, ok := f.NodesControl.Maintenance[t.ID]; ok {
		reason := ""
		if m.Reason != nil {
			reason = *m.Reason
		}
		return no(apigen.ReleaseNodeDtoReasonMaintenance, maintained(m.Until, reason))
	}
	// What nodes-control does not hear of any more is not quarantined: nobody knows how it is.
	if why, ok := f.NodesControl.Unwell[t.ID]; ok && (n.Reason == nil || *n.Reason != apigen.ReleaseNodeDtoReasonUnknown) {
		return no(apigen.ReleaseNodeDtoReasonQuarantined, "Its health check at nodes-control fails: "+why)
	}
	if !n.TakesRequests {
		return n
	}
	if why := f.Placed.Unready[t.ID]; why != "" {
		return no(apigen.ReleaseNodeDtoReasonAway, "It is not ready for releases: "+why)
	}
	unseen := f.unseen(t.ID)
	left := f.beginAtOnce(t.ID) - unseen
	if left <= 0 {
		return none(t.Name, int(n.Running), int(n.AtMost), apigen.ReleaseNodeDtoReasonBusy,
			fmt.Sprintf("It is busy: %d of its requests began just now and its load does not show them yet; the next one waits for newer figures.", unseen))
	}
	n.Fits = min(n.Fits, int32(left))
	return n
}

// byMemory is what a node takes by its memory and its load.
//
// The room is the free memory that this service may use there, less what the
// requests there are still expected to take, by the memory of a typical one. A
// request that waits holds 128 MB, so its limit alone would leave room for
// dozens.
//
// Whatever is not known is no room, and the reason says so: a report that is old
// or missing, no row of this service, a load without a figure. Too few requests
// for a moment cost less than a node with too many.
func (f Facts) byMemory(id, name string) apigen.ReleaseNodeDto {
	held := f.Placed.HeldMB[id]
	running := len(held)
	no := func(atMost int, why apigen.ReleaseNodeDtoReason, detail string) apigen.ReleaseNodeDto {
		return none(name, running, atMost, why, detail)
	}
	unknown := func(detail string) apigen.ReleaseNodeDto { return no(0, apigen.ReleaseNodeDtoReasonUnknown, detail) }
	if f.NodesControl.Err != nil {
		return unknown("nodes-control could not be read.")
	}
	at := slices.IndexFunc(f.NodesControl.Resources, func(r nodescontrol.Resources) bool { return r.NodeID == id })
	if at < 0 {
		return no(0, apigen.ReleaseNodeDtoReasonAway, "nodes-control does not have it.")
	}
	res := f.NodesControl.Resources[at]
	if res.State != nodescontrol.StateCurrent || res.ContainerMemory == nil {
		return unknown("Its last report is missing or too old.")
	}
	at = slices.IndexFunc(f.NodesControl.Memory, func(m nodescontrol.ServiceMemory) bool { return m.Node.ID == id })
	if at < 0 {
		return no(0, apigen.ReleaseNodeDtoReasonNotOffered, "This service has neither an allotment nor a container there.")
	}
	mine := f.NodesControl.Memory[at]
	if mine.NewJobMB == nil {
		return no(0, apigen.ReleaseNodeDtoReasonAway, "It takes no container now.")
	}
	if f.TypicalMB <= 0 {
		return unknown("The memory of a typical release request is not known.")
	}

	// A job may go past the allotment while memory is free, unless it is another
	// service's turn: newJobMb says what comes of that (contract, section 14.11).
	node := res.ContainerMemory.FreeBytes >> 20
	free := int(min(*mine.NewJobMB, node))
	owed := f.Placed.ComingMB[id]
	for _, mb := range held {
		owed += max(0, f.TypicalMB-mb)
	}
	avail := max(0, free-owed)
	fits := avail / f.TypicalMB
	atMost := running + fits
	freeMB := avail
	if why, known := overloaded(res.Load); !known {
		return unknown(why)
	} else if why != "" {
		if f.atWork(id) {
			return no(atMost, apigen.ReleaseNodeDtoReasonBusy, why)
		}
		// No request there ends and makes it better: one more may come, and then it is waited for.
		fits = min(fits, 1)
		freeMB = min(avail, f.TypicalMB)
	}
	if fits == 0 {
		detail := fmt.Sprintf("%d MB are free for releases, the %d requests there are expected to take %d MB more, and a typical one needs %d MB.",
			free, running, owed, f.TypicalMB)
		if mine.Applies && mine.AllottedMB != nil && *mine.NewJobMB < node {
			detail += fmt.Sprintf(" The node has %d MB free, but the allotment of this service (%d of %d MB used) gives it no more now.",
				node, mine.UsedMB, *mine.AllottedMB)
		}
		return no(atMost, apigen.ReleaseNodeDtoReasonFull, detail)
	}
	return apigen.ReleaseNodeDto{Node: name, Home: apigen.ReleaseNodeDtoHomeNodesControl, TakesRequests: true, Reason: nil, Detail: nil,
		Running: int32(running), Waiting: 0, AtMost: int32(atMost), Fits: int32(fits), FreeMb: int32(freeMB)}
}

// overloaded says why a node with that load gets no new request, "" when nothing
// speaks against it. known is false when a figure is missing and no other one decides.
//
// The load average does not count: tasks that hang are in it for ever (workstation
// showed 9 of 24 while it was 3 % busy, qits-5838). A node whose waiting is not known is
// judged by the rest.
func overloaded(l *nodescontrol.Load) (why string, known bool) {
	if l == nil {
		return "Its load is not known.", false
	}
	if l.Seconds == nil || *l.Seconds < busySeconds {
		return "Its load is not known yet.", false
	}
	var out []string
	if l.Busy != nil && l.Busy.Percent >= busyPercent {
		out = append(out, fmt.Sprintf("its CPUs are %.0f %% busy", l.Busy.Percent))
	}
	if w := l.Waiting; w != nil {
		if w.CPUPercent != nil && *w.CPUPercent >= waitsCPUPercent {
			out = append(out, fmt.Sprintf("its work waits for a CPU %.0f %% of the time", *w.CPUPercent))
		}
		if w.AllIOPercent != nil && *w.AllIOPercent >= stalledPercent {
			out = append(out, fmt.Sprintf("all its work waits for the disk %.0f %% of the time", *w.AllIOPercent))
		} else if w.IOPercent != nil && *w.IOPercent >= waitsDiskPercent {
			out = append(out, fmt.Sprintf("its work waits for the disk %.0f %% of the time", *w.IOPercent))
		}
	}
	if len(out) > 0 {
		return "It is busy: " + strings.Join(out, ", ") + ".", true
	}
	if l.Busy == nil {
		return "Its load is not known yet.", false
	}
	return "", true
}

// How the memory of a typical request is learned.
const (
	// TypicalAmong is how many of the newest requests are looked at.
	TypicalAmong = 20
	// UnknownMB stands in for each of them that is missing: what an image build
	// asks for by itself (checkout.DefaultImageBuildMB).
	UnknownMB = 4000
	// IdleMB is what a container holds that does nothing.
	IdleMB = 128
	// BeginMB is what a request's container at nodes-control is asked for with, however little
	// its first step needs: nodes-control refuses one with less memory than its /go-tmp may
	// have. The limit is lowered once it is there. A node with less free cannot begin one. The
	// largest build measured used 0.85 GB of /go-tmp (qits-5474).
	BeginMB        = 2048
	typicalPercent = 75
)

// Typical is the memory that a typical request needs, from what the newest ones
// asked for at most: three of four needed no more.
func Typical(newest []int32) int {
	all := make([]int, 0, TypicalAmong)
	for _, mb := range newest[:min(len(newest), TypicalAmong)] {
		all = append(all, int(mb))
	}
	for len(all) < TypicalAmong {
		all = append(all, UnknownMB)
	}
	slices.Sort(all)
	return all[int(math.Ceil(typicalPercent/100.0*float64(len(all))))-1]
}

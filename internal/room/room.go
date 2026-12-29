// Package room says which nodes take a release request now, and about how many
// more fit (qits-5764). The containers of a request have one of two homes: leases
// of qits-system, or containers of nodes-control. A node has one home for new
// requests, but the requests of both count on it, since the older ones end where
// they began.
//
// At qits-system its own placement decides, and its figures are passed on. At
// nodes-control nobody counts requests: there the free memory and the load of the
// node decide, by the rules here.
package room

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// The load at which a node gets no new release request (qits-5342): the rule that
// qits-system has too (TakesAnotherRequest in its allocator).
const (
	// busyPercent is the share of time in which its CPUs were busy.
	busyPercent = 90
	// busySeconds is over how long that has to be averaged to say anything.
	busySeconds = 10
)

// Placed are the release requests in containers of nodes-control, by node id.
type Placed struct {
	// Listed are the nodes, by id, where a new request gets its containers from
	// nodes-control.
	Listed map[string]bool
	// HeldMB has for every request with a place on a node the memory limit that
	// its container has there now, also on a node that is not listed any more.
	HeldMB map[string][]int
}

// NodesControl is what nodes-control said of its nodes. Err says why it could not
// be asked: then nothing is known of them, which is no room.
type NodesControl struct {
	Resources []nodescontrol.Resources
	// Memory are the rows of this service alone.
	Memory []nodescontrol.ServiceMemory
	Err    error
}

// Facts are what Nodes answers from.
type Facts struct {
	// Targets are the nodes as qits-system has them.
	Targets []system.ReleaseTarget
	// Waiting is how many requests only wait, by node id.
	Waiting map[string]int
	// The rest is of the second home, all empty while no node has it.
	Placed       Placed
	NodesControl NodesControl
	// TypicalMB is the memory a typical request is expected to need.
	TypicalMB int
}

// Nodes says of every node, by name, what it takes.
func Nodes(f Facts) []apigen.ReleaseNodeDto {
	out := make([]apigen.ReleaseNodeDto, 0, len(f.Targets))
	seen := map[string]bool{}
	for _, t := range f.Targets {
		seen[t.ID] = true
		var n apigen.ReleaseNodeDto
		if f.Placed.Listed[t.ID] {
			n = f.atNodesControl(t.ID, t.Name, t.Provisioned)
		} else {
			n = atQitsSystem(t, len(f.Placed.HeldMB[t.ID]))
		}
		n.Waiting = int32(f.Waiting[t.ID])
		out = append(out, n)
	}
	// A listed node that qits-system does not have (any more).
	for id := range f.Placed.Listed {
		if f.Placed.Listed[id] && !seen[id] {
			n := f.atNodesControl(id, f.nameOf(id), 0)
			n.Waiting = int32(f.Waiting[id])
			out = append(out, n)
		}
	}
	slices.SortFunc(out, func(a, b apigen.ReleaseNodeDto) int { return cmp.Compare(a.Node, b.Node) })
	return out
}

func (f Facts) nameOf(id string) string {
	for _, r := range f.NodesControl.Resources {
		if r.NodeID == id && r.Target != "" {
			return r.Target
		}
	}
	return id
}

// none is a node that takes nothing, and why.
func none(name string, home apigen.ReleaseNodeDtoHome, running, atMost int, why apigen.ReleaseNodeDtoReason, detail string) apigen.ReleaseNodeDto {
	return apigen.ReleaseNodeDto{Node: name, Home: home, TakesRequests: false, Reason: &why, Detail: &detail,
		Running: int32(running), Waiting: 0, AtMost: int32(atMost), Fits: 0}
}

func some(name string, home apigen.ReleaseNodeDtoHome, running, atMost, fits int) apigen.ReleaseNodeDto {
	return apigen.ReleaseNodeDto{Node: name, Home: home, TakesRequests: true, Reason: nil, Detail: nil,
		Running: int32(running), Waiting: 0, AtMost: int32(atMost), Fits: int32(fits)}
}

// atQitsSystem is a node whose new requests get leases: what qits-system's own
// placement would admit, less the requests that it cannot know, those that are
// still in containers of nodes-control there (elsewhere).
func atQitsSystem(t system.ReleaseTarget, elsewhere int) apigen.ReleaseNodeDto {
	const home = "qits-system"
	running, fits := t.Provisioned+elsewhere, max(0, t.Free-elsewhere)
	no := func(atMost int, why apigen.ReleaseNodeDtoReason, detail string) apigen.ReleaseNodeDto {
		return none(t.Name, apigen.ReleaseNodeDtoHomeQitsSystem, running, atMost, why, detail)
	}
	switch {
	case !t.Connected:
		return no(0, apigen.ReleaseNodeDtoReasonAway, "It is not connected to "+home+".")
	case t.Quarantined:
		return no(0, apigen.ReleaseNodeDtoReasonQuarantined, "It is quarantined.")
	case t.Maintenance != nil:
		// qits-system still counts the free places of such a node, and refuses a
		// request there (qits-4373).
		detail := "It is in maintenance"
		if t.Maintenance.Until != nil {
			detail += " until " + t.Maintenance.Until.UTC().Format("2006-01-02 15:04Z")
		}
		if t.Maintenance.Reason != "" {
			detail += ": " + t.Maintenance.Reason
		}
		return no(0, apigen.ReleaseNodeDtoReasonMaintenance, detail)
	case t.AtOnce <= 0:
		return no(0, apigen.ReleaseNodeDtoReasonNotOffered, "It offers no memory for releases.")
	case fits > 0:
		return some(t.Name, apigen.ReleaseNodeDtoHomeQitsSystem, running, t.AtOnce, fits)
	case running >= t.AtOnce:
		return no(t.AtOnce, apigen.ReleaseNodeDtoReasonFull, fmt.Sprintf("It has %d release requests and is given %d at once.", running, t.AtOnce))
	}
	return no(t.AtOnce, apigen.ReleaseNodeDtoReasonBusy, "Its memory for releases or its CPUs take no more now, as "+home+" counts them.")
}

// atNodesControl is a node whose new requests get containers of nodes-control.
// leased requests are still in leases there, which nodes-control does not know.
//
// The room is the free memory that this service may use there, less what the
// requests there are still expected to take, by the memory of a typical one. A
// request that waits holds 128 MB, so its limit alone would leave room for
// dozens. Of a lease no memory is known to nodes-control but what it uses this
// moment, so it counts whole, a little of it twice.
//
// Whatever is not known is no room, and the reason says so: a report that is old
// or missing, no row of this service, a load without a figure. Too few requests
// for a moment cost less than a node with too many. qits-system reads an unknown
// load as none (CPUUnknown).
func (f Facts) atNodesControl(id, name string, leased int) apigen.ReleaseNodeDto {
	held := f.Placed.HeldMB[id]
	running := len(held) + leased
	no := func(atMost int, why apigen.ReleaseNodeDtoReason, detail string) apigen.ReleaseNodeDto {
		return none(name, apigen.ReleaseNodeDtoHomeNodesControl, running, atMost, why, detail)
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
	owed := leased * f.TypicalMB
	for _, mb := range held {
		owed += max(0, f.TypicalMB-mb)
	}
	fits := max(0, free-owed) / f.TypicalMB
	atMost := running + fits
	if why, known := overloaded(res.Load); !known {
		return unknown(why)
	} else if why != "" {
		return no(atMost, apigen.ReleaseNodeDtoReasonBusy, why)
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
	return some(name, apigen.ReleaseNodeDtoHomeNodesControl, running, atMost, fits)
}

// overloaded says why a node with that load gets no new request, "" when nothing
// speaks against it. known is false when a figure is missing and no other one
// decides. A disk that is behind shows in the load average. How long work waited
// for the disk (waiting.ioPercent) has no threshold yet (qits-5342).
func overloaded(l *nodescontrol.Load) (why string, known bool) {
	if l == nil {
		return "Its load is not known.", false
	}
	var out []string
	average := l.Average != nil && l.Average.CPUs != nil && *l.Average.CPUs > 0
	if average && l.Average.OneMinute >= float64(*l.Average.CPUs) {
		out = append(out, fmt.Sprintf("its load is %.1f on %d CPUs", l.Average.OneMinute, *l.Average.CPUs))
	}
	busy := l.Busy != nil && l.Seconds != nil && *l.Seconds >= busySeconds
	if busy && l.Busy.Percent >= busyPercent {
		out = append(out, fmt.Sprintf("its CPUs are %.0f %% busy", l.Busy.Percent))
	}
	if len(out) > 0 {
		return "It is overloaded: " + strings.Join(out, ", ") + ".", true
	}
	if !average || !busy {
		return "Its load is not known yet.", false
	}
	return "", true
}

// How the memory of a typical request is learned: as qits-system does (its
// RequestEstimate), so that a node takes about as many in either home.
const (
	// TypicalAmong is how many of the newest requests are looked at.
	TypicalAmong = 20
	// UnknownMB stands in for each of them that is missing: what an image build
	// asks for by itself (checkout.DefaultImageBuildMB).
	UnknownMB = 4000
	// IdleMB is what a container holds that does nothing.
	IdleMB         = 128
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

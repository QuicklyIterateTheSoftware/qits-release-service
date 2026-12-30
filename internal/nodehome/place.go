package nodehome

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/room"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// Where a request goes, as a system.Places.

type places struct{ s *Service }

// Places are the places of the requests on the listed nodes.
func (s *Service) Places() system.Places { return places{s} }

func (p places) HoldVolume(ctx context.Context, workKey string, requires []string) (system.Volume, error) {
	return p.s.hold(ctx, workKey, "", false, requires)
}

func (p places) HoldVolumeOn(ctx context.Context, workKey, targetID string, force bool, requires []string) (system.Volume, error) {
	return p.s.hold(ctx, workKey, targetID, force, requires)
}

func (p places) Room(ctx context.Context) ([]system.Room, error) {
	rooms, _, err := p.s.rooms(ctx)
	return rooms, err
}

func (p places) ReleaseVolume(ctx context.Context, workKey string) error {
	left, err := p.s.q().LeaveNodeVolume(ctx, store.LeaveNodeVolumeParams{Now: p.s.now(), WorkKey: workKey})
	if err == nil && len(left) > 0 {
		p.s.poke()
	}
	return err
}

func lost(op string) error { return system.Refusal(op, 409, system.CodeVolumeLost) }

func (s *Service) hold(ctx context.Context, workKey, targetID string, force bool, requires []string) (system.Volume, error) {
	const op = "holdWorkVolume"
	q := s.q()
	v, err := q.GetNodeVolume(ctx, workKey)
	switch {
	case err == nil && v.Lost:
		return system.Volume{}, lost(op)
	case err == nil:
		return system.Volume{WorkKey: workKey, TargetID: v.NodeID, VolumeName: Directory(workKey)}, nil
	case !none(err):
		return system.Volume{}, err
	}
	switch had, err := q.HasReleaseVolume(ctx, workKey); {
	case err != nil:
		return system.Volume{}, err
	case had:
		// It had a place and has none any more, or its volume was one of qits-system.
		return system.Volume{}, lost(op)
	}
	list, err := q.ListReleaseNodes(ctx)
	if err != nil {
		return system.Volume{}, err
	}
	listed := func(id string) bool {
		return slices.ContainsFunc(list, func(n store.ReleaseNode) bool { return n.NodeID == id })
	}
	switch {
	case targetID != "" && !listed(targetID):
		return system.Volume{}, &system.Refused{Op: op, Status: 409, Code: system.CodeTargetUnavailable, Message: "the node is not on the list of nodes for releases"}
	case len(list) == 0:
		s.waiting("place "+workKey, time.Time{}, "a release request waits for a place on a node", "request", workKey, "reason", system.ErrNoNodes.Error())
		return system.Volume{}, system.ErrNoNodes
	case targetID != "":
		return s.place(ctx, workKey, targetID, force, requires, nil)
	}

	rooms, f, err := s.rooms(ctx)
	if err != nil {
		return system.Volume{}, err
	}
	if !slices.ContainsFunc(rooms, func(r system.Room) bool { return (r.Away == "" || r.Held) && r.Reports(requires) }) && len(requires) > 0 {
		return system.Volume{}, &system.CapabilityError{Requires: requires}
	}
	reasons := why(rooms, requires)
	largest, err := q.LargestStepMemory(ctx, workKey)
	if err != nil {
		return system.Volume{}, err
	}
	rooms = slices.DeleteFunc(system.ForNew(rooms, requires, int(largest)), func(r system.Room) bool { return r.Away != "" || r.RequestsFree <= 0 })
	var busy error = system.ErrTargetsBusy
	if len(rooms) == 0 {
		busy = &system.Busy{Nodes: reasons}
	}
	for _, r := range rooms {
		got, err := s.place(ctx, workKey, r.TargetID, false, requires, &reading{rooms, f})
		switch {
		case err == nil:
			s.waited("place " + workKey)
			return got, nil
		case system.InUse(err):
			// What it had there before is still being deleted.
			busy = err
		case system.Unavailable(err), errors.Is(err, system.ErrCapabilityUnavailable):
		default:
			return got, err
		}
	}
	s.waiting("place "+workKey, time.Time{}, "a release request waits for a place on a node", "request", workKey, "reason", reasons)
	return system.Volume{}, busy
}

// errFaster: another request took a place on the node since its room was read.
var errFaster = errors.New("another request was faster")

// place gives the request a place on a listed node. By name (force) it gets one also when
// the node is full or overloaded, but never when it cannot run a request at all. read is a
// reading of the rooms from just now, nil for none: one that another request was faster than
// is noticed, and read anew.
func (s *Service) place(ctx context.Context, workKey, nodeID string, force bool, requires []string, read *reading) (system.Volume, error) {
	const op = "holdWorkVolume"
	for range 3 {
		if read == nil {
			rooms, f, err := s.rooms(ctx)
			if err != nil {
				return system.Volume{}, err
			}
			read = &reading{rooms, f}
		}
		rooms, f := read.rooms, read.f
		read = nil
		at := slices.IndexFunc(rooms, func(r system.Room) bool { return r.TargetID == nodeID })
		if at < 0 {
			return system.Volume{}, system.Refusal(op, 409, system.CodeTargetUnavailable)
		}
		r := rooms[at]
		switch {
		case !r.Reports(requires):
			return system.Volume{}, &system.CapabilityError{Requires: requires, Target: r.Name}
		case r.Away != "" || r.RequestsFree <= 0 && !force:
			return system.Volume{}, &system.Refused{Op: op, Status: 409, Code: system.CodeTargetUnavailable, Message: r.Detail}
		}
		err := s.tx(ctx, func(q *store.Queries) error {
			if err := q.LockNode(ctx, nodeID); err != nil {
				return err
			}
			n, err := q.CountNodeVolumes(ctx, store.CountNodeVolumesParams{WorkKey: workKey, NodeID: nodeID})
			switch {
			case err != nil:
				return err
			case n.Left > 0:
				return system.Refusal(op, 409, system.CodePurging)
			case int(n.Held) != f.taken[nodeID]:
				return errFaster
			}
			return q.AddNodeVolume(ctx, store.AddNodeVolumeParams{WorkKey: workKey, NodeID: nodeID, NodeName: r.Name, Requires: slices.Clip(append([]string{}, requires...)), HeldAt: s.now()})
		})
		var pg *pgconn.PgError
		switch {
		case errors.As(err, &pg) && pg.Code == "23505":
			// Another process placed this same request.
			v, err := s.q().GetNodeVolume(ctx, workKey)
			if err != nil {
				return system.Volume{}, err
			}
			return system.Volume{WorkKey: workKey, TargetID: v.NodeID, VolumeName: Directory(workKey)}, nil
		case errors.Is(err, errFaster):
			continue
		case err != nil:
			return system.Volume{}, err
		}
		s.log().Info("a release request got a place at nodes-control", "work key", workKey, "node", r.Name)
		s.poke()
		return system.Volume{WorkKey: workKey, TargetID: nodeID, VolumeName: Directory(workKey)}, nil
	}
	return system.Volume{}, system.Refusal(op, 409, system.CodeTargetUnavailable)
}

// facts is what the rooms were answered from: how many places were taken on each node.
type facts struct{ taken map[string]int }

// reading is one answer of rooms.
type reading struct {
	rooms []system.Room
	f     facts
}

// rooms is what internal/room says of the listed nodes.
func (s *Service) rooms(ctx context.Context) ([]system.Room, facts, error) {
	placed, taken, err := s.placed(ctx)
	if err != nil {
		return nil, facts{}, err
	}
	out := facts{taken: taken}
	list, err := s.List(ctx)
	if err != nil || len(placed.Listed) == 0 {
		return nil, out, err
	}
	f := room.Facts{Placed: placed}
	read := room.Containers{API: s.API, Service: s.Subject, Now: s.now, Placed: func(context.Context) (room.Placed, error) { return placed, nil }}
	if _, f.NodesControl, err = read.Read(ctx); err != nil {
		return nil, facts{}, err
	}
	spare, err := s.spare(ctx)
	if err != nil {
		return nil, facts{}, err
	}
	if err := s.observe(ctx, f.NodesControl.Resources); err != nil {
		return nil, facts{}, err
	}
	withSpare(&f.NodesControl, spare)
	if s.TypicalMB != nil {
		if f.TypicalMB, err = s.TypicalMB(ctx); err != nil {
			return nil, facts{}, err
		}
	}
	standing, err := s.standing(ctx)
	if err != nil {
		return nil, facts{}, err
	}
	owed, err := s.owed(ctx)
	if err != nil {
		return nil, facts{}, err
	}
	rooms := make([]system.Room, 0, len(list))
	for _, n := range list {
		if !placed.Listed[n.NodeID] {
			continue
		}
		r := listedRoom(f, system.Node{ID: n.NodeID, Name: n.NodeName}, owed[n.NodeID], standing.of(n.NodeID))
		if most, last, known := s.most(n.NodeID); known && r.TotalMB > 0 {
			r.MostMB, r.FitsMB = max(1, most), max(1, last.besideOthers())
			r.FreeMB = min(r.FreeMB, r.FitsMB)
		}
		r.Work, r.CPUs = f.Work(n.NodeID, r.Provisioned)
		rooms = append(rooms, r)
	}
	return rooms, out, nil
}

// withSpare counts what the containers there give back at once (Service.spare) as free.
func withSpare(n *room.NodesControl, spare map[string]int64) {
	n.Resources, n.Memory = slices.Clone(n.Resources), slices.Clone(n.Memory)
	for i, r := range n.Resources {
		mb := spare[r.NodeID]
		if mb == 0 || r.ContainerMemory == nil {
			continue
		}
		m := *r.ContainerMemory
		free := m.FreeBytes >> 20
		m.FreeBytes += mb << 20
		n.Resources[i].ContainerMemory = &m
		for j, of := range n.Memory {
			// Less than what is free is for the turn of another service, or for the allotment.
			if of.Node.ID == r.NodeID && of.NewJobMB != nil && *of.NewJobMB >= free {
				n.Memory[j].NewJobMB = new(*of.NewJobMB + mb)
			}
		}
	}
}

// listedRoom is a listed node as internal/checkout reads a node.
func listedRoom(f room.Facts, t system.Node, owed int, standing standing) system.Room {
	n := f.At(t)
	r := system.Room{TargetID: t.ID, Name: t.Name, Detail: text(n.Detail), RequestsFree: int(n.Fits), Provisioned: int(n.Running), BeginsMB: room.BeginMB}
	if f.NodesControl.KVM[t.ID] {
		r.Capabilities = append(r.Capabilities, "kvm")
	}
	if n.Reason != nil {
		switch *n.Reason {
		case apigen.ReleaseNodeDtoReasonBusy, apigen.ReleaseNodeDtoReasonFull:
		case apigen.ReleaseNodeDtoReasonMaintenance, apigen.ReleaseNodeDtoReasonQuarantined:
			r.Away, r.Held = r.Detail, true
			if m, ok := f.NodesControl.Maintenance[t.ID]; ok {
				r.MaintenanceUntil = m.Until
			}
		default:
			r.Away = r.Detail
		}
	}
	if r.Away == "" {
		r.MemoryFree = max(0, int(n.AtMost-n.Running))
	}
	for _, res := range f.NodesControl.Resources {
		if res.NodeID == t.ID && res.ContainerMemory != nil {
			r.TotalMB = int(res.ContainerMemory.UsableBytes >> 20)
			r.MostMB = max(1, r.TotalMB-standing.mb)
			r.SizeMB = r.MostMB
			if r.Away == "" {
				free := res.ContainerMemory.FreeBytes >> 20
				for _, m := range f.NodesControl.Memory {
					if m.Node.ID == t.ID && m.NewJobMB != nil {
						// Less when it is the turn of another service.
						free = min(free, *m.NewJobMB)
					}
				}
				// Never more than one step can have there: a request that needs more goes
				// elsewhere, also while the builder is only about to start.
				r.FreeMB = max(0, min(int(free)-owed-standing.comingMB, r.MostMB))
			}
		}
	}
	return r
}

// largestMB is the most that one step can have on any node when nothing else runs there, 0
// when its request can begin on none, and known whether every node said it. While no node is
// listed nothing is known: another one may come.
func (s *Service) largestMB(ctx context.Context, requires []string) (mb int, known bool) {
	rooms, _, err := s.rooms(ctx)
	if err != nil || len(rooms) == 0 {
		return 0, false
	}
	standing, err := s.standing(ctx)
	if err != nil {
		return 0, false
	}
	known = true
	for _, r := range rooms {
		if !r.Reports(requires) {
			continue
		}
		if r.TotalMB == 0 {
			// Nobody knows how large it is.
			known = false
		}
		// What others use there now comes back: that is a reason to wait or to move, and
		// never one to fail.
		total := r.TotalMB - standing.of(r.TargetID).mb
		if total < r.BeginsMB {
			total = 0
		}
		mb = max(mb, total)
	}
	return mb, known
}

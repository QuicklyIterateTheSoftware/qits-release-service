package nodehome

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/room"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-system-golib/leases"
)

// Where a request goes: the places on the nodes of both homes, as one system.System.

type bothSystems struct {
	system.System
	s *Service
}

// System is qits-system with the places of the listed nodes. The rest of it is
// qits-system's as it is.
func (s *Service) System() system.System { return bothSystems{s.QitsSystem, s} }

func (b bothSystems) HoldVolume(ctx context.Context, workKey string, requires []string) (system.Volume, error) {
	return b.HoldVolumeOn(ctx, workKey, "", false, requires)
}

func (b bothSystems) HoldVolumeOn(ctx context.Context, workKey, targetID string, force bool, requires []string) (system.Volume, error) {
	return b.s.hold(ctx, workKey, targetID, force, requires)
}

// StartStep hands on a lease for a step, which only an image build still has: the one that
// goes to the runner's builder, since its request's container cannot build it. A request at
// nodes-control has nothing on a node of qits-system, so there is nobody to take it.
func (b bothSystems) StartStep(ctx context.Context, l system.StepLease) (system.Lease, error) {
	switch v, err := b.s.q().GetNodeVolume(ctx, l.WorkKey); {
	case err == nil:
		return system.Lease{}, &leases.Refused{Op: "build an image", Status: 422, Message: "its request has its containers from nodes-control, on " +
			v.NodeName + ": neither the image builder of that node nor the one of the request could build it, and there is no runner's builder there"}
	case !none(err):
		return system.Lease{}, err
	}
	return b.System.StartStep(ctx, l)
}

func (b bothSystems) Room(ctx context.Context, imageBuild bool) ([]system.Room, error) {
	// A system.Partial has the listed nodes without the others.
	rooms, _, err := b.s.rooms(ctx, imageBuild)
	return rooms, err
}

// ReleaseVolume gives the place back in both homes: one that is not held is no error.
func (b bothSystems) ReleaseVolume(ctx context.Context, workKey string) error {
	left, err := b.s.q().LeaveNodeVolume(ctx, store.LeaveNodeVolumeParams{Now: b.s.now(), WorkKey: workKey})
	if err != nil {
		return err
	}
	if len(left) > 0 {
		b.s.poke()
	}
	was, err := b.s.q().HeldReleaseVolume(ctx, workKey)
	if err != nil && !none(err) {
		return err
	}
	if len(left) == 0 && !strings.HasPrefix(text(was), "/") {
		return b.System.ReleaseVolume(ctx, workKey)
	}
	// It is at nodes-control, and qits-system has nothing of it but what an answer that was
	// lost may have left there.
	if err := b.s.ofFirst(ctx, func(ctx context.Context) error { return b.System.ReleaseVolume(ctx, workKey) }); err != nil {
		b.s.log().Info("qits-system could not be told that a request which is not there has ended", "work key", workKey, "error", err)
	}
	return nil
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
	was, err := q.HasReleaseVolumeAt(ctx, workKey)
	switch {
	case err == nil && len(text(was.VolumeName)) > 0 && text(was.VolumeName)[0] == '/':
		// It had a place on a node of nodes-control, and has none.
		return system.Volume{}, lost(op)
	case err == nil:
		// It keeps the home it began with.
		return s.QitsSystem.HoldVolumeOn(ctx, workKey, targetID, force, requires)
	case !none(err):
		return system.Volume{}, err
	}
	list, err := q.ListReleaseNodes(ctx)
	if err != nil {
		return system.Volume{}, err
	}
	listed := func(id string) bool {
		return slices.ContainsFunc(list, func(n store.ReleaseNode) bool { return n.NodeID == id })
	}
	if len(list) == 0 || targetID != "" && !listed(targetID) {
		return s.QitsSystem.HoldVolumeOn(ctx, workKey, targetID, force, requires)
	}
	if targetID != "" {
		return s.place(ctx, workKey, targetID, force, requires, nil)
	}

	// qits-system does not know of the other home, so it is always told a node.
	rooms, f, err := s.rooms(ctx, false)
	unknown := error(nil)
	if system.IsPartial(err) {
		unknown, err = err, nil
	}
	if err != nil {
		return system.Volume{}, err
	}
	if !slices.ContainsFunc(rooms, func(r system.Room) bool { return (r.Away == "" || r.Held) && r.Reports(requires) }) && len(requires) > 0 {
		if unknown != nil {
			// One of the others may have it.
			return system.Volume{}, unknown
		}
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
		var got system.Volume
		if listed(r.TargetID) {
			got, err = s.place(ctx, workKey, r.TargetID, false, requires, &reading{rooms, f})
		} else {
			got, err = s.QitsSystem.HoldVolumeOn(ctx, workKey, r.TargetID, false, requires)
		}
		switch {
		case err == nil:
			s.waited("place " + workKey)
			return got, nil
		case system.InUse(err):
			// What it had there before is still being deleted.
			busy = err
		case system.Unavailable(err), system.NoTarget(err), errors.Is(err, system.ErrTargetsBusy), errors.Is(err, system.ErrCapabilityUnavailable):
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
			rooms, f, err := s.rooms(ctx, false)
			if err != nil && !system.IsPartial(err) {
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
			return system.Volume{}, &leases.Refused{Op: op, Status: 409, Code: system.CodeTargetUnavailable, Message: r.Detail}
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
				return system.Refusal(op, 409, leases.CodeWorkVolumePurging)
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

// rooms is the room of every node: qits-system's answer, and for the listed nodes what
// internal/room says of them. With a system.Partial it is only the listed nodes.
func (s *Service) rooms(ctx context.Context, imageBuild bool) ([]system.Room, facts, error) {
	placed, taken, err := s.placed(ctx)
	if err != nil {
		return nil, facts{}, err
	}
	var rooms []system.Room
	var unknown error
	if len(placed.Listed) == 0 {
		rooms, err = s.QitsSystem.Room(ctx, imageBuild)
		if err != nil || len(placed.HeldMB) == 0 {
			return rooms, facts{}, err
		}
	} else if err := s.ofFirst(ctx, func(ctx context.Context) (err error) {
		rooms, err = s.QitsSystem.Room(ctx, imageBuild)
		return err
	}); err != nil {
		rooms, unknown = nil, &system.Partial{Err: err}
	}
	out := facts{taken: taken}
	f := room.Facts{Placed: placed}
	if len(placed.Listed) > 0 {
		listed, err := s.Listed(ctx)
		if err != nil {
			return nil, facts{}, err
		}
		if f.Targets, err = s.targets(ctx, listed); err != nil && !system.IsPartial(err) {
			return nil, facts{}, err
		}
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
	}
	standing, err := s.standing(ctx)
	if err != nil {
		return nil, facts{}, err
	}
	owed, err := s.owed(ctx)
	if err != nil {
		return nil, facts{}, err
	}
	for i, r := range rooms {
		if !placed.Listed[r.TargetID] {
			// Those that are still in containers of nodes-control there.
			elsewhere := len(placed.HeldMB[r.TargetID])
			rooms[i].RequestsFree = max(0, r.RequestsFree-elsewhere)
			rooms[i].Work, rooms[i].CPUs = f.Work(r.TargetID, r.Provisioned+elsewhere)
		}
	}
	list, err := s.List(ctx)
	if err != nil {
		return nil, facts{}, err
	}
	for _, n := range list {
		if !placed.Listed[n.NodeID] {
			continue
		}
		t := system.ReleaseTarget{ID: n.NodeID, Name: n.NodeName}
		if at := slices.IndexFunc(f.Targets, func(t system.ReleaseTarget) bool { return t.ID == n.NodeID }); at >= 0 {
			t = f.Targets[at]
		}
		at := slices.IndexFunc(rooms, func(r system.Room) bool { return r.TargetID == n.NodeID })
		if at < 0 {
			rooms = append(rooms, system.Room{})
			at = len(rooms) - 1
		}
		r := listedRoom(f, t, rooms[at].Capabilities, owed[n.NodeID], standing.of(n.NodeID))
		if most, last, known := s.most(n.NodeID); known && r.TotalMB > 0 {
			r.MostMB, r.FitsMB = max(1, most), max(1, last.besideOthers())
			r.FreeMB = min(r.FreeMB, r.FitsMB)
		}
		r.Work, r.CPUs = f.Work(n.NodeID, r.Provisioned)
		rooms[at] = r
	}
	return rooms, out, unknown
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

// listedRoom is a listed node as internal/checkout reads a node. It has no fixed number of
// requests (RequestsAtOnce 0), so none is moved off for being one too many.
func listedRoom(f room.Facts, t system.ReleaseTarget, capabilities []string, owed int, standing standing) system.Room {
	n := f.At(t)
	r := system.Room{TargetID: t.ID, Name: t.Name, Detail: text(n.Detail), RequestsFree: int(n.Fits), Provisioned: int(n.Running), Capabilities: slices.Clone(capabilities), BeginsMB: room.BeginMB}
	if f.NodesControl.KVM[t.ID] && !slices.Contains(r.Capabilities, "kvm") {
		r.Capabilities = append(r.Capabilities, "kvm")
	}
	if n.Reason != nil {
		switch *n.Reason {
		case apigen.ReleaseNodeDtoReasonBusy, apigen.ReleaseNodeDtoReasonFull:
		case apigen.ReleaseNodeDtoReasonMaintenance, apigen.ReleaseNodeDtoReasonQuarantined:
			r.Away, r.Held = r.Detail, true
			if t.Maintenance != nil {
				r.MaintenanceUntil = t.Maintenance.Until
			} else if m, ok := f.NodesControl.Maintenance[t.ID]; ok {
				r.MaintenanceUntil = m.Until
			}
		default:
			r.Away = r.Detail
		}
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
// when its request can begin on none, and known whether every node said it.
func (s *Service) largestMB(ctx context.Context, requires []string) (mb int, known bool) {
	rooms, _, err := s.rooms(ctx, false)
	if err != nil {
		return 0, false
	}
	standing, err := s.standing(ctx)
	if err != nil {
		return 0, false
	}
	known = true
	listed, err := s.Listed(ctx)
	if err != nil {
		return 0, false
	}
	for _, r := range rooms {
		if !r.Reports(requires) {
			continue
		}
		total := r.TotalMB
		if total == 0 && r.Away != "" {
			// Nobody knows how large it is.
			known = false
		}
		if slices.ContainsFunc(listed, func(n Node) bool { return n.ID == r.TargetID }) {
			if total == 0 {
				known = false
			}
			// What others use there now comes back: that is a reason to wait or to move, and
			// never one to fail.
			total -= standing.of(r.TargetID).mb
			if total < r.BeginsMB {
				total = 0
			}
		}
		mb = max(mb, total)
	}
	return mb, known
}

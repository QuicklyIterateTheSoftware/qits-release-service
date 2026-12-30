package nodehome

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/room"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// The containers of both homes as one target.Containers.

// workRoot is where a request's directory is in its container and in a preparer, as in
// the leases (systemtarget.PreparerRoot).
const workRoot = "/work"

// Containers is the containers of a release target, in either home.
type Containers struct{ s *Service }

// Containers answers the containers of both homes.
func (s *Service) Containers() *Containers { return &Containers{s} }

var (
	_ target.Containers    = (*Containers)(nil)
	_ target.Ranker        = (*Containers)(nil)
	_ target.SharedBuilder = (*Containers)(nil)
)

// stateOf is a container's state in the words of internal/target.
func stateOf(c nodescontrol.Container) string {
	state := c.State
	if state == nodescontrol.StateNodeAway {
		// What it was doing: whether it is given up is decided by the time (loop.go).
		state = text(c.LastState)
	}
	switch state {
	case nodescontrol.StateRunning:
		return target.Running
	case nodescontrol.StateWaiting, nodescontrol.StatePulling, nodescontrol.StateStarting, nodescontrol.StateRestarting, "":
		return target.Starting
	}
	return target.Ended
}

// row is a container of this home.
type row = store.GetNodeContainerRow

// Start implements target.Containers. The container is written down with its id before it
// is asked for, so that one whose answer was lost is found.
func (b *Containers) Start(ctx context.Context, spec target.Spec) (target.Container, error) {
	s := b.s
	q := s.q()
	v, err := q.GetNodeVolume(ctx, spec.WorkKey)
	if none(err) {
		return s.Leases.Start(ctx, spec)
	}
	if err != nil {
		return target.Container{}, err
	}
	if v.Lost {
		return target.Container{}, lost("startContainer")
	}
	got, err := q.GetNodeContainerOf(ctx, spec.OwnerRef)
	r := row(got)
	var made *nodescontrol.Request
	switch {
	case none(err):
		if r, made, err = s.create(ctx, v, spec); err != nil {
			return target.Container{}, err
		}
	case err != nil:
		return target.Container{}, err
	}
	if int(r.Priority) != spec.Priority {
		if _, err := q.RankNodeVolume(ctx, store.RankNodeVolumeParams{Priority: int32(spec.Priority), ContainerID: r.ContainerID}); err != nil {
			return target.Container{}, err
		}
	}
	if r.Generation == nil && r.EndingAt == nil {
		if r, err = s.request(ctx, r, spec, made); err != nil {
			return target.Container{}, err
		}
	}
	return s.get(ctx, r)
}

func askOf(v store.ReleaseNodeVolume, id string, spec target.Spec) Ask {
	return Ask{NodeID: v.NodeID, NodeName: v.NodeName, ContainerID: id, WorkKey: spec.WorkKey, OwnerRef: spec.OwnerRef, Spec: spec}
}

// create writes a new container down. After containers that failed it waits a little, and
// after a few the step fails: somebody has to look. It also answers what the container is asked
// for with, unless another process was faster.
func (s *Service) create(ctx context.Context, v store.ReleaseNodeVolume, spec target.Spec) (row, *nodescontrol.Request, error) {
	// First, as such a node may not even get its directory ready: the request says why it waits, and can move.
	if err := s.open(ctx, v.NodeID, v.NodeName); err != nil {
		return row{}, nil, err
	}
	if v.Failures > 0 && v.FailedAt != nil {
		why := ""
		if v.FailedWhy != "" {
			why = ": " + v.FailedWhy
		}
		if v.Failures >= tooOften {
			// The next step begins to count anew.
			if err := s.q().ClearNodeFailures(ctx, v.ID); err != nil {
				return row{}, nil, err
			}
			return row{}, nil, &target.RefusedError{Detail: fmt.Sprintf("%d containers in a row ended on %s before they were of use%s", v.Failures, v.NodeName, why)}
		}
		if at := v.FailedAt.Add(time.Duration(v.Failures-1) * time.Minute); s.now().Before(at) {
			return row{}, nil, &target.WaitsError{Detail: fmt.Sprintf("its container ended on %s%s; a new one is asked for at %s", v.NodeName, why, at.UTC().Format("15:04:05Z"))}
		}
	}
	if s.Files == nil {
		return row{}, nil, &target.WaitsError{Detail: "this version of qits-release cannot make its container at nodes-control"}
	}
	a := askOf(v, uuid.NewString(), spec)
	req, err := s.prepared(ctx, a)
	if err != nil {
		return row{}, nil, err
	}
	made := req
	req.Node, req.MemoryMB, req.Secrets, req.RegistryLogin = v.NodeID, room.BeginMB, nil, nil
	for _, t := range req.Tmpfs {
		// One that is larger than the memory is refused; its first step may use it.
		req.MemoryMB = max(req.MemoryMB, t.SizeMB)
	}
	stored, err := json.Marshal(req)
	if err != nil {
		return row{}, nil, err
	}
	if _, err := s.q().AddNodeContainer(ctx, store.AddNodeContainerParams{ContainerID: a.ContainerID, OwnerRef: spec.OwnerRef,
		Request: stored, CreatedAt: s.now(), VolumeID: v.ID}); err != nil {
		return row{}, nil, err
	}
	got, err := s.q().GetNodeContainerOf(ctx, spec.OwnerRef)
	if none(err) {
		return row{}, nil, &target.WaitsError{Detail: "its request leaves " + v.NodeName}
	}
	if err != nil || got.ContainerID != a.ContainerID {
		return row(got), nil, err
	}
	return row(got), &made, nil
}

// prepared makes the directory and answers the request.
func (s *Service) prepared(ctx context.Context, a Ask) (nodescontrol.Request, error) {
	err := s.Files.Prepare(ctx, a)
	var req nodescontrol.Request
	if err == nil {
		req, err = s.Files.Request(ctx, a)
	}
	if not, ok := errors.AsType[*NotReady](err); ok {
		return req, &target.WaitsError{Detail: not.Why}
	}
	if failed, ok := errors.AsType[*Failed](err); ok {
		return req, &target.RefusedError{Detail: failed.Why}
	}
	return req, err
}

// open is a target.WaitsError when a node takes no new containers now, by qits-system or by
// its health check at nodes-control.
func (s *Service) open(ctx context.Context, node, name string) error {
	why, err := s.closed(ctx, node)
	if err != nil {
		return err
	}
	if why == "" {
		if ill := s.unwell(ctx, node); ill != "" {
			why = illness(ill, name)
		}
	}
	if why != "" {
		return &target.WaitsError{Detail: why}
	}
	return nil
}

// illness is what a request says that waits for a node whose health check fails.
// internal/checkout knows it by the last words (nodeHeld).
func illness(why, name string) string {
	return "its health check at nodes-control fails: " + clip(why, 300) + "; the node " + name + " is quarantined"
}

// closed says why qits-system keeps new containers off a node, "" when it does not.
// nodes-control does not know of its windows, and refuses for its own ones itself. While
// qits-system is silent, what it said last holds.
func (s *Service) closed(ctx context.Context, node string) (string, error) {
	nodes, err := s.nodes(ctx)
	if err != nil {
		return "", err
	}
	list, err := s.targets(ctx, nodes)
	if err != nil && !system.IsPartial(err) {
		return "", err
	}
	for _, t := range list {
		switch {
		case t.ID != node:
		case t.Quarantined:
			// internal/checkout moves a request off by these words (nodeHeld).
			return "the node " + t.Name + " is quarantined", nil
		case t.Maintenance != nil:
			until := "until a person ends it"
			if t.Maintenance.Until != nil {
				until = "until " + t.Maintenance.Until.UTC().Format("2006-01-02 15:04Z")
			}
			return "the node " + t.Name + " is in maintenance " + until, nil
		}
	}
	return "", nil
}

// request asks nodes-control for a container that it is not known to have. made is what was
// prepared for it just now, nil when nothing was.
func (s *Service) request(ctx context.Context, r row, spec target.Spec, made *nodescontrol.Request) (row, error) {
	if s.Files == nil {
		return r, &target.WaitsError{Detail: "this version of qits-release cannot make its container at nodes-control"}
	}
	q := s.q()
	if r.RequestedAt != nil {
		// The answer may have been lost.
		c, found, err := s.API.Container(ctx, r.ContainerID)
		if err != nil {
			return r, &target.WaitsError{Detail: "nodes-control does not answer; its container is asked for again"}
		}
		if found {
			return s.took(ctx, r, c)
		}
	}
	m, err := s.memory(ctx, r.ContainerID)
	if err != nil {
		return r, err
	}
	var req nodescontrol.Request
	if err := json.Unmarshal(r.Request, &req); err != nil {
		return r, err
	}
	if !s.mayAsk(m, req.MemoryMB, s.view.free(r.NodeID)) {
		// It keeps its turn, as it is asked for again before roomFor is over. One that cannot
		// be made is not, and does not hold up those behind it.
		return r, nil
	}
	if err := s.open(ctx, r.NodeID, r.NodeName); err != nil {
		return r, err
	}
	if waits, err := s.waitsItsTurn(ctx, r, spec, req.MemoryMB); err != nil || waits {
		return s.again(ctx, r, err)
	}
	if made == nil {
		again, err := s.prepared(ctx, Ask{NodeID: r.NodeID, NodeName: r.NodeName, ContainerID: r.ContainerID, WorkKey: r.WorkKey, OwnerRef: r.OwnerRef, Spec: spec})
		if err != nil {
			return r, err
		}
		made = &again
	}
	// What was stored is asked for, never something newer: that would be another container.
	req.Secrets = made.Secrets
	if s.Login != nil {
		if req.RegistryLogin, err = s.Login(ctx, r.ContainerID); err != nil {
			return r, &target.WaitsError{Detail: "the login for the pull of its image could not be had: " + err.Error()}
		}
	}
	now := s.now()
	n, err := q.AskNodeContainer(ctx, store.AskNodeContainerParams{Now: now, ContainerID: r.ContainerID})
	if err != nil {
		return r, err
	}
	if n == 0 {
		s.dropLogin(ctx, req.RegistryLogin)
		// It is to end, or another process has it already.
		got, err := q.GetNodeContainer(ctx, r.ContainerID)
		if none(err) {
			return r, &target.WaitsError{Detail: "its request leaves " + r.NodeName}
		}
		return got, err
	}
	r.RequestedAt = &now
	c, err := s.API.Put(ctx, r.ContainerID, req)
	if err == nil {
		return s.took(ctx, r, c)
	}
	p, refused := refusal(err)
	if !refused {
		s.log().Warn("nodes-control did not answer a request for a container; it is looked for", "container", r.ContainerID, "error", err)
		return r, &target.WaitsError{Detail: "nodes-control did not answer the request for its container; it is looked for"}
	}
	// nodes-control stored nothing of it.
	s.dropLogin(ctx, req.RegistryLogin)
	return s.refused(ctx, r, req.MemoryMB, spec.Requires, p)
}

func (s *Service) dropLogin(ctx context.Context, l *nodescontrol.RegistryLogin) {
	if l != nil && l.TokenID != "" && s.DropLogin != nil {
		s.DropLogin(ctx, l.TokenID)
	}
}

// again is r as it is stored now.
func (s *Service) again(ctx context.Context, r row, err error) (row, error) {
	if err != nil {
		return r, err
	}
	got, err := s.q().GetNodeContainer(ctx, r.ContainerID)
	if none(err) {
		return r, &target.WaitsError{Detail: "its request leaves " + r.NodeName}
	}
	return got, err
}

// waitsItsTurn says whether a container may not be asked for yet, as the free memory of its
// node is kept for those before it, and writes that down. One that finds too little memory in
// any case is asked for: nodes-control says why, and keeps the turn of this service.
func (s *Service) waitsItsTurn(ctx context.Context, r row, spec target.Spec, mb int) (bool, error) {
	kept, why, err := s.ahead(ctx, r, spec)
	if err != nil || kept == 0 && why == "" {
		return false, err
	}
	if why == "" {
		free, err := s.free(ctx, r.NodeID)
		if err != nil {
			return false, &target.WaitsError{Detail: "nodes-control did not say what " + r.NodeName + " has free; it is asked again"}
		}
		if free == nil || int64(mb) > *free || int64(mb) <= *free-int64(kept) {
			return false, nil
		}
		why = fmt.Sprintf("%s has %d MB free, and %d MB of them are kept for release requests before this one", r.NodeName, *free, kept)
	}
	err = s.tx(ctx, func(q *store.Queries) error {
		if _, err := q.HoldNodeContainer(ctx, store.HoldNodeContainerParams{RoomMb: new(int32(mb)), Now: s.now(), ContainerID: r.ContainerID}); none(err) {
			return nil
		} else if err != nil {
			return err
		}
		if _, err := q.AskNodeMemory(ctx, store.AskNodeMemoryParams{ContainerID: r.ContainerID, NodeID: r.NodeID, Now: s.now()}); err != nil {
			return err
		}
		return q.SayNodeMemory(ctx, store.SayNodeMemoryParams{Refused: clip(why, 2000), NeededMb: new(int64(mb)), Now: s.now(), ContainerID: r.ContainerID})
	})
	return true, err
}

// refused writes down what nodes-control answered instead of taking a container of mb. When
// another process had it taken meanwhile, the answer is old and changes nothing: its step may
// run already.
func (s *Service) refused(ctx context.Context, r row, mb int, requires []string, p *nodescontrol.Problem) (row, error) {
	now := s.now()
	hold := store.HoldNodeContainerParams{Now: now, ContainerID: r.ContainerID}
	never := ""
	switch p.Code {
	case nodescontrol.CodeNoSpace:
		if len(p.Maintenance) == 0 {
			hold.RoomMb = new(int32(mb))
			if never = s.neverBegins(ctx, r, mb, requires); never != "" {
				s.log().Warn("a release request can begin on no node", "container", r.ContainerID, "reason", never)
			}
		}
	case nodescontrol.CodeNodeUnfit:
		if why := s.unwell(ctx, r.NodeID); why != "" {
			// It is waited for as a maintenance is, and moved off in time: the step does not fail.
			p.Message = illness(why, r.NodeName)
			break
		}
		// While the node is away, look decides what becomes of the request.
		hold.Unfit = s.there(ctx, r.NodeID)
	case nodescontrol.CodeTooLarge, nodescontrol.CodeInvalidRequest, nodescontrol.CodeDirectoryRefused:
		never = "nodes-control refused its container on " + r.NodeName + ": " + p.Message
	}
	late := false
	err := s.tx(ctx, func(q *store.Queries) error {
		since, err := q.HoldNodeContainer(ctx, hold)
		if none(err) {
			late = true
			return nil
		}
		if err != nil {
			return err
		}
		if since != nil && now.Sub(*since) >= unfitFor {
			// Its agent may just be busy; what lasts is somebody's to repair.
			never = r.NodeName + " cannot run its container: " + p.Message
		}
		if never != "" || p.Code == nodescontrol.CodeEnded {
			return q.DeleteNodeContainer(ctx, r.ContainerID)
		}
		if _, err := q.AskNodeMemory(ctx, store.AskNodeMemoryParams{ContainerID: r.ContainerID, NodeID: r.NodeID, Now: now}); err != nil {
			return err
		}
		return q.SayNodeMemory(ctx, store.SayNodeMemoryParams{Refused: clip(p.Message, 2000), NeededMb: p.FreeMemoryNeededMB, Tried: true, Now: now, ContainerID: r.ContainerID})
	})
	switch {
	case err != nil:
		return r, err
	case late:
	case never != "":
		return r, &target.RefusedError{Detail: never}
	case p.Code == nodescontrol.CodeEnded:
		// The id is used up.
		return r, &target.WaitsError{Detail: "its container was given up at nodes-control; a new one is asked for"}
	}
	// The others there give back what they do not ask for.
	s.poke()
	return s.again(ctx, r, nil)
}

// neverBegins says why a container that is asked for with mb can begin on no node, whatever
// else ends there; "" when it can on one, or when that is not known.
func (s *Service) neverBegins(ctx context.Context, r row, mb int, requires []string) string {
	if _, has, known := s.usable(ctx, r.NodeID, resourcesFor); !known || has.always() >= mb {
		return ""
	}
	if anywhere, all := s.largestMB(ctx, requires); !all || anywhere > 0 {
		return ""
	}
	return fmt.Sprintf("no node can ever give a release request the %d MB that its container begins with (%s)", mb, s.neverFits(r.ContainerID, mb, r.NodeID, r.NodeName))
}

// unwell is what nodes-control finds wrong with a node that is there, "" when that is nothing or it does not say.
func (s *Service) unwell(ctx context.Context, node string) string {
	nodes, err := s.API.Nodes(ctx)
	if err != nil {
		return ""
	}
	for _, n := range nodes {
		if n.ID == node && n.Health != nil {
			return cmp.Or(n.Health.Reason, "it does not say why")
		}
	}
	return ""
}

// there says whether nodes-control hears from a node; false also when it does not answer.
func (s *Service) there(ctx context.Context, node string) bool {
	rows, err := s.nodeResources(ctx, resourcesFor)
	return err == nil && slices.ContainsFunc(rows, func(r nodescontrol.Resources) bool { return r.NodeID == node && r.State == nodescontrol.StateCurrent })
}

// took writes down that nodes-control has the container. From then on its memory is set by
// itself: the limit that it was asked for with is given back when somebody waits for it, or
// after a moment (kept). When another process wrote that
// down before, a step may have its memory already, and nothing is changed.
func (s *Service) took(ctx context.Context, r row, c nodescontrol.Container) (row, error) {
	err := s.tx(ctx, func(q *store.Queries) error {
		n, err := q.TakeNodeContainer(ctx, store.TakeNodeContainerParams{Generation: c.Generation, ContainerID: r.ContainerID})
		if err != nil || n == 0 {
			return err
		}
		if _, err := q.AskNodeMemory(ctx, store.AskNodeMemoryParams{ContainerID: r.ContainerID, NodeID: r.NodeID, Now: s.now()}); err != nil {
			return err
		}
		if err := q.SayNodeMemory(ctx, store.SayNodeMemoryParams{Now: s.now(), ContainerID: r.ContainerID}); err != nil {
			return err
		}
		return q.TookNodeMemory(ctx, store.TookNodeMemoryParams{Change: c.MemoryChange, SetMb: int32(c.MemoryMB), ContainerID: r.ContainerID})
	})
	if err != nil {
		return r, err
	}
	s.view.answered(c, s.now())
	s.kept(r.ContainerID, c.MemoryMB)
	if _, err := s.serve(ctx, r.NodeID); err != nil {
		s.log().Warn("the memory of a new container is given back later", "container", r.ContainerID, "error", err)
	}
	got, err := s.q().GetNodeContainer(ctx, r.ContainerID)
	if none(err) {
		return r, target.ErrNotFound
	}
	return got, err
}

// ended says why a container that is not running any more ended.
func ended(c nodescontrol.Container) string {
	why := "its container is " + c.State
	if c.OutOfMemory {
		why = "its container was killed for its memory"
	} else if c.ExitCode != nil {
		why += fmt.Sprintf(" with code %d", *c.ExitCode)
	}
	if p := text(c.Problem); p != "" {
		why += ": " + p
	}
	return clip(why, 1000)
}

// get is a container of this home as it is now. One that is not what was asked for any
// more, or does not run any more, is given up here: a new one is asked for under a new id.
func (s *Service) get(ctx context.Context, r row) (target.Container, error) {
	out := target.Container{ID: r.ContainerID, TargetID: r.NodeID, Root: workRoot, State: target.Ended}
	if r.EndingAt != nil || r.Lost || r.LeftAt != nil {
		out.Detail = r.EndingWhy
		return out, nil
	}
	m, err := s.memory(ctx, r.ContainerID)
	if err != nil {
		return out, err
	}
	if r.Generation == nil {
		out.State, out.Detail = target.Queued, m.Refused
		if r.RoomMb != nil {
			out.RoomMB = int(*r.RoomMb)
		}
		return out, nil
	}
	c, found, err := s.container(ctx, r.ContainerID, *r.Generation, m.Change)
	if err != nil {
		return target.Container{}, err
	}
	failed := false
	switch {
	case !found:
		out.Detail = "nodes-control does not have its container any more"
	case c.Generation != *r.Generation:
		// It was started again, by a person or after a maintenance: what ran in it is gone.
		out.Detail = "its container was started anew on " + r.NodeName
	default:
		out.State = stateOf(c)
		if out.State == target.Ended {
			out.Detail = ended(c)
			failed = c.State != nodescontrol.StateStopping && c.State != nodescontrol.StateStopped && c.State != nodescontrol.StateEnding
		}
	}
	if out.State == target.Ended {
		return out, s.end(ctx, r, out.Detail, failed)
	}
	s.memoryOf(&out, m, c)
	if out.State == target.Starting && c.State == nodescontrol.StatePulling {
		var req nodescontrol.Request
		_ = json.Unmarshal(r.Request, &req)
		out.Detail = "pulling " + req.Image
		if !c.StateSince.IsZero() {
			out.Detail += " since " + c.StateSince.UTC().Format(time.RFC3339)
		}
	}
	if out.State == target.Running && r.Failures > 0 && !c.StateSince.IsZero() && s.now().Sub(c.StateSince) >= settled {
		return out, s.q().ClearNodeFailures(ctx, r.VolumeID)
	}
	return out, nil
}

// end marks a container to be given up. failed counts it, once.
func (s *Service) end(ctx context.Context, r row, why string, failed bool) error {
	return s.tx(ctx, func(q *store.Queries) error {
		n, err := q.EndNodeContainer(ctx, store.EndNodeContainerParams{Now: s.now(), Why: why, ContainerID: r.ContainerID})
		if err != nil || n == 0 {
			return err
		}
		s.poke()
		if !failed {
			return nil
		}
		return q.CountNodeFailure(ctx, store.CountNodeFailureParams{Now: s.now(), ID: r.VolumeID, Why: why})
	})
}

// Get implements target.Containers.
func (b *Containers) Get(ctx context.Context, id string) (target.Container, error) {
	r, err := b.s.q().GetNodeContainer(ctx, id)
	if err == nil {
		return b.s.get(ctx, r)
	}
	if !none(err) {
		return target.Container{}, err
	}
	p, ok, err := b.s.preparerWith(ctx, id)
	if err != nil {
		return target.Container{}, err
	}
	if ok {
		return b.s.preparer(ctx, p)
	}
	return b.s.Leases.Get(ctx, id)
}

// Resize implements target.Containers.
func (b *Containers) Resize(ctx context.Context, id string, mb int) (target.Container, error) {
	s := b.s
	r, err := s.q().GetNodeContainer(ctx, id)
	if err == nil {
		if r.EndingAt == nil && r.Generation != nil {
			if err := s.resize(ctx, id, r.NodeID, r.NodeName, false, mb, r.Requires); err != nil {
				return target.Container{}, err
			}
		}
		return s.get(ctx, r)
	}
	if !none(err) {
		return target.Container{}, err
	}
	p, ok, err := s.preparerWith(ctx, id)
	if err != nil {
		return target.Container{}, err
	}
	if !ok {
		return s.Leases.Resize(ctx, id, mb)
	}
	if err := s.resize(ctx, id, p.NodeID, s.nameOf(ctx, p.NodeID), true, mb, nil); err != nil {
		return target.Container{}, err
	}
	return s.preparer(ctx, p)
}

func (s *Service) nameOf(ctx context.Context, node string) string {
	nodes, _ := s.nodes(ctx)
	for _, n := range nodes {
		if n.ID == node {
			return n.Name
		}
	}
	return node
}

// End implements target.Containers. The loop gives it up at nodes-control.
func (b *Containers) End(ctx context.Context, id, reason string) error {
	r, err := b.s.q().GetNodeContainer(ctx, id)
	if none(err) {
		return b.s.Leases.End(ctx, id, reason)
	}
	if err != nil {
		return err
	}
	return b.s.end(ctx, r, clip(reason, 1000), false)
}

// Rerank implements target.Ranker.
func (b *Containers) Rerank(ctx context.Context, id string, priority int) (bool, error) {
	n, err := b.s.q().RankNodeVolume(ctx, store.RankNodeVolumeParams{Priority: int32(priority), ContainerID: id})
	if err != nil || n > 0 {
		return n > 0, err
	}
	if _, err := b.s.q().GetNodeContainer(ctx, id); !none(err) {
		return false, err
	}
	if r, ok := b.s.Leases.(target.Ranker); ok {
		return r.Rerank(ctx, id, priority)
	}
	return false, target.ErrFixed
}

// The preparers.

// preparerWith is the preparer of this home with that container.
func (s *Service) preparerWith(ctx context.Context, id string) (Preparer, bool, error) {
	if s.Files == nil || id == "" {
		return Preparer{}, false, nil
	}
	all, err := s.Files.Preparers(ctx)
	for _, p := range all {
		if p.ContainerID == id {
			return p, true, nil
		}
	}
	return Preparer{}, false, err
}

// preparer is a preparer of this home as it is now. One that takes no command waits.
func (s *Service) preparer(ctx context.Context, p Preparer) (target.Container, error) {
	out := target.Container{ID: p.ContainerID, TargetID: p.NodeID, Root: workRoot, State: target.Queued, Detail: p.Why, Home: target.AtNodesControl}
	if p.ContainerID == "" {
		return out, nil
	}
	m, err := s.memory(ctx, p.ContainerID)
	if err != nil {
		return out, err
	}
	m.Preparer = true
	c, found, err := s.container(ctx, p.ContainerID, 0, m.Change)
	if err != nil {
		return target.Container{}, err
	}
	if !found {
		return out, nil
	}
	// It is started again, or replaced, under the same id: it never ends here.
	if state := stateOf(c); state != target.Ended {
		out.State = state
	}
	s.memoryOf(&out, m, c)
	if out.Detail == "" && p.Why != "" {
		out.Detail = p.Why
	}
	if p.Replacing || s.Files.Pending(ctx, p.NodeID) {
		out.State, out.Detail = target.Queued, target.ReplacingDetail
	}
	return out, nil
}

// Preparer implements target.Containers: a listed node's is the one of this home.
func (b *Containers) Preparer(ctx context.Context, node string) (target.Container, error) {
	return b.PreparerOf(ctx, node, "")
}

// PreparerOf is the preparer on a node for the request of workKey.
func (b *Containers) PreparerOf(ctx context.Context, node, workKey string) (target.Container, error) {
	s := b.s
	here := false
	if workKey != "" {
		v, err := s.q().GetNodeVolume(ctx, workKey)
		if err != nil && !none(err) {
			return target.Container{}, err
		}
		here = err == nil && v.NodeID == node
	} else {
		listed, err := s.Listed(ctx)
		if err != nil {
			return target.Container{}, err
		}
		for _, n := range listed {
			here = here || n.ID == node
		}
	}
	if !here || s.Files == nil {
		return s.Leases.Preparer(ctx, node)
	}
	p, err := s.Files.Preparer(ctx, node)
	if err != nil {
		return target.Container{}, err
	}
	p.NodeID = node
	return s.preparer(ctx, p)
}

// Preparers implements target.Containers. When nodes-control does not answer, its preparers
// are there without a state, and those in leases go on. When qits-system does not, the answer
// comes with a system.Partial.
func (b *Containers) Preparers(ctx context.Context) ([]target.Container, error) {
	s := b.s
	nodes, err := s.nodes(ctx)
	if err != nil {
		return nil, err
	}
	if len(nodes) == 0 || s.Files == nil {
		return s.Leases.Preparers(ctx)
	}
	var out []target.Container
	var unknown error
	if err := s.ofFirst(ctx, func(ctx context.Context) (err error) {
		out, err = s.Leases.Preparers(ctx)
		return err
	}); err != nil {
		out, unknown = nil, &system.Partial{Err: err}
	}
	all, err := s.Files.Preparers(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range all {
		if p.ContainerID == "" {
			continue
		}
		c, err := s.preparer(ctx, p)
		if err != nil {
			c = target.Container{ID: p.ContainerID, TargetID: p.NodeID, Root: workRoot, State: target.Queued, Detail: "nodes-control does not answer", Home: target.AtNodesControl}
		}
		out = append(out, c)
	}
	return out, unknown
}

// What the first home has beside target.Containers.

func (b *Containers) SetPreparerEnv(env map[string]string) {
	if l, ok := b.s.Leases.(interface{ SetPreparerEnv(map[string]string) }); ok {
		l.SetPreparerEnv(env)
	}
}

func (b *Containers) RecordPreparer(r target.PreparerRecord) {
	if l, ok := b.s.Leases.(interface {
		RecordPreparer(r target.PreparerRecord)
	}); ok {
		l.RecordPreparer(r)
	}
}

func (b *Containers) PreparerPendingUpdate() bool {
	l, ok := b.s.Leases.(interface{ PreparerPendingUpdate() bool })
	return ok && l.PreparerPendingUpdate()
}

// SyncPreparer exchanges the preparers of both homes. Those here look by themselves
// whether something runs in them.
func (b *Containers) SyncPreparer(ctx context.Context, busy bool) error {
	var err error
	if l, ok := b.s.Leases.(interface {
		SyncPreparer(ctx context.Context, busy bool) error
	}); ok {
		err = l.SyncPreparer(ctx, busy)
	}
	if b.s.Files == nil {
		return err
	}
	nodes, nerr := b.s.nodes(ctx)
	if nerr != nil {
		return errors.Join(err, nerr)
	}
	if len(nodes) > 0 {
		if ferr := b.s.Files.Sync(ctx, nil); ferr != nil {
			b.s.log().Warn("the preparers at nodes-control could not be looked after; they are looked at again", "error", ferr)
		}
	}
	return err
}

// Online answers the nodes that are there, and since when: internal/checkout ends a
// container whose step daemon stays away although its node is there. For a node with
// containers of both homes both have to say so.
func (b *Containers) Online(ctx context.Context) (map[string]time.Time, error) {
	s := b.s
	l, ok := s.Leases.(interface {
		Online(ctx context.Context) (map[string]time.Time, error)
	})
	if !ok {
		return nil, errors.New("this target does not say which nodes are connected")
	}
	kept, err := s.Kept(ctx)
	if err != nil {
		return nil, err
	}
	if len(kept) == 0 {
		return l.Online(ctx)
	}
	var out map[string]time.Time
	if err := s.ofFirst(ctx, func(ctx context.Context) (err error) {
		out, err = l.Online(ctx)
		return err
	}); err != nil {
		// Of the nodes with leases nobody knows it: they count as away, which ends nothing.
		out = map[string]time.Time{}
	}
	leased, err := s.q().ListLeaseHomeTargets(ctx)
	if err != nil {
		return nil, err
	}
	both := map[string]bool{}
	for _, id := range leased {
		both[id] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range kept {
		since, up := s.up[n.ID]
		was, connected := out[n.ID]
		switch {
		case !up || both[n.ID] && !connected:
			delete(out, n.ID)
		case both[n.ID] && was.After(since):
		default:
			out[n.ID] = since
		}
	}
	return out, nil
}

// The runners' shared image builder: a container of this home has none there.

func (b *Containers) BeginImageBuild(ctx context.Context, containerID, buildID, image string) (string, string, error) {
	if _, err := b.s.q().GetNodeContainer(ctx, containerID); err == nil {
		return "", "its container is not one of the node's runner", nil
	} else if !none(err) {
		return "", "", err
	}
	if l, ok := b.s.Leases.(target.SharedBuilder); ok {
		return l.BeginImageBuild(ctx, containerID, buildID, image)
	}
	return "", "", target.ErrNoSharedBuilder
}

func (b *Containers) EndImageBuild(ctx context.Context, containerID, buildID string) error {
	if _, err := b.s.q().GetNodeContainer(ctx, containerID); err == nil {
		return nil
	} else if !none(err) {
		return err
	}
	if l, ok := b.s.Leases.(target.SharedBuilder); ok {
		return l.EndImageBuild(ctx, containerID, buildID)
	}
	return target.ErrNoSharedBuilder
}

// What the reads of the requests show (internal/queue).

type reads struct{ s *Service }

// Reads is what qits-system says of this service's leases, with the containers of this home.
func (s *Service) Reads() interface {
	Uses(ctx context.Context) ([]system.Use, error)
	Preparers(ctx context.Context) ([]system.Preparer, error)
} {
	return reads{s}
}

func (r reads) Uses(ctx context.Context) ([]system.Use, error) {
	s := r.s
	rows, err := s.q().ListNodeContainers(ctx)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return s.QitsSystem.Uses(ctx)
	}
	var out []system.Use
	var unknown error
	if err := s.ofFirst(ctx, func(ctx context.Context) (err error) {
		out, err = s.QitsSystem.Uses(ctx)
		return err
	}); err != nil {
		out, unknown = nil, &system.Partial{Err: err}
	}
	for _, c := range rows {
		if c.EndingAt != nil {
			continue
		}
		got, err := s.get(ctx, row(c))
		if err != nil {
			got = target.Container{ID: c.ContainerID, TargetID: c.NodeID, State: target.Queued, Detail: "nodes-control does not answer"}
		}
		if got.State == target.Ended {
			continue
		}
		u := system.Use{ID: got.ID, WorkKey: c.WorkKey, SlotType: "RELEASE", TargetID: got.TargetID, State: leaseState(got.State), Detail: got.Detail, MemoryMB: got.HeldMB}
		if got.HeldMB < got.RequestedMB {
			u.RequestedMB = got.RequestedMB
		}
		out = append(out, u)
	}
	return out, unknown
}

// leaseState is a container's state in the words of a lease.
func leaseState(state string) string {
	if state == target.Starting {
		return system.Granted
	}
	return state
}

func (r reads) Preparers(ctx context.Context) ([]system.Preparer, error) {
	s := r.s
	nodes, err := s.nodes(ctx)
	if err != nil {
		return nil, err
	}
	if len(nodes) == 0 || s.Files == nil {
		return s.QitsSystem.Preparers(ctx)
	}
	var out []system.Preparer
	var unknown error
	if err := s.ofFirst(ctx, func(ctx context.Context) (err error) {
		out, err = s.QitsSystem.Preparers(ctx)
		return err
	}); err != nil {
		out, unknown = nil, &system.Partial{Err: err}
	}
	all, err := s.Files.Preparers(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range all {
		c, err := s.preparer(ctx, p)
		if err != nil {
			c = target.Container{State: target.Queued, Detail: "nodes-control does not answer"}
		}
		q := system.Preparer{LeaseID: p.ContainerID, TargetID: p.NodeID, State: leaseState(c.State), Detail: strings.TrimSpace(c.Detail), HeldMB: c.HeldMB}
		if c.HeldMB < c.RequestedMB {
			q.AskedMB = c.RequestedMB
		}
		out = append(out, q)
	}
	return out, unknown
}

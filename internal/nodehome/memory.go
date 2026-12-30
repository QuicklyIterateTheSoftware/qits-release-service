package nodehome

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/pglock"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// The memory of the containers at nodes-control, those of the preparers too (qits-5342).
//
// nodes-control takes a higher limit or refuses it, and keeps no place for who waits. So
// who gets memory first is decided here, by the rules that qits-system has for its leases:
// the preparer, then the requests by priority and by when they got their place. What an
// ask before needs is kept free for it, so a large step is not overtaken for ever by small
// ones; and a running request keeps room up to the most it asked for so far, so that it
// can end and give everything back.

// floor is what a container never has less than.
func floor(preparer bool) int {
	if preparer {
		return preparerMB
	}
	return idleMB
}

// wantedMB is the limit that a container is to have.
func wantedMB(m store.ReleaseNodeMemory) int { return max(floor(m.Preparer), int(m.AskedMb)) }

// owed is what the asks that wait on each node need yet.
func (s *Service) owed(ctx context.Context) (map[string]int, error) {
	rows, err := s.q().ListAllNodeMemory(ctx)
	out := map[string]int{}
	for _, m := range rows {
		out[m.NodeID] += max(0, wantedMB(m)-max(floor(m.Preparer), int(m.SetMb)))
	}
	if err != nil || len(rows) == 0 {
		return out, err
	}
	containers, err := s.q().ListNodeContainers(ctx)
	for _, c := range containers {
		out[c.NodeID] += s.roomMB(c)
	}
	return out, err
}

// spare is what the containers on each node have and do not ask for (MiB): they give it back
// as soon as another request there waits for it.
func (s *Service) spare(ctx context.Context) (map[string]int64, error) {
	rows, err := s.q().ListAllNodeMemory(ctx)
	out := map[string]int64{}
	for _, m := range rows {
		out[m.NodeID] += int64(max(0, int(m.SetMb)-wantedMB(m)))
	}
	return out, err
}

// roomMB is what a container that nodes-control does not have yet waits for, 0 when it waits
// for no room, or when its step does not ask any more.
func (s *Service) roomMB(c store.ListNodeContainersRow) int {
	if c.Generation != nil || c.EndingAt != nil || c.Lost || c.LeftAt != nil || c.RoomMb == nil || c.RoomAt == nil || s.now().Sub(*c.RoomAt) >= roomFor {
		return 0
	}
	return int(*c.RoomMb)
}

// ask is a container with its memory, as serve looks at it.
type ask struct {
	m    store.ReleaseNodeMemory
	c    nodescontrol.Container
	name string
	// v is nil for a preparer.
	v *store.ListNodeContainersRow
	// roomMB is of a container that waits for its place at nodes-control: it has none yet.
	// containers.go asks for it, in the order that is kept here.
	roomMB int
}

// turn says that it waits for the turn of this service at nodes-control, and that no free
// memory helps.
func (a ask) turn() bool { return a.roomMB > 0 && a.m.TriedAt != nil && a.m.NeededMb == nil }

// needs is how much more it has to get.
func (a ask) needs() int {
	if a.roomMB > 0 {
		return a.roomMB
	}
	return max(0, wantedMB(a.m)-a.hasMB())
}

// limits is when the limit of a container was changed, and what its steps needed lately. Only
// this process knows it: one that takes over lowers a limit earlier, which costs a change.
type limits struct {
	set    time.Time
	needed []need
	// words are what waitsFor or neverFits said last.
	words   string
	wordsMB int
	wordsAt time.Time
}

// need is what a container asked for until a step ended.
type need struct {
	mb    int
	until time.Time
}

// kept says that mb was needed until now: it stays for spareFor, as the next step of a pipeline
// comes within seconds.
func (s *Service) kept(id string, mb int) {
	now := s.now()
	s.mu.Lock()
	l := s.limits[id]
	l.needed = append(slices.DeleteFunc(l.needed, func(n need) bool { return n.mb <= mb || now.Sub(n.until) >= spareFor }), need{mb, now})
	s.putLimits(id, l)
	s.mu.Unlock()
	time.AfterFunc(spareFor+100*time.Millisecond, s.poke)
}

// lowerTo is the limit that a is to have now, never more than it has. Each change is a round
// trip to the node that a step waits for, so what a step needed just now is kept for the next
// one (kept), unless somebody waits: another service (others), or a request (waits) that may
// have it.
func (s *Service) lowerTo(a ask, waits []ask, others bool) int {
	has, wanted, now := a.c.MemoryMB, wantedMB(a.m), s.now()
	if has <= wanted {
		return has
	}
	s.mu.Lock()
	l := s.limits[a.m.ContainerID]
	s.mu.Unlock()
	mb := wanted
	for _, n := range l.needed {
		if !others && now.Sub(n.until) < spareFor {
			mb = max(mb, min(has, n.mb))
		}
	}
	for _, w := range waits {
		if a.v != nil && a.m.AskedMb > 0 && w.roomMB == 0 && before(a, w) < 0 {
			mb = min(mb, max(wanted, int(a.v.PeakMb)))
		} else {
			mb = wanted
		}
	}
	// Until the node has confirmed the last change nobody knows which limit is there
	// (nodescontrol.Container.LimitMB), and one more would make a step wait for that.
	if a.c.State == nodescontrol.StateRunning && !a.c.Confirmed() && now.Sub(l.set) < heardOf {
		return has
	}
	return mb
}

// othersWait says whether nodes-control refused memory on node to another service in the last
// minutes. It says so on its live stream, and only where the allotments decide.
func (s *Service) othersWait(ctx context.Context, node string) bool {
	waits := s.view.waits(node)
	if len(waits) == 0 {
		return false
	}
	own := ""
	if s.Subject != nil {
		var err error
		if own, err = s.Subject(ctx); err != nil {
			s.log().Warn("the name of this service at nodes-control is not known; what its containers do not need is given back", "error", err)
		}
	}
	return slices.ContainsFunc(waits, func(of string) bool { return of != own })
}

// putLimits is called with mu held.
func (s *Service) putLimits(id string, l limits) {
	if s.limits == nil {
		s.limits = map[string]limits{}
	}
	s.limits[id] = l
}

func (s *Service) forgetLimits(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.limits, id)
}

// wanting are the asks that wait for memory which is not free, or which nodes-control refused.
func wanting(asks []ask, free *int64) []ask {
	total, refused := 0, false
	var out []ask
	for _, a := range asks {
		if n := a.needs(); n > 0 {
			out = append(out, a)
			total += n
			refused = refused || a.m.Refused != ""
		}
		total += a.keeps()
	}
	if refused || free == nil || int64(total) > *free {
		return out
	}
	return nil
}

// hasMB is what it takes of its node: after a lower limit the larger one until that is in
// force, which may be never while the container runs. nodes-control never refuses it that.
func (a ask) hasMB() int {
	mb := a.c.MemoryMB
	if w := a.c.MemoryWaits; w != nil {
		mb = max(mb, w.CountedMB)
	}
	return mb
}

// keeps is how much room is kept for what it will ask for later.
func (a ask) keeps() int {
	if a.v == nil || a.m.AskedMb == 0 {
		return 0
	}
	return max(0, int(a.v.PeakMb)-max(wantedMB(a.m), a.hasMB()))
}

// before is the order in which memory is given.
func before(a, b ask) int {
	switch {
	case (a.v == nil) != (b.v == nil):
		if a.v == nil {
			return -1
		}
		return 1
	case a.v == nil:
		return cmp.Compare(a.m.ContainerID, b.m.ContainerID)
	}
	return cmp.Or(cmp.Compare(b.v.Priority, a.v.Priority), a.v.HeldAt.Compare(b.v.HeldAt), cmp.Compare(a.v.VolumeID, b.v.VolumeID))
}

// serve sets the limits on a node: first the lower ones that somebody waits for, which are
// never refused, then the higher ones in their order. One process at a time does it for a node; another one that
// comes meanwhile leaves it to the loop.
//
// room says that a container which waits for its place would find it now.
func (s *Service) serve(ctx context.Context, node string) (room bool, err error) {
	release, ok, err := pglock.For(s.DB).Try(ctx, "release-node-memory:"+node)
	if err != nil {
		return room, err
	}
	if !ok {
		s.poke()
		return room, nil
	}
	defer release()
	asks, err := s.asks(ctx, node)
	if err != nil {
		return room, err
	}
	slices.SortStableFunc(asks, before)
	needy := func(a ask) bool { return a.needs() > 0 }
	var free *int64
	unknown := error(nil)
	if slices.ContainsFunc(asks, needy) {
		free, unknown = s.free(ctx, node)
	}
	waits, others, lowered := wanting(asks, free), s.othersWait(ctx, node), false
	for i, a := range asks {
		if a.roomMB > 0 || a.needs() > 0 {
			continue
		}
		if a.c.MemoryMB < wantedMB(a.m) {
			// A lower limit waits, and the larger one that is there is enough. That one is
			// asked for: it is there at once, while of a third one nobody knows for a while
			// whether the second one comes before it. lowerTo gives back what is too much.
			err := s.set(ctx, &asks[i], a.hasMB())
			if err != nil {
				// It has less by now: it is asked for below, as what is new.
				asks[i].c.MemoryWaits = nil
				continue
			}
			if err := s.say(ctx, a.m, "", nil, true); err != nil {
				return room, err
			}
			// Said already, with the time.
			asks[i].m.Refused = ""
			continue
		}
		if mb := s.lowerTo(a, waits, others); mb < a.c.MemoryMB {
			lowered = true
			if err := s.set(ctx, &asks[i], mb); err != nil {
				s.log().Warn("the memory of a container could not be given back; it is tried again", "container", a.m.ContainerID, "error", err)
			}
		}
	}
	if slices.ContainsFunc(asks, needy) {
		if lowered || free == nil {
			free, unknown = s.free(ctx, node)
		}
		if unknown != nil {
			s.log().Warn("nodes-control did not say what a node has free; nobody gets more memory there until it does", "node", node, "error", unknown)
			return room, nil
		}
	}
	kept, spare := 0, int64(0)
	refused := false
	for i := range asks {
		a := &asks[i]
		need := a.needs()
		if a.roomMB > 0 {
			if a.turn() {
				// A container that runs may grow whoever's turn it is.
				room = room || s.mayAsk(a.m, need, nil)
				continue
			}
			room = room || free != nil && int64(need) <= *free-int64(kept)
			kept += need
			continue
		}
		if need == 0 {
			if err := s.say(ctx, a.m, "", nil, false); err != nil {
				return room, err
			}
			kept += a.keeps()
			if a.m.AskedMb > 0 {
				// It has this already, and keeps it for what it will ask for.
				spare += int64(max(0, a.c.MemoryMB-wantedMB(a.m)))
			}
			continue
		}
		switch {
		case free != nil && int64(need) > *free-int64(kept) && int64(need) <= *free+spare:
			if err := s.say(ctx, a.m, fmt.Sprintf("%s has %d MB free, and %d MB of them are kept for release requests before this one", a.name, *free+spare, int64(kept)+spare), a.m.NeededMb, false); err != nil {
				return room, err
			}
		case free == nil && refused:
			if err := s.say(ctx, a.m, "a release request before this one waits for memory on "+a.name, a.m.NeededMb, false); err != nil {
				return room, err
			}
		case !s.mayAsk(a.m, need, free):
		default:
			err := s.set(ctx, a, wantedMB(a.m))
			p, isRefusal := refusal(err)
			switch {
			case err == nil:
				if free != nil {
					*free -= int64(need)
				}
				if err := s.say(ctx, a.m, "", nil, true); err != nil {
					return room, err
				}
				kept += a.keeps()
				continue
			case isRefusal:
				if err := s.say(ctx, a.m, p.Message, p.FreeMemoryNeededMB, true); err != nil {
					return room, err
				}
			default:
				// It may have been taken: the next look at the container tells.
				s.log().Warn("nodes-control did not answer an ask for memory; it is asked again", "container", a.m.ContainerID, "error", err)
			}
		}
		// It waits: what it needs is kept from all behind it, and so is what it may need yet.
		refused = true
		kept += need + a.keeps()
	}
	return room, nil
}

// free is what node has free. Without the live stream it is asked for: what is kept for the
// requests before an ask depends on it, and two that each wait for the other would never end.
func (s *Service) free(ctx context.Context, node string) (*int64, error) {
	if free := s.view.free(node); free != nil {
		return free, nil
	}
	all, err := s.nodeResources(ctx, 0)
	if err != nil {
		return nil, err
	}
	for _, r := range all {
		if r.NodeID == node && r.ContainerMemory != nil {
			return new(r.ContainerMemory.FreeBytes >> 20), nil
		}
	}
	return nil, nil
}

// refusal is what nodes-control has against a call. A 503 is nothing against it, as while its
// database is away or it is deployed: the call is made again at the next look, and not only
// once askAgain is over.
func refusal(err error) (*nodescontrol.Problem, bool) {
	p, ok := nodescontrol.AsProblem(err)
	return p, ok && p.Status < 500
}

// mayAsk says whether nodes-control may be asked now for an ask that it refused before.
func (s *Service) mayAsk(m store.ReleaseNodeMemory, need int, free *int64) bool {
	if m.TriedAt == nil || m.Refused == "" || s.now().Sub(*m.TriedAt) >= askAgain {
		return true
	}
	return free != nil && m.NeededMb != nil && *free >= max(*m.NeededMb, int64(need))
}

// set asks nodes-control for the limit mb for a.
func (s *Service) set(ctx context.Context, a *ask, mb int) error {
	s.mu.Lock()
	l := s.limits[a.m.ContainerID]
	l.set = s.now()
	s.putLimits(a.m.ContainerID, l)
	s.mu.Unlock()
	c, err := s.API.SetMemory(ctx, a.m.ContainerID, mb)
	if err != nil {
		if !nodescontrol.Refused(err) {
			s.view.forget(a.m.ContainerID)
		}
		return err
	}
	s.view.answered(c, s.now())
	a.c.MemoryMB = mb
	return s.q().TookNodeMemory(ctx, store.TookNodeMemoryParams{Change: c.MemoryChange, SetMb: int32(mb), ContainerID: a.m.ContainerID})
}

// say writes down why an ask waits, when that is something new.
func (s *Service) say(ctx context.Context, m store.ReleaseNodeMemory, why string, needed *int64, tried bool) error {
	why = clip(why, 2000)
	if !tried && why == m.Refused {
		return nil
	}
	return s.q().SayNodeMemory(ctx, store.SayNodeMemoryParams{Refused: why, NeededMb: needed, Tried: tried, Now: s.now(), ContainerID: m.ContainerID})
}

// asks are the containers on node whose memory is set here: those that nodes-control has,
// and those that wait for their place there, none that is to end. One that cannot be read now is left out.
func (s *Service) asks(ctx context.Context, node string) ([]ask, error) {
	q := s.q()
	rows, err := q.ListNodeMemory(ctx, node)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	containers, err := q.ListNodeContainers(ctx)
	if err != nil {
		return nil, err
	}
	p := Preparer{}
	if s.Files != nil {
		if p, err = s.Files.Preparer(ctx, node); err != nil {
			return nil, err
		}
	}
	if err := q.DeleteStrayNodeMemory(ctx, store.DeleteStrayNodeMemoryParams{NodeID: node, Keep: []string{p.ContainerID}}); err != nil {
		return nil, err
	}
	var out []ask
	for _, m := range rows {
		a := ask{m: m, name: "the node"}
		generation := int64(0)
		if m.Preparer {
			if m.ContainerID != p.ContainerID {
				continue
			}
		} else {
			at := slices.IndexFunc(containers, func(c store.ListNodeContainersRow) bool { return c.ContainerID == m.ContainerID })
			if at < 0 || containers[at].EndingAt != nil {
				continue
			}
			a.v = &containers[at]
			if a.v.Generation == nil {
				if a.roomMB, a.name = s.roomMB(*a.v), a.v.NodeName; a.roomMB > 0 {
					out = append(out, a)
				}
				continue
			}
			generation, a.name = *a.v.Generation, a.v.NodeName
		}
		c, found, err := s.container(ctx, m.ContainerID, generation, m.Change)
		if err != nil {
			s.log().Info("the memory of a container could not be read from nodes-control", "container", m.ContainerID, "error", err)
			continue
		}
		if !found || !m.Preparer && c.Generation != generation || stateOf(c) == target.Ended {
			continue
		}
		a.c = c
		out = append(out, a)
	}
	return out, nil
}

// resize asks for mb of memory for a container of this home. preparer says what it is.
func (s *Service) resize(ctx context.Context, id, node, name string, preparer bool, mb int, requires []string) error {
	if mb > 0 {
		most, r, known := s.usable(ctx, node, resourcesFor)
		if known && mb > most {
			// This moves or fails a request, so not by figures from before a change.
			most, r, known = s.usable(ctx, node, 0)
		}
		if known && mb > most {
			never := &target.NeverFitsError{Detail: s.neverFits(id, mb, node, name), MostMB: max(1, min(most, r.besideOthers())), Node: name, Others: mb <= r.always()}
			if anywhere, all := s.largestMB(ctx, requires); all && mb > anywhere {
				never.Nowhere = true
				never.Detail = fmt.Sprintf("no node can give one step %d MB; the largest one has %d MB for it (%s)", mb, anywhere, never.Detail)
			}
			return never
		}
	}
	q := s.q()
	was, err := s.memory(ctx, id)
	if err != nil {
		return err
	}
	if int(was.AskedMb) > mb {
		s.kept(id, int(was.AskedMb))
	}
	if _, err := q.AskNodeMemory(ctx, store.AskNodeMemoryParams{ContainerID: id, NodeID: node, Preparer: preparer, AskedMb: int32(mb), Now: s.now()}); err != nil {
		return err
	}
	if !preparer {
		if err := q.RaiseNodePeak(ctx, store.RaiseNodePeakParams{Mb: int32(mb), ContainerID: id}); err != nil {
			return err
		}
	}
	_, err = s.serve(ctx, node)
	return err
}

// standing is what one node's containers of this service that are never given up have.
type standing struct {
	// mb is all of it, and builderMB what of that is the image builder's.
	mb, builderMB int
	// comingMB is what nodes-control does not count yet, as the builder is only wanted.
	comingMB int
}

// standing answers it for each node that has more than the preparer and the keeper; see of.
func (s *Service) standing(ctx context.Context) (standings, error) {
	rows, err := s.q().ListWantedImageBuilders(ctx)
	if err != nil {
		return nil, err
	}
	out := standings{}
	s.view.mu.Lock()
	defer s.view.mu.Unlock()
	for _, r := range rows {
		mb, has := int(r.MemoryMb), 0
		if r.Accepted {
			has = mb
			if seen, ok := s.view.containers[r.ContainerID]; ok && s.view.ready {
				// Its memory was changed since.
				has = seen.c.MemoryMB
			}
		}
		out[r.NodeID] = standing{mb: standingMB + mb, builderMB: mb, comingMB: max(0, mb-has)}
	}
	return out, nil
}

type standings map[string]standing

func (s standings) of(node string) standing {
	if st, ok := s[node]; ok {
		return st
	}
	return standing{mb: standingMB}
}

// usable is the most that one step can have on a node (most), by figures that are at
// most maxAge old.
func (s *Service) usable(ctx context.Context, node string, maxAge time.Duration) (mb int, r holding, known bool) {
	if _, err := s.nodeResources(ctx, maxAge); err != nil {
		// Unknown: it is asked for, and waits or not.
		return 0, holding{}, false
	}
	return s.most(node)
}

// memoryOf puts the memory of a container into what internal/checkout reads.
func (s *Service) memoryOf(out *target.Container, m store.ReleaseNodeMemory, c nodescontrol.Container) {
	asked := int(m.AskedMb)
	limit := c.LimitMB()
	if f := c.MemoryInForce; limit == 0 && f != nil && c.MemoryWaits != nil && (m.TriedAt == nil || s.now().Sub(*m.TriedAt) >= heardOf) {
		// The larger limit from before several changes is there (after a start of the node's agent
		// nobody knows from which), and stays while what is in use
		// does not fit in the newest one: nothing else comes, and there is no end to it.
		limit = min(f.MemoryMB, c.MemoryMB)
	}
	out.RequestedMB = asked
	out.GrantedMB = min(asked, limit)
	out.HeldMB = min(asked, c.MemoryMB)
	out.KeepsItself = true
	if out.HeldMB == asked && out.GrantedMB < asked && out.State == target.Running {
		out.Detail = "nodes-control gave it the memory, and its node has not set the limit yet"
	}
	if out.HeldMB < asked {
		out.Detail = m.Refused
		if !m.Preparer {
			out.RoomMB = asked
			if words := s.waitsFor(m.ContainerID, m.NodeID, asked); words != "" {
				out.Detail = strings.TrimPrefix(out.Detail+"; "+words, "; ")
			}
			most, _, known := s.most(m.NodeID)
			out.NeverFits = known && asked > most
		}
	}
}

// ahead is what has to stay free on r's node for those before it, and why r has to wait for
// one of them whatever is free, "" when it has not.
func (s *Service) ahead(ctx context.Context, r row, spec target.Spec) (kept int, why string, err error) {
	asks, err := s.asks(ctx, r.NodeID)
	if err != nil {
		return 0, "", err
	}
	v := store.ListNodeContainersRow(r)
	v.Priority = int32(spec.Priority)
	me := ask{v: &v}
	for _, a := range asks {
		if a.m.ContainerID == r.ContainerID || before(a, me) >= 0 {
			continue
		}
		if a.turn() {
			why = "a release request before this one waits for its turn on " + r.NodeName
			continue
		}
		// What a step may need later is not kept from it: it gives most of its memory back
		// as soon as it is there.
		kept += a.needs()
	}
	return kept, why, nil
}

// memory is the ask of a container; one that never asked asks for nothing.
func (s *Service) memory(ctx context.Context, id string) (store.ReleaseNodeMemory, error) {
	m, err := s.q().GetNodeMemory(ctx, id)
	if none(err) {
		return store.ReleaseNodeMemory{ContainerID: id}, nil
	}
	return m, err
}

// serveAll serves every node with an ask.
func (s *Service) serveAll(ctx context.Context) error {
	rows, err := s.q().ListAllNodeMemory(ctx)
	if err != nil {
		return err
	}
	var errs []error
	done := map[string]bool{}
	for _, m := range rows {
		if !done[m.NodeID] {
			done[m.NodeID] = true
			room, err := s.serve(ctx, m.NodeID)
			if room {
				// The pass of the steps asks for it.
				s.kick()
			}
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

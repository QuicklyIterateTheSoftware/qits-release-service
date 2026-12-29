package nodehome

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/pglock"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// Run looks after the second home until ctx ends: every ten seconds, and at once when
// something changed. While there is none it only looks whether there is one.
func (s *Service) Run(ctx context.Context) {
	s.init()
	tick := time.NewTicker(lookEvery)
	defer tick.Stop()
	var stop context.CancelFunc // while the live stream is read
	defer func() {
		if stop != nil {
			stop()
		}
	}()
	for {
		nodes, err := s.nodes(ctx)
		switch {
		case err != nil:
			if ctx.Err() == nil {
				s.log().Warn("the nodes with release containers could not be read; they are read again", "error", err)
			}
		case len(nodes) == 0:
			if stop != nil {
				stop()
				stop = nil
				watcher{s}.Lost(nil)
			}
		default:
			if stop == nil {
				stop = s.watch(ctx)
			}
			if err := s.Pass(ctx); err != nil && ctx.Err() == nil {
				s.log().Warn("the release containers at nodes-control could not all be looked after; they are looked at again", "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.wake:
			// What comes at once is looked at once.
			select {
			case <-ctx.Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
}

// watch reads the live stream until it is stopped.
func (s *Service) watch(ctx context.Context) context.CancelFunc {
	ctx, stop := context.WithCancel(ctx)
	go func() {
		if err := s.API.Watch(ctx, watcher{s}, s.log()); err != nil && ctx.Err() == nil {
			s.log().Warn("the live stream of nodes-control ended; the containers are read one by one", "error", err)
			watcher{s}.Lost(err)
		}
	}()
	return stop
}

// Pass is one look at everything.
func (s *Service) Pass(ctx context.Context) error {
	return errors.Join(s.look(ctx), s.serveAll(ctx), s.clean(ctx))
}

// look sees which nodes are there. A request whose node is away for awayFor is given up
// there, and goes elsewhere (internal/checkout, lostVolume): its volume is lost, its
// containers are ended, so that their steps' tokens go, and nodes-control ends them as soon
// as the node is back.
//
// Only what nodes-control says counts: while it does not answer, no node is away. A request
// stays while something of it may run there and this service would hear of it: its container
// talks to this process, or the node's preparer does and has a command of it, which would run
// a second time elsewhere. A preparer that talks and runs nothing of it only makes the wait
// longer, and only for a request with a container there: one without needs the node's agent
// for its next container.
func (s *Service) look(ctx context.Context) error {
	q := s.q()
	volumes, err := q.ListNodeVolumes(ctx)
	if err != nil {
		return err
	}
	volumes = slices.DeleteFunc(volumes, func(v store.ReleaseNodeVolume) bool { return v.LeftAt != nil || v.Lost })
	if len(volumes) == 0 {
		return nil
	}
	resources, err := s.nodeResources(ctx, 0)
	if err != nil {
		return err
	}
	there := map[string]bool{}
	for _, r := range resources {
		there[r.NodeID] = r.State == nodescontrol.StateCurrent
	}
	now := s.now()
	s.mu.Lock()
	if s.up == nil {
		s.up = map[string]time.Time{}
	}
	for id := range s.up {
		if !there[id] {
			delete(s.up, id)
		}
	}
	for id, ok := range there {
		if _, known := s.up[id]; ok && !known {
			s.up[id] = now
		}
	}
	s.mu.Unlock()

	containers, err := q.ListNodeContainers(ctx)
	if err != nil {
		return err
	}
	connected, has := map[int64]bool{}, map[int64]bool{}
	for _, c := range containers {
		has[c.VolumeID] = has[c.VolumeID] || c.EndingAt == nil && c.Generation != nil
		if c.EndingAt == nil && s.Connected != nil && s.Connected(c.ContainerID) {
			connected[c.VolumeID] = true
		}
	}
	talks, busy := map[string]bool{}, map[int64]bool{}
	if s.Files != nil && s.Connected != nil {
		preparers, err := s.Files.Preparers(ctx)
		if err != nil {
			return err
		}
		var ids []string
		for _, p := range preparers {
			if p.ContainerID != "" && s.Connected(p.ContainerID) {
				talks[p.NodeID] = true
				ids = append(ids, p.ContainerID)
			}
		}
		if len(ids) > 0 {
			with, err := q.ListVolumesWithACommand(ctx, store.ListVolumesWithACommandParams{Preparers: ids, LongestSeconds: int32(LongestCommand / time.Second)})
			if err != nil {
				return err
			}
			for _, id := range with {
				busy[id] = true
			}
		}
	}
	for _, v := range volumes {
		if key := fmt.Sprint("away ", v.ID); there[v.NodeID] {
			s.waited(key)
		} else {
			s.waiting(key, time.Time{}, "the node of a release request is away for nodes-control; the request goes elsewhere after a while, unless its step daemon talks or a command of it runs there",
				"request", v.WorkKey, "node", v.NodeName, "its daemon talks", connected[v.ID], "a command runs", busy[v.ID])
		}
		if there[v.NodeID] || connected[v.ID] || busy[v.ID] {
			if v.AwaySince != nil {
				if err := q.SeeNodeBack(ctx, v.ID); err != nil {
					return err
				}
			}
			continue
		}
		if err := q.SeeNodeAway(ctx, store.SeeNodeAwayParams{Stale: now.Add(-lookGap), Now: now, ID: v.ID}); err != nil {
			return err
		}
		patience := awayFor
		if talks[v.NodeID] && has[v.ID] {
			patience = awayWhileTalking
		}
		lost, err := q.LoseNodeVolume(ctx, store.LoseNodeVolumeParams{Now: now, ID: v.ID, Before: now.Add(-patience)})
		if err != nil {
			return err
		}
		if len(lost) > 0 {
			s.log().Warn("the node of a release request is away for too long; the request goes elsewhere", "work key", v.WorkKey, "node", v.NodeName)
			s.kick()
		}
	}
	return nil
}

// clean gives up what is to end, and forgets what is gone. A directory goes after the last
// container of its request, and the place after the directory.
func (s *Service) clean(ctx context.Context) error {
	release, ok, err := pglock.For(s.DB).Try(ctx, "release-node-clean")
	if err != nil || !ok {
		return err
	}
	defer release()
	q := s.q()
	if _, err := q.EndLeftNodeContainers(ctx, s.now()); err != nil {
		return err
	}
	containers, err := q.ListNodeContainers(ctx)
	if err != nil {
		return err
	}
	var errs []error
	left := map[int64]bool{}
	for _, c := range containers {
		gone := false
		if c.EndingAt != nil {
			if gone, err = s.giveUp(ctx, row(c)); err != nil {
				errs = append(errs, err)
			}
			if gone {
				s.waited("end " + c.ContainerID)
				s.forgetLimits(c.ContainerID)
			} else {
				s.waiting("end "+c.ContainerID, *c.EndingAt, "a given-up release container is still there; its node may be away, and its directory stays until it is gone",
					"request", c.WorkKey, "node", c.NodeName, "container", c.ContainerID, "given up because", c.EndingWhy)
			}
		}
		left[c.VolumeID] = left[c.VolumeID] || !gone
	}
	volumes, err := q.ListNodeVolumes(ctx)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, v := range volumes {
		if v.LeftAt == nil || left[v.ID] || s.Files == nil {
			continue
		}
		var not *NotReady
		if err := s.Files.Delete(ctx, v.NodeID, v.WorkKey); errors.As(err, &not) {
			s.waiting(fmt.Sprint("directory ", v.ID), *v.LeftAt, "the directory of a release request that left its node is not deleted yet",
				"request", v.WorkKey, "node", v.NodeName, "reason", not.Why)
			continue
		} else if err != nil {
			errs = append(errs, err)
			continue
		}
		if _, err := q.DeleteLeftNodeVolume(ctx, v.ID); err != nil {
			errs = append(errs, err)
			continue
		}
		s.kick()
	}
	return errors.Join(errs...)
}

// giveUp ends one container for good; gone once nodes-control does not know it any more.
func (s *Service) giveUp(ctx context.Context, c row) (gone bool, err error) {
	if c.RequestedAt != nil {
		found, err := s.API.GiveUp(ctx, c.ContainerID)
		if err != nil {
			return false, err
		}
		if found {
			// Its end takes a while, and a node that is away does it when it is back.
			return false, nil
		}
		if c.Generation == nil && s.now().Sub(*c.RequestedAt) < underWay {
			// The request may still arrive.
			return false, nil
		}
	}
	return true, s.q().DeleteNodeContainer(ctx, c.ContainerID)
}

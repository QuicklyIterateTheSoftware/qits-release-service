package nodehome

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// How much one step can have on a node (qits-5342). Beside what always runs there for the
// releases, others hold memory: the machine and what is not from nodes-control, which moves up
// and down, and the containers of other services, as workspaces. So nothing is decided by one
// reading: what a node could not give for a while, it is not waited for.
const (
	// machineFor is how long the machine has to leave too little, and othersFor other
	// services: a workspace may stay for days, and one that ends soon is worth the wait.
	machineFor = time.Minute
	othersFor  = 30 * time.Minute
	// readGap is the longest time between two readings that say something of the time between.
	readGap = time.Minute
	// sayAgain is how often the figures in the words of a step that waits are new.
	sayAgain = time.Minute
)

// holding is who holds the memory of a node at one moment, in MiB.
type holding struct {
	at   time.Time
	name string
	// usable is what all containers may have, and machine what is used by what is none.
	usable, machine int
	standing        standing
	// others are the containers of other services, and releases those of release requests.
	others, releases int
}

// always is the most that one step can have when nothing else runs there; besideMachine and
// besideOthers count more and more of what else is there. None counts release requests.
func (r holding) always() int        { return r.usable - r.standing.mb }
func (r holding) besideMachine() int { return r.always() - r.machine }
func (r holding) besideOthers() int  { return r.besideMachine() - r.others }

// observe writes down who holds the memory of the nodes, as resources says it.
func (s *Service) observe(ctx context.Context, resources []nodescontrol.Resources) error {
	standing, err := s.standing(ctx)
	if err != nil {
		return err
	}
	containers, err := s.q().ListNodeContainers(ctx)
	if err != nil {
		return err
	}
	memory, err := s.q().ListAllNodeMemory(ctx)
	if err != nil {
		return err
	}
	counted := func(id string, mb int) int {
		s.view.mu.Lock()
		defer s.view.mu.Unlock()
		if seen, ok := s.view.containers[id]; ok && s.view.ready {
			return ask{c: seen.c}.hasMB()
		}
		return mb
	}
	releases := map[string]int{}
	for _, c := range containers {
		if c.Generation != nil {
			at := slices.IndexFunc(memory, func(m store.ReleaseNodeMemory) bool { return m.ContainerID == c.ContainerID })
			mb := idleMB
			if at >= 0 {
				mb = max(mb, int(memory[at].SetMb))
			}
			releases[c.NodeID] += counted(c.ContainerID, mb)
		}
	}
	for _, m := range memory {
		if m.Preparer {
			// What it has for its commands comes and goes with them.
			releases[m.NodeID] += max(0, counted(m.ContainerID, int(m.SetMb))-preparerMB)
		}
	}
	own := ""
	if s.Subject != nil {
		// It is only for the words: without it this service is named too.
		own, _ = s.Subject(ctx)
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.own = cmp.Or(own, s.own)
	for _, r := range resources {
		if r.ContainerMemory == nil || r.ContainerMemory.UsableBytes <= 0 || r.State != nodescontrol.StateCurrent {
			continue
		}
		m, st := r.ContainerMemory, standing.of(r.NodeID)
		one := holding{at: now, name: r.Target, usable: int(m.UsableBytes >> 20), machine: int(m.OthersBytes >> 20), standing: st, releases: releases[r.NodeID]}
		one.others = max(0, int(m.LimitsBytes>>20)-one.releases-(st.mb-st.comingMB))
		all := slices.DeleteFunc(s.readings[r.NodeID], func(o holding) bool { return o.at.Equal(now) || now.Sub(o.at) > othersFor+2*readGap })
		if s.readings == nil {
			s.readings = map[string][]holding{}
		}
		s.readings[r.NodeID] = append(all, one)
	}
	return nil
}

// steady is the most that of was for the last while, and false when it was not seen that long.
func steady(all []holding, now time.Time, while time.Duration, of func(holding) int) (int, bool) {
	most, next := 0, now
	for _, r := range slices.Backward(all) {
		if next.Sub(r.at) > readGap {
			return 0, false
		}
		most, next = max(most, of(r)), r.at
		if now.Sub(r.at) >= while {
			return most, true
		}
	}
	return 0, false
}

// most is what a step is not to wait for more than on a node, by what was read of it, with the
// last reading. known is false without one.
func (s *Service) most(node string) (mb int, last holding, known bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := s.readings[node]
	if len(all) == 0 {
		return 0, holding{}, false
	}
	last = all[len(all)-1]
	mb = last.always()
	if most, ok := steady(all, s.now(), machineFor, holding.besideMachine); ok {
		mb = min(mb, most)
	}
	if most, ok := steady(all, s.now(), othersFor, holding.besideOthers); ok {
		mb = min(mb, most)
	}
	return mb, last, true
}

// holders says who has the memory of the node.
func (s *Service) holders(node string, r holding) string {
	out := []string{fmt.Sprintf("its machine and what is not from nodes-control use %d MB", r.machine)}
	if r.standing.builderMB > 0 {
		out = append(out, fmt.Sprintf("its image builder has %d MB", r.standing.builderMB))
	}
	out = append(out, fmt.Sprintf("what always runs there for releases %d MB", r.standing.mb-r.standing.builderMB))
	if r.others > 0 {
		who := "other services"
		s.mu.Lock()
		own := s.own
		s.mu.Unlock()
		if names := s.view.services(node, own); len(names) > 0 {
			who += " (" + strings.Join(names, ", ") + ")"
		}
		out = append(out, fmt.Sprintf("%s %d MB", who, r.others))
	}
	return fmt.Sprintf("of its %d MB %s", r.usable, strings.Join(out, ", "))
}

// waitsFor is what a step that waits for mb is told.
func (s *Service) waitsFor(id, node string, mb int) string {
	return s.same(id, node, mb, func(r holding) string {
		return fmt.Sprintf("%s has at most %d MB for one step, and it needs %d MB; %s; release requests hold %d MB there now",
			r.name, max(0, r.besideOthers()), mb, s.holders(node, r), r.releases)
	})
}

// neverFits is what a step is told that needs more than its node can give it.
func (s *Service) neverFits(id string, want int, node, name string) string {
	return s.same(id, node, -want, func(r holding) string {
		beside := ""
		if r.standing.builderMB > 0 {
			beside = fmt.Sprintf(" beside its image builder, which has %d MB", r.standing.builderMB)
		}
		return fmt.Sprintf("%s has at most %d MB for one step%s, and it needs %d MB; %s", name, max(0, r.besideOthers()), beside, want, s.holders(node, r))
	})
}

// same is what words say of a container, the same for a while: the figures move all the time,
// and each new word is written down and sent to every page. about is what they are about, the
// memory or, for neverFits, less than 0. It is "" when nothing is known of the node.
func (s *Service) same(id, node string, about int, words func(r holding) string) string {
	s.mu.Lock()
	l := s.limits[id]
	s.mu.Unlock()
	if l.words != "" && l.wordsMB == about && s.now().Sub(l.wordsAt) < sayAgain {
		return l.words
	}
	_, r, known := s.most(node)
	if !known {
		return ""
	}
	said := words(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	l = s.limits[id]
	l.words, l.wordsMB, l.wordsAt = said, about, s.now()
	s.putLimits(id, l)
	return said
}

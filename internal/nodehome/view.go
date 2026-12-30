package nodehome

import (
	"context"
	"slices"
	"sync"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
)

// viewFor is how long what the stream said of a container is used without a look at the
// container itself.
const viewFor = time.Minute

type seen struct {
	c  nodescontrol.Container
	at time.Time
}

// view is what the live stream of nodes-control said last (nodescontrol.Watcher). It saves
// reads and tells of changes at once; nothing depends on it, as what it does not have, or
// has from before the last change made here, is read.
type view struct {
	mu         sync.Mutex
	ready      bool
	containers map[string]seen
	nodes      map[string]nodescontrol.LiveNode
}

// watcher feeds the view of a Service.
type watcher struct{ s *Service }

func newer(a, b nodescontrol.Container) bool {
	return a.Generation > b.Generation || a.Generation == b.Generation && a.MemoryChange > b.MemoryChange
}

func (w watcher) Seen(c nodescontrol.Container) {
	v := &w.s.view
	v.mu.Lock()
	old, had := v.containers[c.ID]
	if had && newer(old.c, c) {
		// From before an answer that this process has already.
		v.mu.Unlock()
		return
	}
	if v.containers == nil {
		v.containers = map[string]seen{}
	}
	v.containers[c.ID] = seen{c, w.s.now()}
	ready := v.ready
	v.mu.Unlock()
	if ready && (!had || old.c.State != c.State || old.c.Generation != c.Generation || old.c.LimitMB() != c.LimitMB() || old.c.Confirmed() != c.Confirmed()) {
		w.s.poke()
		w.s.kick()
	}
}

func (w watcher) Gone(id string) {
	v := &w.s.view
	v.mu.Lock()
	_, had := v.containers[id]
	delete(v.containers, id)
	v.mu.Unlock()
	if had {
		w.s.poke()
		w.s.kick()
	}
}

func (w watcher) SeenNode(n nodescontrol.LiveNode) {
	v := &w.s.view
	v.mu.Lock()
	if v.nodes == nil {
		v.nodes = map[string]nodescontrol.LiveNode{}
	}
	old, waited := v.nodes[n.ID].FreeMemoryMB, waiting(v.nodes[n.ID])
	v.nodes[n.ID] = n
	v.mu.Unlock()
	if n.FreeMemoryMB != nil && (old == nil || *old < *n.FreeMemoryMB) || !slices.Equal(waited, waiting(n)) {
		w.s.poke()
	}
}

// waiting are the services that nodes-control refused memory on a node.
func waiting(n nodescontrol.LiveNode) (out []string) {
	for _, m := range n.Services {
		if m.Waits {
			out = append(out, m.Service)
		}
	}
	return out
}

// services are the services but own with containers on a node, as far as the stream says.
func (v *view) services(node, own string) (out []string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, m := range v.nodes[node].Services {
		if m.UsedMB > 0 && m.Service != own {
			out = append(out, m.Service)
		}
	}
	return out
}

// waits is waiting of a node; nothing while the stream is away.
func (v *view) waits(node string) []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return waiting(v.nodes[node])
}

func (w watcher) Ready(has func(id string) bool) {
	v := &w.s.view
	v.mu.Lock()
	for id := range v.containers {
		if !has(id) {
			delete(v.containers, id)
		}
	}
	v.ready = true
	v.mu.Unlock()
	w.s.poke()
	w.s.kick()
}

func (w watcher) Lost(error) {
	v := &w.s.view
	v.mu.Lock()
	v.ready, v.nodes = false, nil
	v.mu.Unlock()
}

// answered takes what a call answered. The state in it may be older than what the stream
// said meanwhile, so of a container that is known only the memory is taken.
func (v *view) answered(c nodescontrol.Container, at time.Time) {
	v.mu.Lock()
	defer v.mu.Unlock()
	old, had := v.containers[c.ID]
	switch {
	case had && !newer(c, old.c):
		return
	case had && old.c.Generation == c.Generation:
		old.c.MemoryMB, old.c.MemoryChange, old.c.MemoryInForce = c.MemoryMB, c.MemoryChange, c.MemoryInForce
		v.containers[c.ID] = old
		return
	}
	if v.containers == nil {
		v.containers = map[string]seen{}
	}
	v.containers[c.ID] = seen{c, at}
}

// forget has a container read anew: a call for it was not answered.
func (v *view) forget(id string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.containers, id)
}

// free is what a node has free for a container, whoever asks; nil when it is not known.
func (v *view) free(node string) *int64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	mb := v.nodes[node].FreeMemoryMB
	if !v.ready || mb == nil {
		return nil
	}
	return new(*mb)
}

// container is a container as it is now. generation and change are the last ones known
// here: what is older is not used.
func (s *Service) container(ctx context.Context, id string, generation, change int64) (nodescontrol.Container, bool, error) {
	v := &s.view
	v.mu.Lock()
	got, ok := v.containers[id]
	ok = ok && v.ready && s.now().Sub(got.at) < viewFor && got.c.Generation >= generation && got.c.MemoryChange >= change
	v.mu.Unlock()
	if ok {
		return got.c, true, nil
	}
	c, found, err := s.API.Container(ctx, id)
	if err != nil || !found {
		return c, found, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if old, had := v.containers[id]; !had || !newer(old.c, c) {
		if v.containers == nil {
			v.containers = map[string]seen{}
		}
		v.containers[id] = seen{c, s.now()}
	}
	return c, true, nil
}

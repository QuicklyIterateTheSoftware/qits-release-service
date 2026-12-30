// Package nodehometest is nodes-control and the files of the requests for tests, as the
// contract of nodes-control (its docs/contract.md, section 14) and nodehome.Files have them.
package nodehometest

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
)

// Service is the subject of the service under test.
const Service = "dev-qits-release"

// ErrLost is a call whose answer did not arrive.
var ErrLost = errors.New("the answer was lost")

// NodesControl is nodes-control: the same request again changes nothing, another one is a new
// generation, a given-up id never comes back, and memory is only given while it is free. A
// container that is given up is `ending` first, at least until the next call, and as long as its
// node is away. A lower limit is in force once what the container uses fits in it (Use); until
// then the larger one counts. The live stream breaks and comes back with everything (Break).
type NodesControl struct {
	mu         sync.Mutex
	nodes      map[string]*machine
	containers map[string]*container
	ended      map[string]bool
	calls      []string
	watchers   []nodescontrol.Watcher
	// broken: the stream is not there. told are the containers that it named.
	broken bool
	told   map[string]bool

	// Before and After are called around each call with its name and the container or ""
	// ("put", "get", "memory", "give up", "resources", "allotments", "nodes"): an error of
	// Before is the answer instead of the call, one of After loses the answer.
	Before, After func(call, id string) error
	// Hold keeps new containers pulling, and Slow keeps raised limits from coming into
	// force, until Settle.
	Hold, Slow bool
	// Linger keeps what is given up `ending` until Sweep, also on a node that is there.
	Linger bool
	// Allotment, when not 0, refuses what would be more for this service on a node, without
	// saying how much has to be free.
	Allotment int
	// Turn, when not "", is another service whose turn it is on every node: this one gets no
	// new container, whatever is free. TurnOn, when not "", is the only node where it is so.
	Turn, TurnOn string
	// Refused are the services that wait for memory on every node, as the live stream has them.
	Refused []string
	// Now is the clock.
	Now func() time.Time
}

type machine struct {
	id, name string
	usable   int
	others   int
	away     bool
	kvm      bool
	busy     float64
	waits    *nodescontrol.LoadWaiting
	// cpus is 0 while it is not known.
	cpus        int
	maintenance *nodescontrol.Maintenance
	health      *nodescontrol.Health
}

type container struct {
	nodescontrol.Container
	request string
	spec    nodescontrol.Request
	givenUp bool
	// usedMB is what the container uses that cannot be taken back, and inForceMB the limit
	// that its node has set, by change inForce.
	usedMB, inForceMB int
	inForce           int64
}

// waits says that a lower limit is not in force, as what is in use does not fit in it.
func (c *container) waits() bool {
	return c.inForceMB > c.MemoryMB && c.usedMB+min(32, c.MemoryMB/4) > c.MemoryMB
}

// countsMB is what the container takes of its node: the larger limit until the lower one is in force.
func (c *container) countsMB() int { return max(c.MemoryMB, c.inForceMB) }

// New is a nodes-control without nodes.
func New() *NodesControl {
	return &NodesControl{nodes: map[string]*machine{}, containers: map[string]*container{}, ended: map[string]bool{}, told: map[string]bool{}, Now: time.Now}
}

// Node adds a node, or changes how much its containers may have.
func (n *NodesControl) Node(id, name string, usableMB int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if m := n.nodes[id]; m != nil {
		m.usable = usableMB
		return
	}
	n.nodes[id] = &machine{id: id, name: name, usable: usableMB, busy: 10}
}

func (n *NodesControl) change(id string, f func(m *machine)) {
	n.mu.Lock()
	f(n.nodes[id])
	n.mu.Unlock()
	n.tell()
}

// Others sets what everything uses on a node that is no container of nodes-control.
func (n *NodesControl) Others(id string, mb int) { n.change(id, func(m *machine) { m.others = mb }) }

// Busy sets the busy share of a node's CPUs.
func (n *NodesControl) Busy(id string, percent float64) {
	n.change(id, func(m *machine) { m.busy = percent })
}

// Waits sets how long work on a node waits for a CPU and for the disk, in percent.
func (n *NodesControl) Waits(id string, cpu, disk float64) {
	n.change(id, func(m *machine) { m.waits = &nodescontrol.LoadWaiting{CPUPercent: &cpu, IOPercent: &disk} })
}

// CPUs says how many a node has; without it its load is of an unknown number of them.
func (n *NodesControl) CPUs(id string, cpus int) { n.change(id, func(m *machine) { m.cpus = cpus }) }

// KVM says that a node has /dev/kvm.
func (n *NodesControl) KVM(id string) { n.change(id, func(m *machine) { m.kvm = true }) }

// Maintain begins a maintenance of a node, or ends it (nil).
func (n *NodesControl) Maintain(id string, m *nodescontrol.Maintenance) {
	n.change(id, func(o *machine) { o.maintenance = m })
}

// Unwell lets the health check of a node fail with a reason, or pass ("").
func (n *NodesControl) Unwell(id, why string) {
	n.change(id, func(m *machine) {
		if m.health = nil; why != "" {
			m.health = &nodescontrol.Health{Reason: why}
		}
	})
}

// Away takes a node away, or brings it back: then what was given up meanwhile goes.
func (n *NodesControl) Away(id string, away bool) { n.change(id, func(m *machine) { m.away = away }) }

func (n *NodesControl) call(name, id string) error {
	if n.Before != nil {
		if err := n.Before(name, id); err != nil {
			return err
		}
	}
	n.mu.Lock()
	if !n.Linger {
		n.sweep()
	}
	n.calls = append(n.calls, name)
	return nil
}

func (n *NodesControl) done(name, id string) error {
	n.report()
	n.mu.Unlock()
	n.tell()
	if n.After != nil {
		return n.After(name, id)
	}
	return nil
}

// Count is how often a call was made.
func (n *NodesControl) Count(name string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := 0
	for _, call := range n.calls {
		if call == name {
			c++
		}
	}
	return c
}

// Calls is every call so far.
func (n *NodesControl) Calls() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.calls)
}

// held is what the containers on a node count. The caller holds mu.
func (n *NodesControl) held(node string) int {
	mb := 0
	for _, c := range n.containers {
		if c.Node.ID == node && c.State != nodescontrol.StateExited && c.State != nodescontrol.StateFailed && c.State != nodescontrol.StateGone {
			mb += c.countsMB()
		}
	}
	return mb
}

func (n *NodesControl) free(node string) int {
	return n.nodes[node].usable - n.nodes[node].others - n.held(node)
}

func (n *NodesControl) turn(m *machine) bool {
	return n.Turn != "" && (n.TurnOn == "" || n.TurnOn == m.id)
}

// room refuses mb for a container that has some of it, in the words of nodes-control
// 2026.1229.73343 (its internal/nodes: placement.go and allotment.go).
func (n *NodesControl) room(m *machine, mb, has int) error {
	refused := func(why string, needed *int64) error {
		return &nodescontrol.Problem{Status: 409, Code: nodescontrol.CodeNoSpace, Node: m.id, FreeMemoryNeededMB: needed,
			Message: fmt.Sprintf("no space available: %d MiB were asked for, and the most that a fitting node has free is %d MiB%s", mb, max(0, n.free(m.id)), why)}
	}
	switch {
	case n.turn(m) && has == 0:
		return refused(fmt.Sprintf(" for %s. Its allotment on the node %s is the reason: 45 %%, which is 18432 MiB, is used up, and it is the turn of %s, which waits for memory there",
			Service, m.name, n.Turn), nil)
	case mb-has > n.free(m.id):
		return refused("", new(int64(mb-has)))
	case n.Allotment > 0 && n.held(m.id)+mb-has > n.Allotment:
		return refused(fmt.Sprintf(" for %s. Its allotment on the node %s is the reason: 45 %%, which is %d MiB, and its other containers have %d MiB of it",
			Service, m.name, n.Allotment, n.held(m.id)-has), nil)
	}
	return nil
}

func (n *NodesControl) shown(c *container) nodescontrol.Container {
	out := c.Container
	if f := c.MemoryInForce; f != nil {
		out.MemoryInForce = new(*f)
	}
	if w := c.MemoryWaits; w != nil {
		out.MemoryWaits = new(*w)
	}
	if n.nodes[c.Node.ID].away {
		if out.State == nodescontrol.StateEnding {
			return out
		}
		out.State, out.LastState = nodescontrol.StateNodeAway, new(c.State)
	}
	return out
}

func problem(status int, code, message string) error {
	return &nodescontrol.Problem{Status: status, Code: code, Message: message}
}

// Put implements nodehome.API.
func (n *NodesControl) Put(_ context.Context, id string, r nodescontrol.Request) (out nodescontrol.Container, err error) {
	if err := n.call("put", id); err != nil {
		return out, err
	}
	out, err = n.put(id, r)
	if lost := n.done("put", id); lost != nil {
		return nodescontrol.Container{}, lost
	}
	return out, err
}

func (n *NodesControl) put(id string, r nodescontrol.Request) (none nodescontrol.Container, _ error) {
	m := n.nodes[r.Node]
	switch {
	case n.ended[id]:
		return none, problem(409, nodescontrol.CodeEnded, "it was given up")
	case m == nil:
		return none, problem(404, nodescontrol.CodeUnknownNode, "there is no such node")
	}
	for _, t := range r.Tmpfs {
		if t.SizeMB > r.MemoryMB {
			return none, problem(400, nodescontrol.CodeInvalidRequest, "a tmpfs is larger than the memory")
		}
	}
	r.RegistryLogin = nil
	raw, _ := json.Marshal(r)
	c := n.containers[id]
	if c != nil && c.request == string(raw) {
		return n.shown(c), nil
	}
	if c == nil {
		switch {
		case m.maintenance != nil:
			return none, problem(409, nodescontrol.CodeNoSpace, "no space available. The node "+m.name+" is in maintenance until 18:00Z")
		case m.away:
			return none, problem(409, nodescontrol.CodeNodeUnfit, "the node "+m.name+" cannot take it: it is away: its agent has not called for a minute")
		case m.health != nil:
			return none, problem(409, nodescontrol.CodeNodeUnfit, "the node "+m.name+" cannot take it: its health check fails: "+m.health.Reason)
		}
		if err := n.room(m, r.MemoryMB, 0); err != nil {
			return none, err
		}
		c = &container{}
		c.ID, c.Node = id, nodescontrol.NodeRef{ID: m.id, Target: m.name}
		n.containers[id] = c
	}
	c.request, c.spec = string(raw), r
	c.Generation++
	c.MemoryChange++
	c.MemoryMB, c.State, c.StateSince = r.MemoryMB, nodescontrol.StatePulling, n.Now()
	c.usedMB, c.inForceMB, c.inForce, c.MemoryInForce, c.MemoryWaits = 0, 0, 0, nil, nil
	if !n.Hold {
		n.run(c)
	}
	return n.shown(c), nil
}

func (n *NodesControl) run(c *container) {
	c.State, c.StateSince = nodescontrol.StateRunning, n.Now()
	n.apply(c)
}

// apply is the node: it sets the wanted limit, unless that is a lower one that does not fit yet.
func (n *NodesControl) apply(c *container) {
	if !c.waits() {
		c.inForceMB, c.inForce = c.MemoryMB, c.MemoryChange
	}
	c.said()
}

// said is what the node's agent reports of the limit.
func (c *container) said() {
	c.MemoryWaits, c.MemoryInForce = nil, nil
	if c.inForce != 0 {
		c.MemoryInForce = &nodescontrol.MemoryInForce{MemoryMB: c.inForceMB}
		if c.inForce > 0 {
			c.MemoryInForce.Change = new(c.inForce)
		}
	}
	if c.waits() {
		c.MemoryWaits = &nodescontrol.MemoryWaits{CountedMB: c.inForceMB, Reason: fmt.Sprintf(
			"its memory limit goes down to %d MiB once that kills nothing: %d MiB are in use that cannot be taken back, and 32 MiB more have to stay free", c.MemoryMB, c.usedMB)}
	}
}

// report is what the agents say a moment after a call. The caller holds mu.
func (n *NodesControl) report() {
	for _, c := range n.containers {
		if c.State == nodescontrol.StateRunning && c.waits() && !n.nodes[c.Node.ID].away {
			c.said()
		}
	}
}

// RestartAgent is a new process of a node's agent: it sets every limit again, but for those
// that wait. Of these it does not know which change they are from.
func (n *NodesControl) RestartAgent(node string) {
	n.mu.Lock()
	for _, c := range n.containers {
		if c.Node.ID == node && c.State == nodescontrol.StateRunning {
			if c.waits() {
				c.inForce = -1
			}
			n.apply(c)
		}
	}
	n.mu.Unlock()
	n.tell()
}

// Use sets how much a container uses that cannot be taken back.
func (n *NodesControl) Use(id string, mb int) {
	n.mu.Lock()
	c := n.containers[id]
	waited := c.waits()
	c.usedMB = mb
	if waited && !c.waits() {
		n.apply(c)
	}
	n.mu.Unlock()
	n.tell()
}

// Settle starts what is held, and puts every limit in force.
func (n *NodesControl) Settle() {
	n.mu.Lock()
	for _, c := range n.containers {
		if c.State == nodescontrol.StatePulling || c.State == nodescontrol.StateRunning {
			since := c.StateSince
			n.run(c)
			if !since.IsZero() {
				c.StateSince = since
			}
		}
	}
	n.mu.Unlock()
	n.tell()
}

// Container implements nodehome.API.
func (n *NodesControl) Container(_ context.Context, id string) (out nodescontrol.Container, found bool, err error) {
	if err := n.call("get", id); err != nil {
		return out, false, err
	}
	c := n.containers[id]
	if c != nil {
		out, found = n.shown(c), true
	}
	return out, found, n.done("get", id)
}

// SetMemory implements nodehome.API.
func (n *NodesControl) SetMemory(_ context.Context, id string, mb int) (out nodescontrol.Container, err error) {
	if err := n.call("memory", id); err != nil {
		return out, err
	}
	out, err = n.setMemory(id, mb)
	if lost := n.done("memory", id); lost != nil {
		return nodescontrol.Container{}, lost
	}
	return out, err
}

func (n *NodesControl) setMemory(id string, mb int) (none nodescontrol.Container, _ error) {
	c := n.containers[id]
	switch {
	case c == nil:
		return none, problem(404, nodescontrol.CodeUnknownContainer, "there is none")
	case c.givenUp:
		return none, problem(409, nodescontrol.CodeEnded, "it was given up")
	case mb == c.MemoryMB:
		return n.shown(c), nil
	}
	if mb > c.MemoryMB {
		if n.nodes[c.Node.ID].away {
			return none, problem(409, nodescontrol.CodeNodeUnfit, "the node is away")
		}
		// What it still has is never refused.
		if has := c.countsMB(); mb > has {
			if err := n.room(n.nodes[c.Node.ID], mb, has); err != nil {
				return none, err
			}
		}
	}
	raised, late := mb > c.MemoryMB, c.inForce != c.MemoryChange
	c.MemoryMB = mb
	c.MemoryChange++
	if c.State == nodescontrol.StateRunning && !(raised && n.Slow) && !n.nodes[c.Node.ID].away {
		if n.apply(c); c.waits() {
			// Why comes a moment later, and which limit is there is not known while two
			// changes are on their way.
			if c.MemoryWaits = nil; late {
				c.MemoryInForce = nil
			}
		}
	}
	return n.shown(c), nil
}

// GiveUp implements nodehome.API.
func (n *NodesControl) GiveUp(_ context.Context, id string) (found bool, err error) {
	if err := n.call("give up", id); err != nil {
		return false, err
	}
	if c := n.containers[id]; c != nil {
		found, c.givenUp, c.State = true, true, nodescontrol.StateEnding
		n.ended[id] = true
	}
	if lost := n.done("give up", id); lost != nil {
		return false, lost
	}
	return found, nil
}

func (n *NodesControl) sweep() {
	maps.DeleteFunc(n.containers, func(_ string, c *container) bool { return c.givenUp && !n.nodes[c.Node.ID].away })
}

// Sweep lets the given-up containers go whose node is there.
func (n *NodesControl) Sweep() {
	n.mu.Lock()
	n.sweep()
	n.mu.Unlock()
	n.tell()
}

func (n *NodesControl) sorted() []*machine {
	return slices.SortedFunc(maps.Values(n.nodes), func(a, b *machine) int { return cmp.Compare(a.id, b.id) })
}

// Nodes implements nodehome.API.
func (n *NodesControl) Nodes(context.Context) (out []nodescontrol.Node, err error) {
	if err := n.call("nodes", ""); err != nil {
		return nil, err
	}
	for _, m := range n.sorted() {
		v := nodescontrol.Node{ID: m.id, Target: m.name, JoinedAt: new(n.Now()), Maintenance: m.maintenance, Health: m.health}
		v.Capabilities.KVM = m.kvm
		out = append(out, v)
	}
	return out, n.done("nodes", "")
}

// Resources implements nodehome.API.
func (n *NodesControl) Resources(context.Context) (out []nodescontrol.Resources, err error) {
	if err := n.call("resources", ""); err != nil {
		return nil, err
	}
	for _, m := range n.sorted() {
		r := nodescontrol.Resources{NodeID: m.id, Target: m.name, State: nodescontrol.StateCurrent,
			// An agent sends its figures every 15 seconds.
			AgeSeconds: new(n.Now().Unix() % 15),
			ContainerMemory: &nodescontrol.ContainerMemory{FreeBytes: int64(max(0, n.free(m.id))) << 20, UsableBytes: int64(m.usable) << 20,
				LimitsBytes: int64(n.held(m.id)) << 20, OthersBytes: int64(m.others) << 20},
			Load: &nodescontrol.Load{Seconds: new(30), Busy: &nodescontrol.LoadBusy{Percent: m.busy}, Waiting: m.waits}}
		if m.cpus > 0 {
			r.Load.Busy.CPUs = &m.cpus
		}
		if m.away {
			r.State = "out-of-date"
		}
		out = append(out, r)
	}
	return out, n.done("resources", "")
}

// Allotments implements nodehome.API.
func (n *NodesControl) Allotments(_ context.Context, service string) (out []nodescontrol.ServiceMemory, err error) {
	if err := n.call("allotments", ""); err != nil {
		return nil, err
	}
	for _, m := range n.sorted() {
		s := nodescontrol.ServiceMemory{Service: service, NewJobMB: n.newJob(m)}
		s.Node.ID, s.Node.Target = m.id, m.name
		out = append(out, s)
	}
	return out, n.done("allotments", "")
}

func (n *NodesControl) newJob(m *machine) *int64 {
	if m.away || m.maintenance != nil {
		return nil
	}
	mb := n.free(m.id)
	if n.Allotment > 0 {
		mb = min(mb, n.Allotment-n.held(m.id))
	}
	if n.turn(m) {
		mb = 0
	}
	return new(int64(max(0, mb)))
}

// Watch implements nodehome.API: the whole state, and then every change.
func (n *NodesControl) Watch(ctx context.Context, w nodescontrol.Watcher, _ *slog.Logger) error {
	n.mu.Lock()
	n.watchers = append(n.watchers, w)
	n.mu.Unlock()
	n.tell()
	n.ready(w)
	<-ctx.Done()
	n.mu.Lock()
	n.watchers = slices.DeleteFunc(n.watchers, func(o nodescontrol.Watcher) bool { return o == w })
	n.mu.Unlock()
	return nil
}

func (n *NodesControl) ready(w nodescontrol.Watcher) {
	w.Ready(func(id string) bool {
		n.mu.Lock()
		defer n.mu.Unlock()
		return n.containers[id] != nil
	})
}

// Break ends the live stream, as with each token: nothing is told until Mend, which tells
// everything as it is then, and that it is all. What went meanwhile is just missing in it.
func (n *NodesControl) Break() {
	n.mu.Lock()
	n.broken = true
	watchers := slices.Clone(n.watchers)
	n.mu.Unlock()
	for _, w := range watchers {
		w.Lost(errors.New("EOF"))
	}
}

func (n *NodesControl) Mend() {
	n.mu.Lock()
	n.broken = false
	n.told = map[string]bool{}
	watchers := slices.Clone(n.watchers)
	n.mu.Unlock()
	n.tell()
	for _, w := range watchers {
		n.ready(w)
	}
}

// tell shows every watcher everything.
func (n *NodesControl) tell() {
	n.mu.Lock()
	if n.broken {
		n.mu.Unlock()
		return
	}
	watchers := slices.Clone(n.watchers)
	var gone []string
	for id := range n.told {
		if n.containers[id] == nil {
			gone = append(gone, id)
			delete(n.told, id)
		}
	}
	var cs []nodescontrol.Container
	for _, c := range n.containers {
		cs = append(cs, n.shown(c))
		n.told[c.ID] = true
	}
	var ms []nodescontrol.LiveNode
	for _, m := range n.sorted() {
		l := nodescontrol.LiveNode{ID: m.id, Target: m.name, Maintenance: m.maintenance}
		if !m.away && m.maintenance == nil && m.health == nil {
			l.FreeMemoryMB = new(int64(max(0, n.free(m.id))))
		}
		for _, of := range n.Refused {
			l.Services = append(l.Services, nodescontrol.ServiceMemory{Service: of, Applies: true, Waits: true})
		}
		ms = append(ms, l)
	}
	n.mu.Unlock()
	for _, w := range watchers {
		for _, id := range gone {
			w.Gone(id)
		}
		for _, c := range cs {
			w.Seen(c)
		}
		for _, m := range ms {
			w.SeenNode(m)
		}
	}
}

// Refuse says on the live stream which services wait for memory.
func (n *NodesControl) Refuse(services ...string) {
	n.mu.Lock()
	n.Refused = services
	n.mu.Unlock()
	n.tell()
}

// Set changes a container behind the service's back.
func (n *NodesControl) Set(id string, f func(c *nodescontrol.Container)) {
	n.mu.Lock()
	f(&n.containers[id].Container)
	n.mu.Unlock()
	n.tell()
}

// Lose forgets a container.
func (n *NodesControl) Lose(id string) {
	n.mu.Lock()
	delete(n.containers, id)
	n.mu.Unlock()
	n.tell()
}

// Live is the ids of the containers that were not given up, and Request what one was asked for as.
func (n *NodesControl) Live() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []string
	for id, c := range n.containers {
		if !c.givenUp {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// Known is whether nodes-control has the container still, given up or not.
func (n *NodesControl) Known(id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.containers[id] != nil
}

// Request is what a container was asked for as.
func (n *NodesControl) Request(id string) nodescontrol.Request {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.containers[id].spec
}

// MemoryMB is a container's wanted limit, and Generation its generation.
func (n *NodesControl) MemoryMB(id string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.containers[id].MemoryMB
}

func (n *NodesControl) Generation(id string) int64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.containers[id].Generation
}

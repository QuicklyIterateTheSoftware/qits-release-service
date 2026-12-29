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
// generation, a given-up id never comes back, and memory is only given while it is free.
type NodesControl struct {
	mu         sync.Mutex
	nodes      map[string]*machine
	containers map[string]*container
	ended      map[string]bool
	calls      []string
	watchers   []nodescontrol.Watcher

	// Before and After are called around each call with its name and the container or ""
	// ("put", "get", "memory", "give up", "resources", "allotments", "nodes"): an error of
	// Before is the answer instead of the call, one of After loses the answer.
	Before, After func(call, id string) error
	// Hold keeps new containers pulling, and Slow keeps raised limits from coming into
	// force, until Settle.
	Hold, Slow bool
	// Allotment, when not 0, refuses what would be more for this service on a node, without
	// saying how much has to be free.
	Allotment int
	// Turn, when not "", is another service whose turn it is on every node: this one gets no
	// new container, whatever is free. TurnOn, when not "", is the only node where it is so.
	Turn, TurnOn string
	// Now is the clock.
	Now func() time.Time
}

type machine struct {
	id, name    string
	usable      int
	away        bool
	kvm         bool
	busy        float64
	maintenance *nodescontrol.Maintenance
}

type container struct {
	nodescontrol.Container
	request string
	spec    nodescontrol.Request
	givenUp bool
}

// New is a nodes-control without nodes.
func New() *NodesControl {
	return &NodesControl{nodes: map[string]*machine{}, containers: map[string]*container{}, ended: map[string]bool{}, Now: time.Now}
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

// Busy sets the busy share of a node's CPUs, and KVM says that it has /dev/kvm.
func (n *NodesControl) Busy(id string, percent float64) {
	n.change(id, func(m *machine) { m.busy = percent })
}
func (n *NodesControl) KVM(id string) { n.change(id, func(m *machine) { m.kvm = true }) }

// Maintain begins a maintenance of a node, or ends it (nil).
func (n *NodesControl) Maintain(id string, m *nodescontrol.Maintenance) {
	n.change(id, func(o *machine) { o.maintenance = m })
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
	n.calls = append(n.calls, name)
	return nil
}

func (n *NodesControl) done(name, id string) error {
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
			mb += c.MemoryMB
		}
	}
	return mb
}

func (n *NodesControl) free(node string) int { return n.nodes[node].usable - n.held(node) }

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
	if !n.Hold {
		n.run(c)
	}
	return n.shown(c), nil
}

func (n *NodesControl) run(c *container) {
	c.State, c.StateSince = nodescontrol.StateRunning, n.Now()
	c.MemoryInForce = &nodescontrol.MemoryInForce{MemoryMB: c.MemoryMB, Change: new(c.MemoryChange)}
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
		if err := n.room(n.nodes[c.Node.ID], mb, c.MemoryMB); err != nil {
			return none, err
		}
	}
	raised := mb > c.MemoryMB
	c.MemoryMB = mb
	c.MemoryChange++
	if c.State == nodescontrol.StateRunning && !(raised && n.Slow) && !n.nodes[c.Node.ID].away {
		c.MemoryInForce = &nodescontrol.MemoryInForce{MemoryMB: mb, Change: new(c.MemoryChange)}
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
	n.Sweep()
	return found, nil
}

// Sweep lets the given-up containers go whose node is there.
func (n *NodesControl) Sweep() {
	n.mu.Lock()
	maps.DeleteFunc(n.containers, func(_ string, c *container) bool { return c.givenUp && !n.nodes[c.Node.ID].away })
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
		v := nodescontrol.Node{ID: m.id, Target: m.name, JoinedAt: new(n.Now()), Maintenance: m.maintenance}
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
			AgeSeconds:      new(n.Now().Unix() % 15),
			ContainerMemory: &nodescontrol.ContainerMemory{FreeBytes: int64(max(0, n.free(m.id))) << 20, UsableBytes: int64(m.usable) << 20},
			Load:            &nodescontrol.Load{Seconds: new(30), Busy: &nodescontrol.LoadBusy{Percent: m.busy}}}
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
	w.Ready(func(id string) bool {
		n.mu.Lock()
		defer n.mu.Unlock()
		return n.containers[id] != nil
	})
	<-ctx.Done()
	return nil
}

// tell shows every watcher everything.
func (n *NodesControl) tell() {
	n.mu.Lock()
	watchers := slices.Clone(n.watchers)
	var cs []nodescontrol.Container
	for _, c := range n.containers {
		cs = append(cs, n.shown(c))
	}
	var ms []nodescontrol.LiveNode
	for _, m := range n.sorted() {
		l := nodescontrol.LiveNode{ID: m.id, Target: m.name, Maintenance: m.maintenance}
		if !m.away && m.maintenance == nil {
			l.FreeMemoryMB = new(int64(max(0, n.free(m.id))))
		}
		ms = append(ms, l)
	}
	n.mu.Unlock()
	for _, w := range watchers {
		for _, c := range cs {
			w.Seen(c)
		}
		for _, m := range ms {
			w.SeenNode(m)
		}
	}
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

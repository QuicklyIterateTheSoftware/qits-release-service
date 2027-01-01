// Package nodehome is where the containers of the release requests are: on the nodes of the
// list (release_node), as containers of nodes-control (qits-5342).
//
// It gives internal/checkout the places of the requests (Places) and their containers, as a
// target.Containers (Containers). A request keeps its place until it leaves the node, whatever
// the list says meanwhile. While no node is listed no request gets a place: they wait.
//
// At nodes-control nobody queues: it takes a container or a limit, or refuses it. So the
// queue is here (memory.go), and so are the choice of the node (place.go) and what happens
// when a node is away (loop.go).
//
// Everything that is asked for is written down first, and every pass looks at the rows
// anew. So a process may end at any point, and two may run at once, as during a deploy.
package nodehome

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/room"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

const (
	// idleMB is the limit of a request's container in which nothing runs, and
	// preparerMB that of a preparer.
	idleMB     = 128
	preparerMB = 512
	// KeeperMB is the memory limit of a node's keeper of the release directories.
	KeeperMB = 512
	// standingMB is what the standing containers of a node take of it at least, the
	// preparer and the one that keeps the directories: no step ever has that, nor what the
	// node's image builder has (standing).
	standingMB = preparerMB + KeeperMB
	// askAgain is when a refused ask is repeated although nothing says that it helps:
	// its turn at nodes-control is kept for 3 minutes.
	askAgain = 2 * time.Minute
	// awayFor is how long a node may be away before its requests go elsewhere.
	awayFor = 5 * time.Minute
	// awayWhileTalking is the same for a request with a container there, while the preparer
	// of the node still talks to this service: only the node's agent may be broken.
	awayWhileTalking = 30 * time.Minute
	// lookEvery is how often the loop looks, and lookGap the longest time between two
	// looks that still count as one time.
	lookEvery = 10 * time.Second
	lookGap   = 2 * time.Minute
	// settled is how long a container has to run for the failures before it not to count.
	settled = time.Minute
	// tooOften is how many containers of a request in a row may fail before a step does.
	tooOften = 3
	// underWay is how long a request whose answer was lost may still arrive.
	underWay = time.Minute
	// unfitFor is how long a node may be unfit for a container before the step fails.
	unfitFor = 5 * time.Minute
	// heardOf is how long a node may take to hear of a changed limit: from then on what its
	// agent says is about that one.
	heardOf = 20 * time.Second
	// spareFor is how long a container keeps what its last step needed while nobody is known
	// to wait for it: its next step needs no change then. It is short, as nodes-control does
	// not always say that another service waits, and none is to be refused for it.
	spareFor = 10 * time.Second
	// roomFor is how long a container that waits for room keeps its turn after it was asked
	// for last, as at nodes-control: longer than askAgain.
	roomFor = 3 * time.Minute
	// resourcesFor is how long the size of the nodes, and whether they are there, is kept.
	resourcesFor = 10 * time.Second
)

// LongestCommand is how long a command counts whose end nobody heard of: one that is past
// its limit is ended by nobody (qits-5444).
const LongestCommand = (dsl.MaxTimeoutSeconds + 5*60) * time.Second

// API is nodes-control (nodescontrol.Client).
type API interface {
	Put(ctx context.Context, id string, r nodescontrol.Request) (nodescontrol.Container, error)
	Container(ctx context.Context, id string) (c nodescontrol.Container, found bool, err error)
	SetMemory(ctx context.Context, id string, mb int) (nodescontrol.Container, error)
	GiveUp(ctx context.Context, id string) (found bool, err error)
	Nodes(ctx context.Context) ([]nodescontrol.Node, error)
	Resources(ctx context.Context) ([]nodescontrol.Resources, error)
	Allotments(ctx context.Context, service string) ([]nodescontrol.ServiceMemory, error)
	Watch(ctx context.Context, w nodescontrol.Watcher, log *slog.Logger) error
}

// Service is the home of the requests.
type Service struct {
	DB  *db.Pool
	API API
	// Files makes what is in a request's container and around it (internal/releasefiles).
	// Without it no node can be listed.
	Files Files
	// Login is for the pull of a container's image; nil when it needs none.
	Login func(ctx context.Context, containerID string) (*nodescontrol.RegistryLogin, error)
	// DropLogin deletes the token of a login that nodes-control did not take; nil: it ends
	// by itself.
	DropLogin func(ctx context.Context, tokenID string)
	// Subject is this service as nodes-control knows it, the subject of its token.
	Subject func(ctx context.Context) (string, error)
	// TypicalMB is the memory that a typical request needs.
	TypicalMB func(ctx context.Context) (int, error)
	// Connected says whether a container's step daemon is connected to this process.
	Connected func(containerID string) bool
	// Kick wakes the pass of the steps.
	Kick   func()
	Logger *slog.Logger
	Now    func() time.Time

	view view
	once sync.Once
	wake chan struct{}
	mu   sync.Mutex
	// up is since when each node is seen without a break.
	up map[string]time.Time
	// resources is what nodes-control said of the nodes last, at resourcesAt.
	resources   []nodescontrol.Resources
	resourcesAt time.Time
	// waits are the waits that are not over (waits.go).
	waits map[string]told
	// limits is what this process knows of the limits that it sets (memory.go).
	limits map[string]limits
	// readings is who held the memory of each node lately, the newest last (most.go).
	readings map[string][]holding
	// names are what nodes-control called its nodes last.
	names map[string]string
	// own is what Subject said last.
	own string
}

// nodeResources is what nodes-control says of its nodes, at most maxAge old.
func (s *Service) nodeResources(ctx context.Context, maxAge time.Duration) ([]nodescontrol.Resources, error) {
	s.mu.Lock()
	rows, at := s.resources, s.resourcesAt
	s.mu.Unlock()
	now := s.now()
	if age := now.Sub(at); !at.IsZero() && age >= 0 && age < maxAge {
		return rows, nil
	}
	rows, err := s.API.Resources(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.resources, s.resourcesAt = rows, now
	s.mu.Unlock()
	// Only now: beside older figures, what changed since would seem to be another's.
	return rows, s.observe(ctx, rows)
}

func (s *Service) init() { s.once.Do(func() { s.wake = make(chan struct{}, 1) }) }

func (s *Service) poke() {
	s.init()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) kick() {
	if s.Kick != nil {
		s.Kick()
	}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) log() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

func (s *Service) q() *store.Queries { return store.Open(s.DB) }

func (s *Service) tx(ctx context.Context, f func(q *store.Queries) error) error {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := f(store.Open(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// List is the nodes where a new request gets its containers from nodes-control.
func (s *Service) List(ctx context.Context) ([]store.ReleaseNode, error) {
	return s.q().ListReleaseNodes(ctx)
}

// BadListError is a list of nodes that is not taken, and why.
type BadListError struct{ Why string }

func (e *BadListError) Error() string { return e.Why }

// ErrNoNodes says that nodes-control did not say which nodes it has.
var ErrNoNodes = errors.New("the nodes could not be read from nodes-control")

// SetList replaces the list. What runs on a node that leaves it, or comes on it, ends
// where it is.
func (s *Service) SetList(ctx context.Context, names []string, by string) ([]store.ReleaseNode, error) {
	var nodes []nodescontrol.Node
	if len(names) > 0 {
		if s.Files == nil {
			return nil, &BadListError{"This version of qits-release cannot run a request in a container of nodes-control yet; no node can be listed."}
		}
		var err error
		if nodes, err = s.API.Nodes(ctx); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrNoNodes, err)
		}
	}
	ids := make([]string, 0, len(names))
	for _, name := range names {
		at := slices.IndexFunc(nodes, func(n nodescontrol.Node) bool { return n.Target == name })
		switch {
		case at < 0:
			return nil, &BadListError{fmt.Sprintf("nodes-control has no node %q.", name)}
		case nodes[at].JoinedAt == nil:
			return nil, &BadListError{fmt.Sprintf("The node %q has not joined nodes-control.", name)}
		case slices.Contains(ids, nodes[at].ID):
			return nil, &BadListError{fmt.Sprintf("The node %q is named twice.", name)}
		}
		ids = append(ids, nodes[at].ID)
	}
	err := s.tx(ctx, func(q *store.Queries) error {
		if err := q.LockReleaseNodes(ctx); err != nil {
			return err
		}
		if err := q.DeleteReleaseNodes(ctx, ids); err != nil {
			return err
		}
		for i, id := range ids {
			if err := q.PutReleaseNode(ctx, store.PutReleaseNodeParams{NodeID: id, NodeName: names[i], Position: int32(i), AddedAt: s.now(), AddedBy: by}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.log().Info("the nodes for new release requests were set", "nodes", names, "by", by)
	s.poke()
	s.kick()
	return s.List(ctx)
}

// Listed are the nodes that take new requests.
func (s *Service) Listed(ctx context.Context) ([]Node, error) {
	rows, err := s.List(ctx)
	out := make([]Node, 0, len(rows))
	for _, r := range rows {
		out = append(out, Node{r.NodeID, r.NodeName})
	}
	return out, err
}

// Kept are the nodes that still have a request.
func (s *Service) Kept(ctx context.Context) ([]Node, error) {
	rows, err := s.q().ListNodeVolumes(ctx)
	var out []Node
	for _, r := range rows {
		if !slices.ContainsFunc(out, func(n Node) bool { return n.ID == r.NodeID }) {
			out = append(out, Node{r.NodeID, r.NodeName})
		}
	}
	return out, err
}

// Uses says that the node has a preparer: it is listed, or still has a request.
func (s *Service) Uses(ctx context.Context, nodeID string) (bool, error) {
	nodes, err := s.nodes(ctx)
	return slices.ContainsFunc(nodes, func(n Node) bool { return n.ID == nodeID }), err
}

// nodes are the listed nodes and the kept ones.
func (s *Service) nodes(ctx context.Context) ([]Node, error) {
	out, err := s.Listed(ctx)
	if err != nil {
		return nil, err
	}
	kept, err := s.Kept(ctx)
	for _, n := range kept {
		if !slices.ContainsFunc(out, func(o Node) bool { return o.ID == n.ID }) {
			out = append(out, n)
		}
	}
	return out, err
}

// nameFor is how long the names of the nodes are kept.
const nameFor = time.Minute

// Nodes are the listed nodes and those that still have a request (queue.Nodes).
func (s *Service) Nodes(ctx context.Context) ([]system.Node, error) {
	nodes, err := s.nodes(ctx)
	out := make([]system.Node, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, system.Node(n))
	}
	return out, err
}

// TargetNames are the names of the nodes by id: nodes-control's, or the ones that it said
// last, with the listed nodes and those that have a request.
func (s *Service) TargetNames(ctx context.Context) (map[string]string, error) {
	nodes, err := s.nodes(ctx)
	if err != nil {
		return nil, err
	}
	if all, err := s.nodeResources(ctx, nameFor); err == nil {
		names := map[string]string{}
		for _, r := range all {
			names[r.NodeID] = r.Target
		}
		s.mu.Lock()
		s.names = names
		s.mu.Unlock()
	}
	s.mu.Lock()
	out := maps.Clone(s.names)
	s.mu.Unlock()
	if out == nil {
		out = map[string]string{}
	}
	for _, n := range nodes {
		if out[n.ID] == "" {
			out[n.ID] = n.Name
		}
	}
	return out, nil
}

// Placed is what counts for the room of the nodes (room.Containers).
func (s *Service) Placed(ctx context.Context) (room.Placed, error) {
	p, _, err := s.placed(ctx)
	return p, err
}

// placed also answers how many places are taken on each node, by which place knows that
// nobody was faster.
func (s *Service) placed(ctx context.Context) (room.Placed, map[string]int, error) {
	p := room.Placed{Listed: map[string]bool{}, HeldMB: map[string][]int{}, Began: map[string][]time.Time{}, ComingMB: map[string]int{}, Unready: map[string]string{}}
	taken := map[string]int{}
	q := s.q()
	// The places first: one that is taken after this is noticed by place.
	volumes, err := q.ListNodeVolumes(ctx)
	if err != nil {
		return p, nil, err
	}
	list, err := q.ListReleaseNodes(ctx)
	if err != nil {
		return p, nil, err
	}
	standing, err := s.standing(ctx)
	if err != nil {
		return p, nil, err
	}
	for node, st := range standing {
		p.ComingMB[node] = st.comingMB
	}
	containers := map[int64]string{}
	asked := map[string]int{}
	if len(volumes) > 0 {
		rows, err := q.ListNodeContainers(ctx)
		if err != nil {
			return p, nil, err
		}
		for _, c := range rows {
			if c.EndingAt == nil {
				containers[c.VolumeID] = c.ContainerID
			}
		}
		memory, err := q.ListAllNodeMemory(ctx)
		if err != nil {
			return p, nil, err
		}
		for _, m := range memory {
			asked[m.ContainerID] = int(m.AskedMb)
		}
	}
	for _, v := range volumes {
		if v.LeftAt != nil {
			continue
		}
		taken[v.NodeID]++
		age := s.now().Sub(v.HeldAt)
		id, has := containers[v.ID]
		// One whose container ended at a gate counts nowhere.
		if v.Lost || !has && age >= provisionGrace {
			continue
		}
		p.HeldMB[v.NodeID] = append(p.HeldMB[v.NodeID], max(idleMB, asked[id]))
		p.Began[v.NodeID] = append(p.Began[v.NodeID], v.HeldAt)
	}
	for _, n := range list {
		p.Listed[n.NodeID] = true
		if s.Files == nil {
			p.Unready[n.NodeID] = "this version cannot make containers there"
		} else if err := s.Files.Ready(ctx, n.NodeID); err != nil {
			p.Unready[n.NodeID] = err.Error()
		}
	}
	return p, taken, nil
}

// provisionGrace is how long a request counts on its node before it has a container.
const provisionGrace = 10 * time.Minute

func none(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

func text(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// clip is text as a column of n characters takes it.
func clip(text string, n int) string {
	if r := []rune(text); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return text
}

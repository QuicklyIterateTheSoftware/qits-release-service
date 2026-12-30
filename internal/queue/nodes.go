package queue

import (
	"context"
	"errors"
	"fmt"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/room"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// Which nodes take a release request now, and about how many more fit
// (qits-5764): qits-maintenance opens its dependency bumps by it. The rules are
// internal/room's.

// ReleaseTargets reads the nodes at qits-system.
type ReleaseTargets interface {
	ReleaseTargets(ctx context.Context) ([]system.ReleaseTarget, error)
}

// ErrNoNodes says that the nodes could not be read, which is not the same as none.
var ErrNoNodes = errors.New("queue: the nodes for releases could not be read")

const (
	// nodesFor is how long an answer is kept: long enough that many callers at
	// once ask qits-system once, and too short to open a request by a place that
	// another one has taken.
	nodesFor = time.Second
	// typicalFor is how long the memory of a typical request is kept.
	typicalFor = 10 * time.Minute
	// typicalSteps is how many of the newest step runs it is read from.
	typicalSteps = 5000
)

// ReadNodes answers every node by name; ErrNoNodes when one of the homes' own
// lists cannot be read. While nodes are listed, qits-system's silence leaves out the other
// nodes, which take nothing then (qits-5960). An older answer never stands in for a failed read.
func (r *Reader) ReadNodes(ctx context.Context) (apigen.ReleaseNodesDto, error) {
	// A lock of its own: whoever waits here for qits-system holds up no other read.
	r.nodesMu.Lock()
	defer r.nodesMu.Unlock()
	if r.nodesRead != nil && r.now().Sub(r.nodesAt) < nodesFor {
		return *r.nodesRead, nil
	}
	none := apigen.ReleaseNodesDto{Waiting: 0, Nodes: nil}
	if r.Nodes == nil {
		return none, ErrNoNodes
	}
	var f room.Facts
	var err error
	if f.Targets, err = r.Nodes.ReleaseTargets(ctx); system.IsPartial(err) {
		r.log().Warn("qits-system could not be read; only the listed nodes are answered", "error", err)
	} else if err != nil {
		return none, fmt.Errorf("%w: %w", ErrNoNodes, err)
	}
	q := store.Open(r.DB)
	if r.Containers != nil {
		if f.Placed, f.NodesControl, err = r.Containers.Read(ctx); err != nil {
			return none, err
		}
		if len(f.Placed.Listed) > 0 {
			if f.TypicalMB, err = r.typical(ctx, q); err != nil {
				return none, err
			}
		}
	}
	rows, err := q.CountWaitingRequests(ctx)
	if err != nil {
		return none, err
	}
	f.Waiting = make(map[string]int, len(rows))
	for _, row := range rows {
		f.Waiting[row.TargetID] = int(row.Waiting)
	}
	out := apigen.ReleaseNodesDto{Waiting: int32(f.Waiting[""]), Nodes: room.Nodes(f)}
	r.nodesRead, r.nodesAt = &out, r.now()
	return out, nil
}

// TypicalMB is the memory that a typical release request needs.
func (r *Reader) TypicalMB(ctx context.Context) (int, error) {
	r.nodesMu.Lock()
	defer r.nodesMu.Unlock()
	return r.typical(ctx, store.Open(r.DB))
}

// typical is the memory a typical request needs, kept for typicalFor. The caller
// holds nodesMu.
func (r *Reader) typical(ctx context.Context, q *store.Queries) (int, error) {
	if r.typicalMB > 0 && r.now().Sub(r.typicalAt) < typicalFor {
		return r.typicalMB, nil
	}
	newest, err := q.ListNewestRequestMemory(ctx, store.ListNewestRequestMemoryParams{
		ImageMb: room.UnknownMB, IdleMb: room.IdleMB, Newest: typicalSteps, Count: room.TypicalAmong,
		Ended: endedStates})
	if err != nil {
		return 0, err
	}
	r.typicalMB, r.typicalAt = room.Typical(newest), r.now()
	return r.typicalMB, nil
}

// endedStates are the states of a request that asks for no more memory
// (requests.EndedStates, which this package cannot import).
var endedStates = []string{"WITHDRAWN", "FINALIZED", "OBSOLETE"}

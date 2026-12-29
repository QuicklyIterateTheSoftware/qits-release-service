package imagebuilder

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// MinMemoryMB and MaxMemoryMB bound a builder's memory.
const (
	MinMemoryMB = 1024
	MaxMemoryMB = 1 << 20
)

var (
	// ErrNoNodes: qits-system did not say which nodes there are.
	ErrNoNodes = errors.New("imagebuilder: the nodes could not be read")
	// ErrUnknownNode: qits-system has no such node.
	ErrUnknownNode = errors.New("imagebuilder: there is no such node")
)

// List is every builder, those being switched off included, by the node's name.
func (s *Service) List(ctx context.Context) ([]store.ListImageBuildersRow, error) {
	return s.q().ListImageBuilders(ctx)
}

// Usable says whether new builds start in the builder of a listed row.
func Usable(r store.ListImageBuildersRow) bool {
	return r.Enabled && !r.Ending && r.RequestHash != nil && !r.Exchanging && r.Address != ""
}

// Enable switches a node on, by its name or id, or changes its memory; memoryMB nil
// leaves the memory as it is.
func (s *Service) Enable(ctx context.Context, node string, memoryMB *int32, by string) error {
	names := s.Names(ctx)
	if len(names) == 0 {
		return ErrNoNodes
	}
	id, name := "", names[node]
	if name != "" {
		id = node
	}
	for i, n := range names {
		if id == "" && n == node {
			id, name = i, n
		}
	}
	if id == "" {
		return ErrUnknownNode
	}
	// The container's id is stored here, before anything is asked for.
	err := s.q().EnableImageBuilder(ctx, store.EnableImageBuilderParams{NodeID: id, NodeName: name, MemoryMb: memoryMB, DefaultMb: DefaultMemoryMB,
		ChangedAt: s.now(), ChangedBy: by, ContainerID: uuid.NewString()})
	if err != nil {
		return err
	}
	s.log().Info("a node was switched on for a shared image builder, or its memory changed", "node", name, "memory_mb", memoryMB, "by", by)
	s.Kick()
	return nil
}

// Disable switches a node off, by the name or id its row has: also one that
// qits-system no longer has. A node without a row stays without one.
func (s *Service) Disable(ctx context.Context, node, by string) error {
	rows, err := s.List(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if !r.Enabled || r.NodeID != node && r.NodeName != node {
			continue
		}
		if _, err := s.q().DisableImageBuilder(ctx, store.DisableImageBuilderParams{NodeID: r.NodeID, ChangedAt: s.now(), ChangedBy: by}); err != nil {
			return err
		}
		s.log().Info("a node was switched off for a shared image builder", "node", r.NodeName, "by", by)
		s.Kick()
	}
	return nil
}

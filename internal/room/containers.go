package room

import (
	"context"
	"errors"
	"sync"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
)

// Containers is the second home, nodes-control.
type Containers struct {
	// API is nodes-control (nodescontrol.Client).
	API interface {
		Resources(ctx context.Context) ([]nodescontrol.Resources, error)
		Allotments(ctx context.Context, service string) ([]nodescontrol.ServiceMemory, error)
		Nodes(ctx context.Context) ([]nodescontrol.Node, error)
	}
	// Service is the subject of this service's token, by which an allotment is given.
	Service func(ctx context.Context) (string, error)
	// Placed answers, from this service's own rows, which nodes are listed and
	// which requests are there.
	Placed func(ctx context.Context) (Placed, error)
	// Now is the clock that Placed.Began is of; nil is time.Now.
	Now func() time.Time
}

// Read is what this service has at nodes-control and what that says of its nodes.
// While no node is listed nodes-control is not asked. An error is only of this
// service's own rows: nodes-control's own is in the answer, as the nodes of the
// other home are known without it.
func (c *Containers) Read(ctx context.Context) (Placed, NodesControl, error) {
	placed, err := c.Placed(ctx)
	if err != nil || len(placed.Listed) == 0 {
		return placed, NodesControl{}, err
	}
	service, err := c.Service(ctx)
	if err != nil {
		return placed, NodesControl{Err: err}, nil
	}
	var rows []nodescontrol.ServiceMemory
	var nodes []nodescontrol.Node
	var memoryErr, nodesErr error
	var both sync.WaitGroup
	both.Go(func() { rows, memoryErr = c.API.Allotments(ctx, service) })
	both.Go(func() { nodes, nodesErr = c.API.Nodes(ctx) })
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	out := NodesControl{ReadAt: now(), Maintenance: map[string]nodescontrol.Maintenance{}, KVM: map[string]bool{}, Unwell: map[string]string{}}
	out.Resources, out.Err = c.API.Resources(ctx)
	both.Wait()
	for _, n := range nodes {
		out.KVM[n.ID] = n.Capabilities.KVM
		if n.Maintenance != nil {
			out.Maintenance[n.ID] = *n.Maintenance
		}
		if n.Health != nil {
			out.Unwell[n.ID] = n.Health.Reason
		}
	}
	for _, row := range rows {
		if row.Service == service {
			out.Memory = append(out.Memory, row)
		}
	}
	if out.Err == nil {
		out.Err = errors.Join(memoryErr, nodesErr)
	}
	return placed, out, nil
}

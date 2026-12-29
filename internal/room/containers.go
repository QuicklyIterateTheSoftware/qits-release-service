package room

import (
	"context"

	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
)

// Containers is the second home, nodes-control.
type Containers struct {
	// API is nodes-control (nodescontrol.Client).
	API interface {
		Resources(ctx context.Context) ([]nodescontrol.Resources, error)
		Allotments(ctx context.Context, service string) ([]nodescontrol.ServiceMemory, error)
	}
	// Service is the subject of this service's token, by which an allotment is given.
	Service string
	// Placed answers, from this service's own rows, which nodes are listed and
	// which requests are there.
	Placed func(ctx context.Context) (Placed, error)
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
	type answer struct {
		rows []nodescontrol.ServiceMemory
		err  error
	}
	memory := make(chan answer, 1)
	go func() {
		rows, err := c.API.Allotments(ctx, c.Service)
		memory <- answer{rows, err}
	}()
	var out NodesControl
	out.Resources, out.Err = c.API.Resources(ctx)
	m := <-memory
	for _, row := range m.rows {
		if row.Service == c.Service {
			out.Memory = append(out.Memory, row)
		}
	}
	if out.Err == nil {
		out.Err = m.err
	}
	return placed, out, nil
}

package system

import (
	"context"

	"qits.wohlben.eu/qits-system-golib/leases"
)

// TargetNames names qits-system's targets by id (GET /targets): the step
// reads show a step's target by its name (qits-3953).
func (c *Client) TargetNames(ctx context.Context) (map[string]string, error) {
	list, err := c.Leases.ListTargets(ctx)
	if err != nil {
		return nil, err
	}
	names := make(map[string]string, len(list))
	for _, t := range list {
		names[t.ID] = t.Name
	}
	return names, nil
}

// Use is one live lease of this service as the request reads place it
// (qits-3961): where it runs, its state and its release memory.
type Use struct {
	ID       string
	WorkKey  string
	SlotType string
	TargetID string
	State    string
	// MemoryMB is the release memory it holds now (0 while queued);
	// RequestedMB what it waits for: a queued lease's whole ask, or a
	// running one's growth that still waits for room; 0 when none.
	MemoryMB    int
	RequestedMB int
	Detail      string
}

// Uses lists this service's live leases (GET /leases): one read answers
// every request of a list.
func (c *Client) Uses(ctx context.Context) ([]Use, error) {
	list, err := c.Leases.ListLeases(ctx, leases.ListFilter{})
	if err != nil {
		return nil, err
	}
	out := make([]Use, 0, len(list))
	for _, l := range list {
		u := Use{ID: l.ID, WorkKey: l.WorkKey, SlotType: string(l.SlotType), TargetID: l.TargetID, State: string(l.State), Detail: l.Detail}
		switch {
		case l.ReleaseMemory == nil:
		case l.State == leases.StateQueued:
			// A queued lease holds nothing of what it asks for.
			u.RequestedMB = *l.ReleaseMemory
		default:
			u.MemoryMB = *l.ReleaseMemory
		}
		if l.ReleaseMemoryRequested != nil {
			u.RequestedMB = *l.ReleaseMemoryRequested
		}
		out = append(out, u)
	}
	return out, nil
}

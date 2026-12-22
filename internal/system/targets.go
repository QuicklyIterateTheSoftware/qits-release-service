package system

import (
	"context"
	"time"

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
		u.MemoryMB, u.RequestedMB = releaseMemory(l)
		out = append(out, u)
	}
	return out, nil
}

// Preparer is one target's standing release preparer as qits-system keeps it
// (qits-3601, qits-4253): its lease without the spec, whose environment and
// command line are nobody's to read here.
type Preparer struct {
	LeaseID string
	// TargetID is the target it runs on, or the one it is pinned to while it
	// waits there.
	TargetID string
	State    string
	Detail   string
	// HeldMB is the release memory it holds now (0 while queued); AskedMB
	// what it waits for, 0 when none.
	HeldMB  int
	AskedMB int
	// LimitMB is its container's memory limit as its runner last applied it;
	// nil until one reported it.
	LimitMB   *int
	StartedAt *time.Time
}

// Preparers reads the release preparers (GET /release-preparer), one per
// target.
func (c *Client) Preparers(ctx context.Context) ([]Preparer, error) {
	got, err := c.Leases.GetReleasePreparer(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Preparer, 0, len(got.Leases))
	for _, l := range got.Leases {
		p := Preparer{LeaseID: l.ID, TargetID: l.TargetID, State: string(l.State), Detail: l.Detail, StartedAt: l.StartedAt}
		if p.TargetID == "" {
			p.TargetID = l.PinTargetID
		}
		p.HeldMB, p.AskedMB = releaseMemory(l)
		if l.MemoryLimitBytes != nil {
			mb := int(*l.MemoryLimitBytes / (1 << 20))
			p.LimitMB = &mb
		}
		out = append(out, p)
	}
	return out, nil
}

// releaseMemory is the release memory l holds now, and what it waits for: a
// queued lease holds nothing of what it asks for.
func releaseMemory(l leases.Lease) (held, asked int) {
	switch {
	case l.ReleaseMemory == nil:
	case l.State == leases.StateQueued:
		asked = *l.ReleaseMemory
	default:
		held = *l.ReleaseMemory
	}
	if l.ReleaseMemoryRequested != nil {
		asked = *l.ReleaseMemoryRequested
	}
	return held, asked
}

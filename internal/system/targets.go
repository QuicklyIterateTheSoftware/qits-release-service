package system

import (
	"context"
	"errors"
	"fmt"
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

// ErrUnnamed is an answer of qits-system that names no target this service
// can find now: qits-system sends no name when the target is gone and when it
// cannot read the names, and a target may be renamed between two reads. It
// says nothing about where the thing is, so nobody decides on it: it is asked
// again (qits-4940).
var ErrUnnamed = errors.New("qits-system did not say on which target; it is asked again")

// targetID is the id of the target with that name. The rows of this service
// and the calls to qits-system hold the id, because it outlives a rename; the
// answers of qits-system are read by the name. what is named in the error.
func (c *Client) targetID(ctx context.Context, name, what string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("%s: %w", what, ErrUnnamed)
	}
	list, err := c.Leases.ListTargets(ctx)
	if err != nil {
		// Not wrapped: a refusal of this read is none of the call before it.
		return "", fmt.Errorf("%s: %w: %v", what, ErrUnnamed, err)
	}
	for _, t := range list {
		if t.Name == name && t.ID != "" {
			return t.ID, nil
		}
	}
	return "", fmt.Errorf("%s: qits-system lists no target %s: %w", what, name, ErrUnnamed)
}

// ReleaseTarget is what qits-system says of one target and its release requests
// (qits-5764).
type ReleaseTarget struct {
	ID, Name string
	// Connected, Quarantined and Maintenance say whether it takes anything at
	// all; the last is nil outside a window.
	Connected   bool
	Quarantined bool
	Maintenance *leases.TargetMaintenance
	// AtOnce is how many release requests it is given at once, 0 when it offers
	// no release memory; Provisioned how many it has, and Free how many more
	// placement gives it now, by its memory and its CPUs too.
	AtOnce, Provisioned, Free int
}

// ReleaseTargets reads every target with its release requests (GET /targets):
// one call, whatever the number of targets and requests.
func (c *Client) ReleaseTargets(ctx context.Context) ([]ReleaseTarget, error) {
	list, err := c.Leases.ListTargets(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ReleaseTarget, 0, len(list))
	for _, t := range list {
		r := ReleaseTarget{ID: t.ID, Name: t.Name, Connected: t.Connected, Quarantined: t.Quarantined}
		if t.Maintenance != nil && t.Maintenance.Active {
			r.Maintenance = t.Maintenance
		}
		if m := t.ReleaseMemory; m != nil {
			r.AtOnce, r.Provisioned, r.Free = m.RequestsAtOnce, m.Provisioned, m.RequestsFree
		}
		out = append(out, r)
	}
	return out, nil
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
	// waits there; "" when qits-system does not say which that is.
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
			// One that waits. It is listed without its target when that has no
			// name: this read only shows it, and hides no preparer.
			p.TargetID, _ = c.targetID(ctx, l.PinTargetName, "the preparer "+l.ID)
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

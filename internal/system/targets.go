package system

import "time"

// Node is a node that takes release requests, or still has one.
type Node struct{ ID, Name string }

// Use is one live container of a release request as the reads of the requests place it
// (qits-3961): where it runs, its state and its release memory.
type Use struct {
	ID       string
	WorkKey  string
	SlotType string
	TargetID string
	State    string
	// MemoryMB is the release memory it holds now (0 while queued);
	// RequestedMB what it waits for; 0 when none.
	MemoryMB    int
	RequestedMB int
	Detail      string
}

// Preparer is one node's standing release preparer (qits-3601, qits-4253).
type Preparer struct {
	LeaseID  string
	TargetID string
	State    string
	Detail   string
	// HeldMB is the release memory it holds now (0 while queued); AskedMB
	// what it waits for, 0 when none.
	HeldMB  int
	AskedMB int
	// LimitMB is its container's memory limit; nil when it is not known.
	LimitMB   *int
	StartedAt *time.Time
}

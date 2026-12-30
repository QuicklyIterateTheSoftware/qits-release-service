package checkout

import (
	"context"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// A step's waits in the queue (qits-3996): a release time leaves out the
// time a request waits for its turn, a target or room, and counts the time
// it waits for its own provisioning. Each such wait of a step's lease is
// stored as a span (release_queue_wait), opened when the lease waits in the
// queue and ended when it waits for something else, is granted or ends.

// inQueue says whether a lease that waits with detail waits in the queue:
// for its turn, a target or room. internal/nodehome's queued lease with no detail
// waits for its turn. A wait for the request's own work is provisioning,
// and counts: its other preparer command, its volume, its container's start
// and its memory growth (owner rule 2026-12-16). A growth that waits for
// room, behind what was asked before, waits in the queue.
func inQueue(detail string) bool {
	d := strings.ToLower(detail)
	switch {
	case d == "":
		return true
	case strings.Contains(d, "of this request"):
		return false
	}
	for _, w := range []string{"for its turn", "no target", "with room", "for room", "mb free", "memory free",
		"go first", "waits for a target", "not signed in", "not connected", "quarantined", "release targets",
		"cpus are busy", "maintenance", "waits in the queue", "waits to grow"} {
		if strings.Contains(d, w) {
			return true
		}
	}
	return false
}

// queueWait starts run's queue wait when waiting, else ends it.
func (s *Service) queueWait(ctx context.Context, run store.ReleaseStepRun, waiting bool) error {
	id := run.ID
	if waiting {
		return s.queries().OpenQueueWait(ctx, store.OpenQueueWaitParams{RequestID: run.RequestID, StepRunID: &id, StartedAt: s.now()})
	}
	return s.queries().CloseQueueWait(ctx, store.CloseQueueWaitParams{StepRunID: &id, At: s.now()})
}

// volumeQueueWait starts requestID's unprovisioned queue wait when waiting for
// a node (initially or after yielding back to the queue), else ends it
// (qits-4151).
func (s *Service) volumeQueueWait(ctx context.Context, requestID string, waiting bool) error {
	if waiting {
		return s.queries().OpenVolumeQueueWait(ctx, store.OpenVolumeQueueWaitParams{RequestID: requestID, StartedAt: s.now()})
	}
	return s.queries().CloseVolumeQueueWait(ctx, store.CloseVolumeQueueWaitParams{RequestID: requestID, At: s.now()})
}

// waitsForLease says whether run's lease is asked for and not granted:
// only then can it wait in the queue.
func waitsForLease(run store.ReleaseStepRun) bool {
	return run.State == apigen.ReleaseStepStateLeased.String() && run.GrantedAt == nil && run.StartedAt == nil
}

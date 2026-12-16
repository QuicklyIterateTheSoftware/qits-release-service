package checkout

import (
	"context"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/store"
)

// A step's waits in the queue (qits-3996): a release time leaves out the
// time a request waits for its turn, a target or room, and counts the time
// it waits for its own provisioning. Each such wait of a step's lease is
// stored as a span (release_queue_wait), opened when the lease waits in the
// queue and ended when it waits for something else, is granted or ends.

// inQueue says whether a lease that waits with detail waits in the queue:
// for its turn, a target or room. qits-system's queued lease with no detail
// waits for its turn. A wait for the request's own work is provisioning,
// and counts: its other preparer command, its volume, its container's start
// and its memory growth (owner rule 2026-12-16).
func inQueue(detail string) bool {
	d := strings.ToLower(detail)
	switch {
	case d == "":
		return true
	case strings.Contains(d, "of this request"):
		return false
	case strings.Contains(d, "its container waits for ") && strings.Contains(d, "mb of release memory"):
		return false
	}
	for _, w := range []string{"for its turn", "no target", "with room", "for room", "mb free", "waits for a target",
		"not signed in", "not connected", "quarantined", "release targets"} {
		if strings.Contains(d, w) {
			return true
		}
	}
	return false
}

// queueWait starts run's queue wait when waiting, else ends it.
func (s *Service) queueWait(ctx context.Context, run store.ReleaseStepRun, waiting bool) error {
	if waiting {
		return s.queries().OpenQueueWait(ctx, store.OpenQueueWaitParams{RequestID: run.RequestID, StepRunID: run.ID, StartedAt: s.now()})
	}
	return s.queries().CloseQueueWait(ctx, store.CloseQueueWaitParams{StepRunID: run.ID, At: s.now()})
}

// waitsForLease says whether run's lease is asked for and not granted:
// only then can it wait in the queue.
func waitsForLease(run store.ReleaseStepRun) bool {
	return run.State == StepLeased && run.GrantedAt == nil && run.StartedAt == nil
}

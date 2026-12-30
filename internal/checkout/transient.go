package checkout

import (
	"strings"
	"sync"
	"time"
)

// defaultTransientGrace is how long a periodic read or retry failure logs at
// INFO (covering neighbour restarts) before escalating once to an actionable
// WARN (qits-5517).
const defaultTransientGrace = 90 * time.Second

const (
	transientNodesRoom    = "nodes-room"
	transientPreparers    = "preparers"
	transientOwnLeases    = "own-leases"
	transientPreparerSync = "preparer-sync"
	transientContainer    = "container-read:"
	transientContainerMem = "container-memory:"
	transientStepLease    = "step-lease-read:"
	transientSuperseded   = "step-lease-end:"
	transientLeftover     = "leftover-lease-end:"
	transientCommandStart = "command-start:"
)

// transientTracker tracks consecutive failures per key so brief neighbour
// restarts log at INFO and prolonged failures (>= grace) escalate once per
// outage to an actionable WARN, resetting on recovery.
type transientTracker struct {
	mu      sync.Mutex
	entries map[string]transientFailure
}

type transientFailure struct {
	since  time.Time
	warned bool
}

// fail records a failure for key at now and returns true once per outage once
// consecutive failures have persisted for at least grace.
func (t *transientTracker) fail(key string, now time.Time, grace time.Duration) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.entries == nil {
		t.entries = map[string]transientFailure{}
	}
	f, ok := t.entries[key]
	if !ok {
		t.entries[key] = transientFailure{since: now}
		return false
	}
	if !f.warned && now.Sub(f.since) >= grace {
		f.warned = true
		t.entries[key] = f
		return true
	}
	return false
}

// has says whether key failed last.
func (t *transientTracker) has(key string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.entries[key]
	return ok
}

// ok clears any recorded outage for key so a future outage gets a fresh grace
// window.
func (t *transientTracker) ok(key string) {
	t.mu.Lock()
	delete(t.entries, key)
	t.mu.Unlock()
}

// prunePrefix deletes entries whose key starts with prefix and is not in keep.
func (t *transientTracker) prunePrefix(prefix string, keep map[string]bool) {
	t.mu.Lock()
	for k := range t.entries {
		if strings.HasPrefix(k, prefix) && !keep[k] {
			delete(t.entries, k)
		}
	}
	t.mu.Unlock()
}

func (s *Service) transientGrace() time.Duration {
	if s.TransientGrace > 0 {
		return s.TransientGrace
	}
	return defaultTransientGrace
}

// logTransient logs a periodic failure at INFO during the restart grace window
// (and after WARN has already been emitted for the current outage) and at WARN
// once per outage once failures have persisted for at least transientGrace.
func (s *Service) logTransient(key, infoMsg, warnMsg string, args ...any) {
	if s.transient.fail(key, s.now(), s.transientGrace()) {
		s.log().Warn(warnMsg, args...)
		return
	}
	s.log().Info(infoMsg, args...)
}

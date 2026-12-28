package events

import (
	"context"
	"log/slog"

	"qits.wohlben.eu/qits-system-golib/leases"
)

// The leases of this service as qits-system's live stream tells them (qits-5566): the states in between are
// no domain events. Like Watch, FollowLeases applies nothing it hears: it only wakes the loops, which read
// from qits-system what is so. So a state that comes twice, late or out of order changes nothing, and
// neither does a second process that hears it too: one pass runs at a time across both (pglock).

// LeaseFollower is qits-system's client (leases.Client).
type LeaseFollower interface {
	FollowLeases(ctx context.Context, opts leases.FollowOptions) error
}

// LeaseOptions configures FollowLeases.
type LeaseOptions struct {
	// OnWake and OnReleaseWake are WatchOptions'.
	OnWake        func()
	OnReleaseWake func()
	Logger        *slog.Logger
}

// FollowLeases wakes the loops on every change of a lease that a step can wait for, until ctx ends. While
// the stream is away, or qits-system has none yet, the events and the tickers do it alone; the client logs
// that, once.
//
// It names no lease this service believes live (FollowOptions.Held): the client would read the end of each
// only to have it told here, where it is one more wake. Every connect wakes the loops once its state is
// complete instead, and their passes read every lease they hold, ended ones and unknown ones too.
func FollowLeases(ctx context.Context, system LeaseFollower, opts LeaseOptions) {
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	told := map[string]seen{}
	err := system.FollowLeases(ctx, leases.FollowOptions{
		Lease: func(l leases.Lease) {
			before, known := told[l.ID]
			now := seenOf(l)
			if told[l.ID] = now; l.State == leases.StateEnded {
				delete(told, l.ID)
			}
			if known && !now.wakes(before) {
				return
			}
			opts.OnWake()
			if shouldWakeRelease(wakePayload{SlotType: string(l.SlotType), State: string(l.State)}) {
				opts.OnReleaseWake()
			}
		},
		Ready: func() {
			opts.OnWake()
			opts.OnReleaseWake()
		},
		Log: log,
	})
	if err != nil {
		log.Error("the leases cannot be followed live; the events and the tickers move the steps", "error", err)
	}
}

// seen is what a step can wait for of a lease.
type seen struct {
	state    leases.LeaseState
	target   string
	digest   string
	exitCode int
	memory   memory
}

// memory is the release memory a lease holds and the limit its runner applied for it, 0 while it applied
// none for what the lease holds now.
type memory struct {
	heldMB  int
	applied int64
}

func seenOf(l leases.Lease) seen {
	s := seen{state: l.State, target: l.TargetID, digest: l.Digest, exitCode: -1}
	if l.ExitCode != nil {
		s.exitCode = *l.ExitCode
	}
	if l.ReleaseMemory != nil {
		s.memory.heldMB = *l.ReleaseMemory
	}
	if l.MemoryLimitBytes != nil {
		s.memory.applied = *l.MemoryLimitBytes
	}
	return s
}

// wakes says whether a step may go on now that could not before. An ask for memory, a detail, or a limit
// that is not applied yet lets none start, and most of them are what a pass just asked for: if they woke
// the next pass, each pass that resizes would (qits-4153).
func (s seen) wakes(before seen) bool {
	applied := s.memory != before.memory && s.memory.heldMB > 0 && s.memory.applied > 0
	s.memory, before.memory = memory{}, memory{}
	return s != before || applied
}

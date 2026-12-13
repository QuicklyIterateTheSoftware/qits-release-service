package checkout

import (
	"context"
	"strings"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The events go out after the row is stored. A failed publish is logged by
// the publisher; the row stays, and the read APIs show it.

func (s *Service) volumeChanged(ctx context.Context, v store.ReleaseVolume) {
	_ = s.Events.Publish(ctx, events.NameCheckoutChanged, v.UpdatedAt, events.CheckoutChanged{
		ReleaseRequestID: v.RequestID, WorkKey: v.WorkKey, State: v.State, Detail: v.Detail, ChangedAt: events.Instant(v.UpdatedAt),
	})
}

func (s *Service) worktreeChanged(ctx context.Context, w store.ReleaseWorktree) {
	at := s.now()
	_ = s.Events.Publish(ctx, events.NameCheckoutChanged, at, events.CheckoutChanged{
		ReleaseRequestID: w.RequestID, Worktree: w.Path, Kind: w.Kind, Branch: w.Branch, Generation: w.Generation,
		WantedSha: w.WantedSha, Sha: w.Sha, State: w.State, Detail: w.Detail, ChangedAt: events.Instant(at),
	})
}

func (s *Service) stepChanged(ctx context.Context, run store.ReleaseStepRun) {
	_ = s.Events.Publish(ctx, events.NameStepChanged, run.UpdatedAt, events.StepChanged{
		ReleaseRequestID: run.RequestID, StepRunID: run.ID, WorktreeID: run.WorktreeID, Generation: run.Generation,
		Phase: run.Phase, Step: run.Step, Sha: run.Sha, State: run.State, Attempt: run.Attempt, LeaseID: run.LeaseID,
		ExitCode: run.ExitCode, OOMKilled: run.OomKilled, Detail: run.Detail, ChangedAt: events.Instant(run.UpdatedAt),
	})
}

// KickingBus passes every event on to Bus and, after a request's state or
// fold changed, kicks the checkout: a new request gets its volume, and a
// new fold moves the worktrees, without waiting for the next tick.
type KickingBus struct {
	events.Bus
	Checkout    *Service
	Automations interface{ Kick() }
}

// Publish publishes e, then kicks on a request change.
func (b KickingBus) Publish(ctx context.Context, e eventstream.Event) (string, error) {
	id, err := b.Bus.Publish(ctx, e)
	if strings.HasSuffix(e.Name, events.NameStateChanged) || strings.HasSuffix(e.Name, events.NameChanged) {
		b.Checkout.Kick()
		if b.Automations != nil {
			b.Automations.Kick()
		}
	}
	return id, err
}

package checkout

import (
	"context"
	"strings"
	"sync"

	eventstream "qits.wohlben.eu/qits-eventstream-golib"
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
	k := s.requestKeys(ctx, run.RequestID)
	_ = s.Events.Publish(ctx, events.NameStepChanged, run.UpdatedAt, events.StepChanged{
		ReleaseRequestID: run.RequestID, ReleaseRequestQualifiedID: k.QualifiedID, ProjectID: k.ProjectID, RepoID: k.RepoID,
		TargetID: run.TargetID, MemoryMB: run.MemoryMb, StepRunID: run.ID, PipelineID: s.pipelineOfJob(ctx, run.JobID), JobID: run.JobID,
		WorktreeID: run.WorktreeID, Generation: run.Generation,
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

// requestKey is what a step's event names of its request. None of it ever
// changes, so it is read once per request and process.
type requestKey struct{ QualifiedID, ProjectID, RepoID string }

// keysOfRequests are the requests' keys by database and id.
var keysOfRequests sync.Map

// keyOf is a request's place in keysOfRequests.
type keyOf struct {
	db any
	id string
}

// requestKeys answers the key of a request; empty when it cannot be read
// (the event goes out without it).
func (s *Service) requestKeys(ctx context.Context, requestID string) requestKey {
	if k, ok := keysOfRequests.Load(keyOf{s.DB, requestID}); ok {
		return k.(requestKey)
	}
	r, err := s.queries().GetRequest(ctx, requestID)
	if err != nil {
		s.log().Warn("a step's request could not be read; its event names no project", "request", requestID, "error", err)
		return requestKey{}
	}
	k := requestKey{r.QualifiedID, r.ProjectID, r.RepoID}
	keysOfRequests.Store(keyOf{s.DB, requestID}, k)
	return k
}

// pipelinesOfJobs are the jobs' pipelines by database and job id: a job
// never moves to another pipeline (V0051 merged them before this process
// started), so each is read once per job and process.
var pipelinesOfJobs sync.Map

// jobOf is a job's place in pipelinesOfJobs.
type jobOf struct {
	db any
	id int64
}

// pipelineOfJob answers the pipeline of job; nil for a step of no job, or
// when it cannot be read (the event goes out without it).
func (s *Service) pipelineOfJob(ctx context.Context, job *int64) *int64 {
	if job == nil {
		return nil
	}
	if p, ok := pipelinesOfJobs.Load(jobOf{s.DB, *job}); ok {
		id := p.(int64)
		return &id
	}
	id, err := s.queries().GetJobPipeline(ctx, *job)
	if err != nil {
		s.log().Warn("a step's job could not be read; its event names no pipeline", "job", *job, "error", err)
		return nil
	}
	pipelinesOfJobs.Store(jobOf{s.DB, *job}, id)
	return &id
}

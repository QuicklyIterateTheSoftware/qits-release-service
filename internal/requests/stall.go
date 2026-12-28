package requests

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// StallPass announces, once per stay, every request that has stood in one
// state on one fold past that state's threshold (qits-4035): PENDING and
// FOLDED past StallPending, READY past StallReady, RELEASED without a deploy
// hold past StallReleased. A zero threshold turns its states off. The other
// states are never stalled: they wait on a person, on another request or on
// nothing at all.
//
// The claim is one statement that marks stalled_at where it is still null,
// so two passes or two replicas announce one stay once. It writes only that
// mark, as the refs sweep writes only its own, and takes no repository lock:
// a state write in a request transaction clears it again.
func (s *Service) StallPass(ctx context.Context) error {
	if s.StallPending <= 0 && s.StallReady <= 0 && s.StallReleased <= 0 {
		return nil
	}
	at := now()
	claimed, err := s.queries().ClaimStalled(ctx, store.ClaimStalledParams{
		Now:            at,
		PendingOn:      s.StallPending > 0,
		PendingBefore:  at.Add(-s.StallPending),
		ReadyOn:        s.StallReady > 0,
		ReadyBefore:    at.Add(-s.StallReady),
		ReleasedOn:     s.StallReleased > 0,
		ReleasedBefore: at.Add(-s.StallReleased),
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range claimed {
		if err := s.announceStalled(ctx, r); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// announceStalled publishes ReleaseRequestStalled for a claimed request.
// The claim has committed: a stay whose event could not be built stays
// claimed, as a state change whose event failed stays changed.
func (s *Service) announceStalled(ctx context.Context, r store.ReleaseRequest) error {
	q := s.queries()
	sources, err := q.ListSources(ctx, r.ID)
	if err != nil {
		return err
	}
	detail := r.Detail
	if (r.State == Released || r.State == Ready) && (detail == nil || *detail == "") {
		if detail, err = releaseDetail(ctx, q, r); err != nil {
			return err
		}
	}
	at := r.StateSince
	if r.StalledAt != nil {
		at = *r.StalledAt
	}
	e := events.Stalled{
		ReleaseRequestQualifiedID: r.QualifiedID, ProjectID: events.IDUnnamed(r.ProjectID, text(r.ProjectSlug)),
		ProjectSlug: text(r.ProjectSlug),
		RepoName:    r.RepoName, BackingBranch: r.FoldBranch,
		Branches: branchesOf(sources, r.MainBranch), State: r.State, MergedSha: r.MergedSha,
		Detail: detail, Version: r.Version, Since: events.Instant(r.StateSince), StalledAt: events.Instant(at),
	}
	return s.Events.Publish(ctx, events.NameStalled, at, e)
}

// releaseDetail is what the request's current fold's release (or else its
// newest release) says of itself: its detail, else its publish's, else its
// deploy's; nil without a release.
func releaseDetail(ctx context.Context, q *store.Queries, r store.ReleaseRequest) (*string, error) {
	rel, err := currentRelease(ctx, q, r)
	if errors.Is(err, pgx.ErrNoRows) {
		rel, err = q.GetLatestRelease(ctx, r.ID)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for _, d := range []*string{rel.Detail, rel.PublishDetail, rel.DeployDetail} {
		if d != nil && *d != "" {
			return d, nil
		}
	}
	return nil, nil
}

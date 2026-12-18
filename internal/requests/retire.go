package requests

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// A retired repository's requests end (qits-4157). A repository is retired
// when the githost no longer has its row (deleted from its project) or has
// it archived: neither takes a release any more, so a request of it that has
// not ended would stand for ever, a RELEASED one included, whose publish
// or deploy can never pass and which no caller may withdraw. RetirePass
// withdraws every such request, naming the retirement, and supersedes its
// live releases so no release pass drives them again. Their containers,
// leases and work volumes then go by the ordinary end path (the checkout's
// volumes pass lets the volume of a request out of VolumeStates go).
//
// It is a reconcile, not a listener: it covers a repository retired before
// it ran, or while the service was down, as much as one retired a moment ago.

// retirePassEvery is how often Run asks the githost about the repositories
// that hold a request that has not ended.
const retirePassEvery = 5 * time.Minute

// RetirePass withdraws every request that has not ended of a repository the
// githost has deleted or archived. A repository the githost does not answer
// for is asked again on a later pass; only a database failure ends the pass.
func (s *Service) RetirePass(ctx context.Context) error {
	repos, err := s.queries().ListReposWithRequestsInStates(ctx, VolumeStates)
	if err != nil {
		return err
	}
	for _, repoID := range repos {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		why, retired, err := s.retired(ctx, repoID)
		if err != nil {
			s.log().Warn("the githost did not say whether a repository is retired; a later pass asks again", "repository", repoID, "error", err)
			continue
		}
		if !retired {
			continue
		}
		if err := s.retire(ctx, repoID, why); err != nil {
			if errors.Is(err, errMoved) {
				s.log().Info("a retired repository's release moved under the retirement; a later pass ends it", "repository", repoID)
				continue
			}
			return err
		}
	}
	return nil
}

// retired says whether the githost has deleted or archived repoID, and how.
func (s *Service) retired(ctx context.Context, repoID string) (string, bool, error) {
	repo, err := s.Githost.Repository(ctx, repoID)
	switch {
	case errors.Is(err, githost.ErrNotFound):
		return "was deleted from its project", true, nil
	case err != nil:
		return "", false, err
	case repo.Archived:
		return "was archived", true, nil
	}
	return "", false, nil
}

// retire withdraws, under the repository's lock, every request of repoID
// that has not ended, newest first: a request queued behind another ends
// before it, so no queued request is promoted only to be withdrawn.
func (s *Service) retire(ctx context.Context, repoID, why string) error {
	var box outbox
	var ended []string
	err := s.tx(ctx, repoID, func(q *store.Queries) error {
		rows, err := q.ListRequestsInStates(ctx, store.ListRequestsInStatesParams{RepoID: repoID, States: VolumeStates})
		if err != nil {
			return err
		}
		slices.Reverse(rows)
		for _, r := range rows {
			r, err := q.GetRequest(ctx, r.ID)
			if err != nil {
				return err
			}
			if !slices.Contains(VolumeStates, r.State) {
				continue
			}
			name := repoID
			if r.RepoName != nil && *r.RepoName != "" {
				name = *r.RepoName
			}
			detail := fmt.Sprintf("Withdrawn: its repository %s %s, so the request ends.", name, why)
			if err := s.supersedeReleases(ctx, q, r.ID, detail); err != nil {
				return err
			}
			if _, err := s.end(ctx, q, r, detail, &box); err != nil {
				return err
			}
			ended = append(ended, r.QualifiedID)
		}
		return nil
	})
	if err != nil {
		return err
	}
	box.send(ctx)
	if len(ended) > 0 {
		s.log().Info("a retired repository's requests were withdrawn", "repository", repoID, "why", why, "requests", ended)
		s.Kick()
	}
	return nil
}

// supersedeReleases ends every live release of the request: no pass
// publishes, deploys or merges it any more.
func (s *Service) supersedeReleases(ctx context.Context, q *store.Queries, requestID, detail string) error {
	rels, err := q.ListReleasesOfRequest(ctx, requestID)
	if err != nil {
		return err
	}
	for _, rel := range rels {
		switch rel.Stage {
		case StageFinalized, StageFailed, StageSuperseded:
			continue
		}
		from := rel.Stage
		rel.Stage, rel.Detail, rel.DueAt = StageSuperseded, ptr(clip(detail)), nil
		if err := s.saveRelease(ctx, q, from, rel); err != nil {
			return err
		}
	}
	return nil
}

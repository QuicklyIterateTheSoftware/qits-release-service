package requests

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// A stored repository name follows the githost's (qits-5157): on every
// request of the repository, ended ones too, on its branch deliveries and on
// its test failures. The listener hears a rename, and NamesPass compares
// every stored name with the githost's: that corrects a rename of before this
// service followed them, a missed event, and an old name that a replica of
// before, or a write that began before the rename, wrote back.
//
// Rows are found by the repository's id alone, never by a name: another
// repository may have the old name by now. What was written as text or sent
// (details, release plans, events) keeps the name of its time.

// NameRepositoryRenamed is the githost's event for a rename. An archive and
// an unarchive rename the repository and send it too.
const NameRepositoryRenamed = "RepositoryRenamed"

// RenamesListenerID keys the rename listener's claims and watermark. It is
// storage: never rename it.
const RenamesListenerID = "release-repository-renames"

// RenamesListener hears that a repository was renamed. The event only says
// which one: its name is the one the githost has now, so events may come
// twice, late or in another order. A githost out of reach leaves the event
// for the next sweep.
func (s *Service) RenamesListener() eventstream.Listener {
	return eventstream.Listener{
		ConsumerID: RenamesListenerID,
		Names:      []string{NameRepositoryRenamed},
		Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
			var e struct {
				RepositoryID string `json:"repositoryId"`
			}
			if err := f.Decode(&e); err != nil {
				s.log().Warn("a rename event that does not decode is skipped", "event", f.ID, "error", err)
				return nil
			}
			if e.RepositoryID == "" {
				return nil
			}
			known, err := s.queries().KnowsRepository(ctx, e.RepositoryID)
			if err != nil || !known {
				return err
			}
			return s.followName(ctx, e.RepositoryID)
		},
	}
}

// NamesPass corrects every stored name that is not the githost's, with one
// read per project. A project the githost does not answer for is asked again
// on a later pass; a repository it no longer has keeps its last name.
func (s *Service) NamesPass(ctx context.Context) error {
	stored, err := s.queries().ListRepositoryNames(ctx)
	if err != nil {
		return err
	}
	asked, names := map[string]bool{}, map[string]string{}
	followed := map[string]bool{}
	for _, row := range stored {
		if !asked[row.ProjectID] {
			asked[row.ProjectID] = true
			repos, err := s.Githost.ProjectRepositories(ctx, row.ProjectID)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				s.log().Warn("the githost did not name a project's repositories; a later pass asks again", "project", row.ProjectID, "error", err)
			}
			for _, repo := range repos {
				names[repo.ID] = strings.TrimSpace(text(repo.Name))
			}
		}
		if name := names[row.RepoID]; name == "" || name == text(row.RepoName) || followed[row.RepoID] {
			continue
		}
		followed[row.RepoID] = true
		if err := s.followName(ctx, row.RepoID); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			s.log().Warn("a repository's new name could not be stored; a later pass tries again", "repository", row.RepoID, "error", err)
		}
	}
	return nil
}

// followName stores the name the githost has for repoID now. It asks just
// before it writes, so an older answer does not replace a newer one. A
// repository that is deleted or has no name keeps the stored one.
func (s *Service) followName(ctx context.Context, repoID string) error {
	repo, err := s.Githost.Repository(ctx, repoID)
	if errors.Is(err, githost.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	name := strings.TrimSpace(text(repo.Name))
	if name == "" {
		return nil
	}
	var rows int64
	err = s.tx(ctx, repoID, func(q *store.Queries) error {
		requests, err := q.RenameRequests(ctx, store.RenameRequestsParams{RepoID: repoID, Name: name})
		if err != nil {
			return err
		}
		deliveries, err := q.RenameBranchDeliveries(ctx, store.RenameBranchDeliveriesParams{RepoID: repoID, Name: name})
		if err != nil {
			return err
		}
		failures, err := q.RenameTestFailures(ctx, store.RenameTestFailuresParams{RepoID: repoID, Name: name})
		rows = requests + deliveries + failures
		return err
	})
	if err == nil && rows > 0 {
		s.log().Info("a repository's new name is stored", "repository", repoID, "name", name, "rows", rows)
	}
	return err
}

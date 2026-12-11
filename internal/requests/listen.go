package requests

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The githost's events this service hears.
const (
	NamePublishCommit = "SCMPublishCommit"
	NameDeleteBranch  = "SCMDeleteBranch"
)

// ListenerID keys the durable listener's claims and watermark. It is
// storage: never rename it.
const ListenerID = "release-branch-moves"

// branchEvent is the part of SCMPublishCommit and SCMDeleteBranch read here.
type branchEvent struct {
	RepoID string `json:"repoId"`
	Branch string `json:"branch"`
}

// Listener hears every branch move and deletion in the githost. A move of
// a source, main included, owes the requests that carry it a fold. A
// deleted source leaves its requests. It starts at the head of the log: a
// fresh service has no request an older push could concern.
func (s *Service) Listener() eventstream.Listener {
	return eventstream.Listener{
		ConsumerID: ListenerID,
		Names:      []string{NamePublishCommit, NameDeleteBranch},
		Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
			var e branchEvent
			if err := f.Decode(&e); err != nil {
				// A payload that never decodes is never handled; it is no
				// reason to stop the listener.
				s.log().Warn("a branch event that does not decode is skipped", "event", f.ID, "error", err)
				return nil
			}
			if e.RepoID == "" || e.Branch == "" {
				return nil
			}
			switch f.Name {
			case NamePublishCommit:
				return s.BranchMoved(ctx, e.RepoID, e.Branch)
			case NameDeleteBranch:
				return s.BranchDeleted(ctx, e.RepoID, e.Branch)
			}
			return nil
		},
	}
}

// releaseBranch is a branch of a release flow: this one's rel/ and the
// Java flow's release/. A push to one is never a source's.
func releaseBranch(branch string) bool {
	return strings.HasPrefix(branch, "rel/") || strings.HasPrefix(branch, "release/")
}

// BranchMoved owes a fold to every request that folds and carries branch.
func (s *Service) BranchMoved(ctx context.Context, repoID, branch string) error {
	if releaseBranch(branch) {
		return nil
	}
	s.recordBranchPushed(ctx, repoID, branch)
	owed, err := s.queries().OweFoldsOfBranch(ctx, store.OweFoldsOfBranchParams{RepoID: repoID, Branch: branch, States: FoldStates})
	if err != nil {
		return err
	}
	if len(owed) > 0 {
		s.Kick()
	}
	return nil
}

// BranchDeleted takes a deleted branch off every open request. A request
// left with main alone is withdrawn; the others fold again. A request's own
// fold branch, deleted, is folded again to make it anew.
func (s *Service) BranchDeleted(ctx context.Context, repoID, branch string) error {
	q := s.queries()
	if strings.HasPrefix(branch, "rel/") {
		r, err := q.RequestOfFoldBranch(ctx, store.RequestOfFoldBranchParams{RepoID: repoID, FoldBranch: branch})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if foldable(r.State) {
			if err := q.OweFold(ctx, r.ID); err != nil {
				return err
			}
			s.Kick()
		}
		return nil
	}
	if releaseBranch(branch) {
		return nil
	}
	carrying, err := q.OpenRequestsOfBranch(ctx, store.OpenRequestsOfBranchParams{RepoID: repoID, Branch: branch, States: OpenStates})
	if err != nil || len(carrying) == 0 {
		return err
	}
	var box outbox
	err = s.tx(ctx, repoID, func(q *store.Queries) error {
		carrying, err := q.OpenRequestsOfBranch(ctx, store.OpenRequestsOfBranchParams{RepoID: repoID, Branch: branch, States: OpenStates})
		if err != nil {
			return err
		}
		for _, r := range carrying {
			if branch == r.MainBranch {
				s.log().Warn("the main branch of a repository with open requests was deleted", "request", r.QualifiedID, "branch", branch)
				continue
			}
			if s.ShadowRun && r.MergedSha != nil {
				// In shadow, Java's finalization deletes the source branch while
				// the mirror is held open to finish building its fold; shadow's
				// own listener and Settle own withdrawing the mirror.
				if isShadow, err := q.IsShadowMirror(ctx, &r.ID); err != nil {
					return err
				} else if isShadow {
					continue
				}
			}
			if err := q.DeleteSource(ctx, store.DeleteSourceParams{RequestID: r.ID, Branch: branch}); err != nil {
				return err
			}
			left, err := q.ListSources(ctx, r.ID)
			if err != nil {
				return err
			}
			if len(branchesOf(left, r.MainBranch)) <= 1 {
				if _, err := s.end(ctx, q, r, fmt.Sprintf("Withdrawn: its source branch %s was deleted", branch), &box); err != nil {
					return err
				}
				continue
			}
			if err := s.sourcesChanged(ctx, q, r, &box); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	box.send(ctx)
	s.Kick()
	return nil
}

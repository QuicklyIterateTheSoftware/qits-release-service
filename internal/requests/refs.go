package requests

import (
	"context"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/store"
)

// EndedStates are the states a request ends in. Its refs on the githost go
// then: rel/<qualified id>/fold and every rel/<qualified id>/auto/<kind>.
var EndedStates = []string{Withdrawn, Finalized, Obsolete}

// The waits between two failed cleanups of one request's refs.
const (
	refsRetryAfter    = 30 * time.Second
	refsMaxRetryAfter = time.Hour
)

// refsOf are the refs a request may have left on the githost: its fold and
// the branch of every automation kind it decided.
func refsOf(r store.ReleaseRequest, kinds []string) []string {
	refs := []string{r.FoldBranch}
	base := strings.TrimSuffix(r.FoldBranch, "/fold")
	for _, k := range kinds {
		refs = append(refs, base+"/auto/"+k)
	}
	return refs
}

// DeleteEndedRefs deletes the githost refs of every request that ended and
// still owes it. A ref that is not there counts as deleted. A request whose
// refs the githost did not delete is tried again later, each wait twice the
// last; only a database failure ends the sweep.
func (s *Service) DeleteEndedRefs(ctx context.Context) error {
	q := s.queries()
	rows, err := q.ListRequestsOwingRefCleanup(ctx, store.ListRequestsOwingRefCleanupParams{EndedStates: EndedStates, Now: now()})
	if err != nil {
		return err
	}
	for _, r := range rows {
		kinds, err := q.ListAutomationKindsOfRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		failed := false
		for _, ref := range refsOf(r, kinds) {
			if err := s.Githost.DeleteBranch(ctx, r.RepoID, ref, r.ProjectID, text(r.RepoName)); err != nil {
				s.log().Warn("an ended request's ref was not deleted; it is tried again", "request", r.QualifiedID, "ref", ref, "error", err)
				failed = true
			}
		}
		if failed {
			wait := refsRetryAfter << min(r.RefsAttempts, 7)
			if err := q.SetRefsFailed(ctx, store.SetRefsFailedParams{ID: r.ID, RefsDueAt: ptr(now().Add(min(wait, refsMaxRetryAfter)))}); err != nil {
				return err
			}
			continue
		}
		if err := q.SetRefsDeleted(ctx, store.SetRefsDeletedParams{ID: r.ID, RefsDeletedAt: ptr(now())}); err != nil {
			return err
		}
	}
	return nil
}

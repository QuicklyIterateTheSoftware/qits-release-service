package automations

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// EmptyFoldDetail is what an empty fold's waiting kinds and its withdrawal
// say (qits-3995): publish only if changed (owner ruling).
const EmptyFoldDetail = "the fold adds nothing to main once its source automations ran; nothing to build or release"

// FoldReader is what AddsNothing reads of the githost.
type FoldReader interface {
	Branch(ctx context.Context, repoID, name string) (githost.Branch, error)
	Changes(ctx context.Context, repoID, commit, base string) (githost.Changes, error)
}

// AddsNothing says whether r's fold at sha adds nothing to its main branch
// as that branch stood when the fold was made (qits-3995): the same
// commit, or no changed path against it. A main branch the githost does
// not know is not empty: it cannot be told. Any other failed read is an
// error.
func AddsNothing(ctx context.Context, q *store.Queries, gh FoldReader, r store.ReleaseRequest, sha string) (bool, error) {
	base := ""
	landed, err := q.LandedFold(ctx, store.LandedFoldParams{RequestID: r.ID, Sha: &sha})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if err == nil {
		var heads []struct {
			Branch string  `json:"branch"`
			SHA    *string `json:"sha"`
		}
		_ = json.Unmarshal(landed.Heads, &heads)
		for _, h := range heads {
			if h.Branch == r.MainBranch && h.SHA != nil {
				base = *h.SHA
			}
		}
	}
	if base == "" {
		b, err := gh.Branch(ctx, r.RepoID, r.MainBranch)
		if errors.Is(err, githost.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, githostErr("the main branch", err)
		}
		base = b.SHA
	}
	if base == "" {
		return false, nil
	}
	if base == sha {
		return true, nil
	}
	c, err := gh.Changes(ctx, r.RepoID, sha, base)
	if err != nil {
		return false, githostErr("the changes of the fold against main", err)
	}
	return len(c.Files) == 0 && !c.Truncated, nil
}

// SourcesSettled says whether every source kind of a fold ended without
// owing a fold: fresh or not applicable. A fold with no rows is not
// settled: its kinds are not decided yet.
func SourcesSettled(rows []store.ReleaseAutomation) bool {
	if len(rows) == 0 {
		return false
	}
	for _, o := range rows {
		if k, ok := KindOf(o.Kind); ok && k.Stage == StageSource && o.State != Fresh && o.State != NotApplicable {
			return false
		}
	}
	return true
}

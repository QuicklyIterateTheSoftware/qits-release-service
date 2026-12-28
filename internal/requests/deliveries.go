package requests

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The delivery steps of a tracked branch (Java BranchDelivery.Step, qits-1719).
const (
	DeliveryPushed     = "PUSHED"
	DeliveryJoined     = "JOINED"
	DeliveryMoved      = "MOVED"
	DeliveryFailed     = "FAILED"
	DeliveryConflicted = "CONFLICTED"
	DeliveryWithdrawn  = "WITHDRAWN"
	DeliveryReleased   = "RELEASED"
	DeliveryLive       = "LIVE"
)

// The failure reasons of a FAILED delivery step (Java BranchDeliveries.Failure).
const (
	DeliveryFailureCI         = "CI"
	DeliveryFailureAutomation = "AUTOMATION"
	DeliveryFailureRelease    = "RELEASE"
	DeliveryFailureFold       = "FOLD"
	DeliveryFailurePublish    = "PUBLISH"
	DeliveryFailureDeployment = "DEPLOYMENT"
)

// BranchDeliveriesView is the response of GET /release/api/branch-deliveries,
// matching Java's BranchDeliveriesController.Answer field for field.
type BranchDeliveriesView = apigen.BranchDeliveries

// BranchDeliveryRow is one repository's row in BranchDeliveriesView. Every
// field is always present; null values serialize as JSON null.
type BranchDeliveryRow = apigen.BranchDelivery

// trackedBranch reports whether branch is tracked in branch_delivery: never
// the repository's default branch, never a release/ or rel/ backing branch,
// and never a maintenance/ bump branch (Java BranchDeliveries).
func trackedBranch(branch, mainBranch string) bool {
	if branch == "" || branch == mainBranch {
		return false
	}
	if releaseBranch(branch) || strings.HasPrefix(branch, "maintenance/") {
		return false
	}
	return true
}

// isAgentConfigRepo reports whether repoName is the project's agent-config
// repository, which is written and announced but excluded from everywhere
// (Java qits-1736).
func isAgentConfigRepo(repoName string) bool {
	return strings.HasSuffix(repoName, "-agent-config") || repoName == "qits-agent-config"
}

// everywhereOf computes the least-advanced delivery step across the
// repositories of rows that still ship the branch (leaving out agent-config
// and WITHDRAWN rows, Java qits-1736 / qits-1737).
func everywhereOf(rows []store.BranchDelivery) *string {
	rank := -1
	for _, row := range rows {
		if row.Step == DeliveryWithdrawn || isAgentConfigRepo(row.RepoName) {
			continue
		}
		var r int
		switch row.Step {
		case DeliveryPushed:
			r = 0
		case DeliveryJoined, DeliveryMoved, DeliveryFailed, DeliveryConflicted:
			r = 1
		case DeliveryReleased:
			r = 2
		case DeliveryLive:
			r = 3
		default:
			r = 1
		}
		if rank < 0 || r < rank {
			rank = r
		}
	}
	switch rank {
	case 0:
		return ptr(DeliveryPushed)
	case 1:
		return ptr(DeliveryJoined)
	case 2:
		return ptr(DeliveryReleased)
	case 3:
		return ptr(DeliveryLive)
	default:
		return nil
	}
}

type deliveryUpdate struct {
	Branch              string
	Step                string
	FoldSha             *string
	FoldAttempt         *string
	PreviousQualifiedID *string
	Failure             *string
	RunID               *string
	Version             *string
	AddedBy             *string
	At                  time.Time
}

// recordDelivery writes one tracked branch's delivery step in q and queues
// BranchDeliveryChanged on box if the branch moved to a new position. Errors
// are logged as warnings so the ledger never blocks the release flow (matching
// Java BranchDeliveries).
func (s *Service) recordDelivery(ctx context.Context, q *store.Queries, r store.ReleaseRequest, u deliveryUpdate, box *outbox) {
	if !trackedBranch(u.Branch, r.MainBranch) {
		return
	}
	at := u.At
	if at.IsZero() {
		at = now()
	}
	prev, err := q.GetBranchDelivery(ctx, store.GetBranchDeliveryParams{RepoID: r.RepoID, Branch: u.Branch})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		s.log().Warn("branch delivery read failed", "repo", r.RepoID, "branch", u.Branch, "error", err)
		return
	}
	if err == nil && prev.Step == u.Step && text(prev.RequestID) == r.ID &&
		text(prev.FoldSha) == text(u.FoldSha) && text(prev.FoldAttempt) == text(u.FoldAttempt) &&
		text(prev.Version) == text(u.Version) {
		return
	}
	repoName := text(r.RepoName)
	if repoName == "" {
		repoName = r.RepoID
	}
	if err := q.UpsertBranchDelivery(ctx, store.UpsertBranchDeliveryParams{
		ProjectID:   r.ProjectID,
		ProjectSlug: r.ProjectSlug,
		RepoID:      r.RepoID,
		RepoName:    repoName,
		Branch:      u.Branch,
		Step:        u.Step,
		RequestID:   ptr(r.ID),
		QualifiedID: ptr(r.QualifiedID),
		FoldSha:     u.FoldSha,
		FoldAttempt: u.FoldAttempt,
		RunID:       u.RunID,
		Version:     u.Version,
		ChangedAt:   at,
	}); err != nil {
		s.log().Warn("branch delivery write failed", "repo", r.RepoID, "branch", u.Branch, "step", u.Step, "error", err)
		return
	}
	// The rows of every project, as the read without a project (qits-5074).
	rows, err := q.ListBranchDeliveriesByBranch(ctx, u.Branch)
	if err != nil {
		s.log().Warn("branch delivery everywhere read failed", "branch", u.Branch, "error", err)
		return
	}
	ev := events.BranchDeliveryChanged{
		ProjectID:           events.IDUnnamed(r.ProjectID, text(r.ProjectSlug)),
		ProjectSlug:         text(r.ProjectSlug),
		Repository:          repoName,
		Branch:              u.Branch,
		QualifiedID:         r.QualifiedID,
		FoldSha:             u.FoldSha,
		FoldAttempt:         u.FoldAttempt,
		Step:                u.Step,
		PreviousQualifiedID: u.PreviousQualifiedID,
		Failure:             u.Failure,
		RunID:               u.RunID,
		Version:             u.Version,
		Everywhere:          everywhereOf(rows),
		ChangedAt:           events.Instant(at),
		AddedBy:             u.AddedBy,
	}
	box.add(func(ctx context.Context) { _ = s.Events.Publish(ctx, events.NameBranchDeliveryChanged, at, ev) })
}

// recordDeliveryForState updates branch_delivery for every tracked source of r
// when r moves from previous to r.State.
func (s *Service) recordDeliveryForState(ctx context.Context, q *store.Queries, r store.ReleaseRequest, previous string, sources []store.ReleaseRequestSource, box *outbox) {
	at := r.UpdatedAt
	if at.IsZero() {
		at = now()
	}
	switch r.State {
	case Conflicted:
		attempt := foldAttemptKey(r.Conflict, r.Detail)
		for _, src := range sources {
			s.recordDelivery(ctx, q, r, deliveryUpdate{
				Branch: src.Branch, Step: DeliveryConflicted, FoldSha: r.MergedSha, FoldAttempt: attempt, At: at,
			}, box)
		}
	case SourceMissing:
		attempt := ptr("missing:" + text(r.Detail))
		for _, src := range sources {
			s.recordDelivery(ctx, q, r, deliveryUpdate{
				Branch: src.Branch, Step: DeliveryFailed, FoldSha: r.MergedSha, FoldAttempt: attempt,
				Failure: ptr(DeliveryFailureFold), At: at,
			}, box)
		}
	case Rejected:
		failure := DeliveryFailureCI
		if strings.Contains(strings.ToLower(text(r.Detail)), "automation") {
			failure = DeliveryFailureAutomation
		}
		for _, src := range sources {
			s.recordDelivery(ctx, q, r, deliveryUpdate{
				Branch: src.Branch, Step: DeliveryFailed, FoldSha: r.MergedSha, Failure: ptr(failure), At: at,
			}, box)
		}
	case Failed:
		failure := DeliveryFailureRelease
		var version *string
		if r.Version != nil {
			version = r.Version
			if strings.Contains(strings.ToLower(text(r.Detail)), "deployment") {
				failure = DeliveryFailureDeployment
			} else {
				failure = DeliveryFailurePublish
			}
		}
		for _, src := range sources {
			if !trackedBranch(src.Branch, r.MainBranch) {
				continue
			}
			if r.Version != nil {
				if prev, err := q.GetBranchDelivery(ctx, store.GetBranchDeliveryParams{RepoID: r.RepoID, Branch: src.Branch}); err == nil && prev.RequestID != nil && *prev.RequestID != r.ID {
					continue
				}
			}
			s.recordDelivery(ctx, q, r, deliveryUpdate{
				Branch: src.Branch, Step: DeliveryFailed, FoldSha: r.MergedSha, Failure: ptr(failure), Version: version, At: at,
			}, box)
		}
	case Pending, Folded, Ready:
		// Resuming from FAILED or CONFLICTED puts affected rows back to JOINED
		// (without addedBy) so waits don't misfire on stale failures (qits-1719).
		if previous == Rejected || previous == Failed || previous == Conflicted || previous == SourceMissing {
			for _, src := range sources {
				s.recordDelivery(ctx, q, r, deliveryUpdate{
					Branch: src.Branch, Step: DeliveryJoined, FoldSha: r.MergedSha, At: at,
				}, box)
			}
		}
	case Withdrawn, Obsolete:
		for _, src := range sources {
			if !trackedBranch(src.Branch, r.MainBranch) {
				continue
			}
			if prev, err := q.GetBranchDelivery(ctx, store.GetBranchDeliveryParams{RepoID: r.RepoID, Branch: src.Branch}); err == nil && prev.RequestID != nil && *prev.RequestID != r.ID {
				// Another request already owns this branch's delivery row
				// (e.g. a successor superseding or replacing a red RELEASED request).
				continue
			}
			s.recordDelivery(ctx, q, r, deliveryUpdate{
				Branch: src.Branch, Step: DeliveryWithdrawn, FoldSha: r.MergedSha, At: at,
			}, box)
		}
	case Released:
		for _, src := range sources {
			s.recordDelivery(ctx, q, r, deliveryUpdate{
				Branch: src.Branch, Step: DeliveryReleased, FoldSha: r.MergedSha, Version: r.Version, At: at,
			}, box)
		}
	case Finalized:
		for _, src := range sources {
			s.recordDelivery(ctx, q, r, deliveryUpdate{
				Branch: src.Branch, Step: DeliveryLive, FoldSha: r.MergedSha, Version: r.Version, At: at,
			}, box)
		}
	}
}

// recordDeliveryGateFailure records a post-release PUBLISH or DEPLOYMENT gate
// failure for every tracked source of r (Java qits-1796).
func (s *Service) recordDeliveryGateFailure(ctx context.Context, r store.ReleaseRequest, version, failure string) {
	q := s.queries()
	sources, err := q.ListSources(ctx, r.ID)
	if err != nil {
		return
	}
	var box outbox
	at := now()
	for _, src := range sources {
		if !trackedBranch(src.Branch, r.MainBranch) {
			continue
		}
		if prev, err := q.GetBranchDelivery(ctx, store.GetBranchDeliveryParams{RepoID: r.RepoID, Branch: src.Branch}); err == nil && prev.RequestID != nil && *prev.RequestID != r.ID {
			continue
		}
		s.recordDelivery(ctx, q, r, deliveryUpdate{
			Branch: src.Branch, Step: DeliveryFailed, FoldSha: r.MergedSha, Failure: ptr(failure), Version: ptr(version), At: at,
		}, &box)
	}
	box.send(ctx)
}

// recordBranchPushed writes a ledger-only PUSHED row when a tracked branch is
// pushed to a repository with no active delivery row (or a WITHDRAWN row).
// Never announces BranchDeliveryChanged (matching Java BranchDeliveries.pushed).
//
// It fails when a service or the database could not be read, so that the push
// is offered again: qits-projects closes a ticket when the ledger names no
// branch of it that is left (qits-5428). A repository that is gone, or of no
// known project, has no row.
func (s *Service) recordBranchPushed(ctx context.Context, repoID, branch string) error {
	if s.Githost == nil || releaseBranch(branch) || strings.HasPrefix(branch, "maintenance/") {
		return nil
	}
	q := s.queries()
	if err := q.SetBranchGivenUp(ctx, store.SetBranchGivenUpParams{RepoID: repoID, Branch: branch}); err != nil {
		return err
	}
	if err := q.SetBranchDeletedCommit(ctx, store.SetBranchDeletedCommitParams{RepoID: repoID, Branch: branch}); err != nil {
		return err
	}
	prev, err := q.GetBranchDelivery(ctx, store.GetBranchDeliveryParams{RepoID: repoID, Branch: branch})
	if err == nil && prev.Step != DeliveryWithdrawn {
		return nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	repo, err := s.Githost.Repository(ctx, repoID)
	if errors.Is(err, githost.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("the pushed branch %s of %s is not recorded: %w", branch, repoID, err)
	}
	mainBranch := text(repo.MainBranch)
	if mainBranch == "" {
		mainBranch = "main"
	}
	if !trackedBranch(branch, mainBranch) {
		return nil
	}
	of, err := s.projectOf(ctx, repo)
	var refused *Problem
	if err != nil && (!errors.As(err, &refused) || refused.Status == http.StatusServiceUnavailable) {
		return fmt.Errorf("the pushed branch %s of %s is not recorded: %w", branch, nameOf(repo), err)
	}
	if err != nil {
		s.log().Warn("a pushed branch is not recorded: its project is not known", "repository", nameOf(repo), "branch", branch, "error", err)
		return nil
	}
	repoName := text(repo.Name)
	if repoName == "" {
		repoName = repoID
	}
	var slug *string
	if repo.ProjectSlug != "" {
		slug = ptr(repo.ProjectSlug)
	}
	return q.UpsertBranchDelivery(ctx, store.UpsertBranchDeliveryParams{
		ProjectID:   of.ProjectID,
		ProjectSlug: slug,
		RepoID:      repo.ID,
		RepoName:    repoName,
		Branch:      branch,
		Step:        DeliveryPushed,
		ChangedAt:   now(),
	})
}

// recordBranchGivenUp notes on the branch's delivery that it was given up, when
// the githost keeps commit, the one the deleted branch stood at (qits-5458).
// The event does not tell such a deletion from another. The step stays, as
// others decide by it: qits-projects closes a ticket, and a wait ends, by it.
//
// It fails when the githost or the database could not be read, so that the
// deletion is offered again.
func (s *Service) recordBranchGivenUp(ctx context.Context, repoID, branch, commit string) error {
	if s.Githost == nil || commit == "" {
		return nil
	}
	q := s.queries()
	row, err := q.GetBranchDelivery(ctx, store.GetBranchDeliveryParams{RepoID: repoID, Branch: branch})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// A release deletes the branch it carried. Its commit may be kept from
	// before: the branch was given up once, taken back and then released.
	if row.RequestID != nil && row.Step != DeliveryPushed && row.Step != DeliveryWithdrawn {
		sources, err := q.ListSources(ctx, *row.RequestID)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(sources, func(src store.ReleaseRequestSource) bool {
			return src.Branch == branch && text(src.HeadSha) == commit
		}) {
			return nil
		}
	}
	kept, err := s.Githost.KeepsGivenUp(ctx, repoID, branch, commit)
	if errors.Is(err, githost.ErrRefused) {
		s.log().Warn("a deleted branch is not looked up at the githost", "repo", repoID, "branch", branch, "error", err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("whether the deleted branch %s of %s was given up is not known: %w", branch, repoID, err)
	}
	if !kept {
		return nil
	}
	return q.SetBranchGivenUp(ctx, store.SetBranchGivenUpParams{RepoID: repoID, Branch: branch, GivenUpCommit: &commit})
}

func foldAttemptKey(conflict []byte, detail *string) *string {
	h := sha256.New()
	if len(conflict) > 0 {
		h.Write(conflict)
	} else {
		h.Write([]byte(text(detail)))
	}
	sum := hex.EncodeToString(h.Sum(nil))
	return ptr(sum[:16])
}

// BranchDeliveries reads where branch stands in each repository of project,
// or of every project when it is "" (GET /release/api/branch-deliveries, Java
// BranchDeliveriesController). repository narrows the rows, never everywhere.
func (s *Service) BranchDeliveries(ctx context.Context, branch, repository, project string) (BranchDeliveriesView, error) {
	branch = strings.TrimSpace(branch)
	repository = strings.TrimSpace(repository)
	project = strings.TrimSpace(project)
	if branch == "" {
		return BranchDeliveriesView{}, refuse(http.StatusBadRequest, "branch is required.")
	}
	q := s.queries()
	var rows []store.BranchDelivery
	var err error
	if project != "" {
		rows, err = q.ListBranchDeliveriesByProjectAndBranch(ctx, store.ListBranchDeliveriesByProjectAndBranchParams{
			Branch:    branch,
			ProjectID: project,
		})
	} else {
		rows, err = q.ListBranchDeliveriesByBranch(ctx, branch)
	}
	if err != nil {
		return BranchDeliveriesView{}, err
	}
	everywhere := everywhereOf(rows)
	out := make([]BranchDeliveryRow, 0, len(rows))
	for _, row := range rows {
		if repository != "" && row.RepoID != repository && row.RepoName != repository {
			continue
		}
		out = append(out, BranchDeliveryRow{
			ProjectSlug: row.ProjectSlug,
			Repository:  row.RepoName,
			Step:        row.Step,
			QualifiedID: row.QualifiedID,
			FoldSha:     row.FoldSha,
			RunID:       row.RunID,
			Version:     row.Version,
			ChangedAt:   events.Raw(row.ChangedAt),
			// The step stays, so this says it beside the step.
			GivenUpCommit: row.GivenUpCommit,
			DeletedCommit: row.DeletedCommit,
		})
	}
	return BranchDeliveriesView{
		Branch:     branch,
		Everywhere: everywhere,
		Deliveries: out,
	}, nil
}

// BranchFamily reads where branch and every <branch>-<suffix> stand, in each
// repository of every project (GET /release/api/branch-deliveries/family).
// qits-projects finds a work item's branches in other projects by it
// (qits-5428).
func (s *Service) BranchFamily(ctx context.Context, branch string) (apigen.BranchFamily, error) {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return apigen.BranchFamily{}, refuse(http.StatusBadRequest, "branch is required.")
	}
	rows, err := s.queries().ListBranchDeliveriesOfFamily(ctx, branch)
	if err != nil {
		return apigen.BranchFamily{}, err
	}
	out := apigen.BranchFamily{Branch: branch, Deliveries: make([]apigen.FamilyDelivery, 0, len(rows))}
	for _, row := range rows {
		out.Deliveries = append(out.Deliveries, apigen.FamilyDelivery{ProjectID: row.ProjectID, ProjectSlug: row.ProjectSlug,
			Repository: row.RepoName, Branch: row.Branch, Step: row.Step, QualifiedID: row.QualifiedID})
	}
	return out, nil
}

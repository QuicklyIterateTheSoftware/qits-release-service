package requests

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/ids"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/projects"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The outcomes of putting a branch on a request.
const (
	Created = "CREATED"
	Joined  = "JOINED"
	Present = "PRESENT"
)

// Placement says where a branch landed and why.
type Placement = apigen.PlacementDto

// Asked is a request and where the branch landed in it.
type Asked struct {
	Request   View
	Placement Placement
}

// Moved is the request a source left and the one it joined.
type Moved struct {
	From View
	To   View
}

// NoShortSlug is the code of the 409 for a repository with no short slug.
const NoShortSlug = "NO_SHORT_SLUG"

// RepositoryArchived is the code of the 409 for an archived repository.
const RepositoryArchived = "REPOSITORY_ARCHIVED"

func archived(repo githost.Repository) *Problem {
	return &Problem{
		Status:  http.StatusConflict,
		Code:    RepositoryArchived,
		Message: fmt.Sprintf("Repository %s is archived; it cannot open or accept release requests.", nameOf(repo)),
	}
}

// repository reads the githost row of repoID: 404 when there is none, 503
// when the githost cannot be read.
func (s *Service) repository(ctx context.Context, repoID string) (githost.Repository, error) {
	repo, err := s.Githost.Repository(ctx, repoID)
	if errors.Is(err, githost.ErrNotFound) {
		return repo, refuse(http.StatusNotFound, "Repository not found: %s", repoID)
	}
	if err != nil {
		return repo, fmt.Errorf("%w: %v", ErrGithost, err)
	}
	return repo, nil
}

// Open puts a branch on the repository's active request, opening one when
// there is none. Past the feature freeze the branch goes into the request
// queued behind the active one. A branch already on an open request answers
// that request. main is a source of every request, so naming main asks for
// a main-only request.
func (s *Service) Open(ctx context.Context, repoID, rawBranch, rawPriority string, c Caller) (Asked, error) {
	return s.open(ctx, repoID, rawBranch, rawPriority, c, false, nil)
}

// OpenAutomatic is Open for a request the platform opens by itself, with
// nobody asking for it (qits-5142). Only the platform (qits:system) may say
// so, and it has to: its role alone does not mean it, since it also opens
// requests that somebody asked for.
func (s *Service) OpenAutomatic(ctx context.Context, repoID, rawBranch, rawPriority string, c Caller) (Asked, error) {
	if !c.has(roleSystem) {
		return Asked{}, refuse(http.StatusForbidden, "Only the platform (qits:system) opens an automatic release request.")
	}
	return s.open(ctx, repoID, rawBranch, rawPriority, c, true, nil)
}

// created runs in the transaction that creates a request, before anything
// else can read it: the request and what it is created with become visible
// at one commit.
type created func(ctx context.Context, q *store.Queries, requestID string) error

// open is Open; automatic says that nobody asked for it; created, when set,
// runs in the transaction of a request the branch creates.
func (s *Service) open(ctx context.Context, repoID, rawBranch, rawPriority string, c Caller, automatic bool, onCreate created) (Asked, error) {
	if err := c.early(ruleOpen); err != nil {
		return Asked{}, err
	}
	branch, err := branchName(rawBranch)
	if err != nil {
		return Asked{}, err
	}
	priority, err := priorityOf(rawPriority)
	if err != nil {
		return Asked{}, err
	}
	repo, err := s.repository(ctx, repoID)
	if err != nil {
		return Asked{}, err
	}
	of, err := s.projectOf(ctx, repo)
	if err != nil {
		return Asked{}, err
	}
	if err := c.admit(ruleOpen, of.ProjectID, branch, besides(repo.Main(), branch)...); err != nil {
		return Asked{}, err
	}
	if repo.Archived {
		return Asked{}, archived(repo)
	}
	if repo.ShortSlug == nil || *repo.ShortSlug == "" {
		return Asked{}, &Problem{Status: http.StatusConflict, Code: NoShortSlug, Message: fmt.Sprintf(
			"Repository %s has no short slug yet, so its requests have no name. Set one in the githost "+
				"(PUT /githost/api/repository-records/%s/short-slug), then ask again.", nameOf(repo), repo.ID)}
	}
	settings := s.readRepoSettings(ctx, of.Repository)
	freeze := s.freezeFrom(ctx, of, settings)
	hold := manualDeployFrom(settings)
	main := repo.Main()
	feature := counts(branch, main)
	liveRed := s.liveRedDeployments(ctx, repo.ID, "")

	var target string
	var placement Placement
	var box outbox
	err = s.tx(ctx, repo.ID, func(q *store.Queries) error {
		if err := q.SetFreeze(ctx, store.SetFreezeParams{RepoID: repo.ID, FreezeThreshold: int32(freeze.Threshold), FreezeSource: freeze.Source}); err != nil {
			return err
		}
		present, err := q.OpenRequestsOfBranch(ctx, store.OpenRequestsOfBranchParams{RepoID: repo.ID, Branch: branch, States: OpenStates})
		if err != nil {
			return err
		}
		if len(present) > 0 {
			r := present[0]
			target = r.ID
			if priority != "" {
				if err := q.SetSourcePriority(ctx, store.SetSourcePriorityParams{RequestID: r.ID, Branch: branch, Priority: priority}); err != nil {
					return err
				}
			}
			placement = Placement{Outcome: Present, Queued: r.QueuedBehind != nil, Detail: fmt.Sprintf("%s is already a source of %s; nothing was added", branch, r.QualifiedID)}
			return s.participate(ctx, q, r.ID, c.who(), automatic)
		}
		// A queue left waiting for a request that concluded is promoted
		// first, so a new branch never opens a request past it.
		if _, err := s.promote(ctx, q, repo.ID, &box); err != nil {
			return err
		}
		rows, err := q.ListRequestsInStates(ctx, store.ListRequestsInStatesParams{RepoID: repo.ID, States: OpenStates})
		if err != nil {
			return err
		}
		active := activeOf(rows)
		if active == nil {
			r, err := s.mint(ctx, q, of, nil, c.who(), automatic, hold, &box)
			if err != nil {
				return err
			}
			target = r.ID
			placement = Placement{Outcome: Created, Queued: false, Detail: fmt.Sprintf("%s opened %s, the repository's active release request", branch, r.QualifiedID)}
			if err := s.addSource(ctx, q, r, branch, priority, c.who(), feature, false, &box); err != nil {
				return err
			}
			if err := s.obsoleteRed(ctx, q, r, liveRed, &box); err != nil {
				return err
			}
			return onCreate.run(ctx, q, r.ID)
		}
		counted, err := q.CountFeatures(ctx, active.ID)
		if err != nil {
			return err
		}
		if !freeze.freezes(int(counted)) {
			target = active.ID
			plus := int(counted)
			if feature {
				plus++
			}
			state := "the feature freeze is off"
			if freeze.Threshold > 0 {
				state = fmt.Sprintf("%d of %d counted branches", plus, freeze.Threshold)
			}
			placement = Placement{Outcome: Joined, Queued: false, Detail: fmt.Sprintf("%s joined %s, the active release request (%s)", branch, active.QualifiedID, state)}
			if err := s.addSource(ctx, q, *active, branch, priority, c.who(), feature, false, &box); err != nil {
				return err
			}
			return s.participate(ctx, q, active.ID, c.who(), automatic)
		}
		frozen := fmt.Sprintf("%s is frozen at %d of %d counted branches", active.QualifiedID, counted, freeze.Threshold)
		for _, r := range rows {
			if r.QueuedBehind != nil && *r.QueuedBehind == active.ID {
				target = r.ID
				placement = Placement{Outcome: Joined, Queued: true, Detail: fmt.Sprintf("%s; %s joined %s, queued behind it", frozen, branch, r.QualifiedID)}
				if err := s.addSource(ctx, q, r, branch, priority, c.who(), feature, false, &box); err != nil {
					return err
				}
				return s.participate(ctx, q, r.ID, c.who(), automatic)
			}
		}
		r, err := s.mint(ctx, q, of, &active.ID, c.who(), automatic, hold, &box)
		if err != nil {
			return err
		}
		target = r.ID
		placement = Placement{Outcome: Created, Queued: true, Detail: fmt.Sprintf("%s; %s opened %s, queued behind it", frozen, branch, r.QualifiedID)}
		if err := s.addSource(ctx, q, r, branch, priority, c.who(), feature, false, &box); err != nil {
			return err
		}
		return onCreate.run(ctx, q, r.ID)
	})
	if err != nil {
		return Asked{}, err
	}
	box.send(ctx)
	s.foldUntilSettled(ctx, target)
	if s.opened != nil {
		s.opened(ctx, target)
	}
	view, err := s.view(ctx, target)
	return Asked{view, placement}, err
}

func (f created) run(ctx context.Context, q *store.Queries, requestID string) error {
	if f == nil {
		return nil
	}
	return f(ctx, q, requestID)
}

// Join puts a branch on the named request. A frozen request takes it all the
// same: naming the request is the way past the freeze.
func (s *Service) Join(ctx context.Context, repoID, ref, rawBranch, rawPriority string, c Caller) (Asked, error) {
	if err := c.early(ruleJoin); err != nil {
		return Asked{}, err
	}
	branch, err := branchName(rawBranch)
	if err != nil {
		return Asked{}, err
	}
	priority, err := priorityOf(rawPriority)
	if err != nil {
		return Asked{}, err
	}
	r, err := resolve(ctx, s.queries(), repoID, ref)
	if err != nil {
		return Asked{}, err
	}
	if err := c.admit(ruleJoin, r.ProjectID, branch, besides(r.MainBranch, branch)...); err != nil {
		return Asked{}, err
	}
	repo, err := s.repository(ctx, r.RepoID)
	if err != nil {
		return Asked{}, err
	}
	if repo.Archived {
		return Asked{}, archived(repo)
	}
	freeze := s.freezeOf(ctx, repositoryOf(r))
	feature := counts(branch, r.MainBranch)
	var placement Placement
	var box outbox
	err = s.act(ctx, r, c, func(q *store.Queries) error {
		if err := q.SetFreeze(ctx, store.SetFreezeParams{RepoID: r.RepoID, FreezeThreshold: int32(freeze.Threshold), FreezeSource: freeze.Source}); err != nil {
			return err
		}
		r, err = q.GetRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		if !isOpen(r) {
			return s.closed(ctx, q, r, "nothing joins it")
		}
		if _, err := q.GetSource(ctx, store.GetSourceParams{RequestID: r.ID, Branch: branch}); err == nil {
			if priority != "" {
				if err := q.SetSourcePriority(ctx, store.SetSourcePriorityParams{RequestID: r.ID, Branch: branch, Priority: priority}); err != nil {
					return err
				}
			}
			placement = Placement{Outcome: Present, Queued: r.QueuedBehind != nil, Detail: fmt.Sprintf("%s is already a source of %s; nothing was added", branch, r.QualifiedID)}
			return s.participate(ctx, q, r.ID, c.who(), false)
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		elsewhere, err := q.OpenRequestsOfBranch(ctx, store.OpenRequestsOfBranchParams{RepoID: r.RepoID, Branch: branch, States: OpenStates})
		if err != nil {
			return err
		}
		if len(elsewhere) > 0 {
			return refuse(http.StatusConflict, "%s is already a source of %s; move it from there with …/sources/move.", branch, elsewhere[0].QualifiedID)
		}
		counted, err := q.CountFeatures(ctx, r.ID)
		if err != nil {
			return err
		}
		explicit := r.QueuedBehind == nil && freeze.freezes(int(counted))
		placement = Placement{Outcome: Joined, Queued: r.QueuedBehind != nil, Detail: fmt.Sprintf("%s joined %s", branch, r.QualifiedID)}
		if explicit {
			placement.Detail = fmt.Sprintf("%s joined %s explicitly, past its feature freeze: it is frozen at %d of %d counted branches, and a join that names a frozen request is admitted",
				branch, r.QualifiedID, counted, freeze.Threshold)
		}
		if err := s.addSource(ctx, q, r, branch, priority, c.who(), feature, explicit, &box); err != nil {
			return err
		}
		return s.participate(ctx, q, r.ID, c.who(), false)
	})
	if err != nil {
		return Asked{}, err
	}
	box.send(ctx)
	s.foldUntilSettled(ctx, r.ID)
	view, err := s.view(ctx, r.ID)
	return Asked{view, placement}, err
}

// SetPriority restates how urgently one source wants to be released. It
// folds nothing and publishes nothing: the fold has not moved.
func (s *Service) SetPriority(ctx context.Context, repoID, ref, rawBranch, rawPriority string, c Caller) (View, error) {
	branch := strings.TrimPrefix(strings.TrimSpace(rawBranch), "refs/heads/")
	if branch == "" {
		return View{}, refuse(http.StatusBadRequest, "branch is required.")
	}
	if strings.TrimSpace(rawPriority) == "" {
		return View{}, refuse(http.StatusBadRequest, "priority is required.")
	}
	priority, err := priorityOf(rawPriority)
	if err != nil {
		return View{}, err
	}
	r, err := resolve(ctx, s.queries(), repoID, ref)
	if err != nil {
		return View{}, err
	}
	if err := c.admitRequest(ctx, s.queries(), rulePriority, r, branch); err != nil {
		return View{}, err
	}
	err = s.act(ctx, r, c, func(q *store.Queries) error {
		r, err = q.GetRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		if !isOpen(r) {
			return s.closed(ctx, q, r, "its sources do not change any more")
		}
		if _, err := q.GetSource(ctx, store.GetSourceParams{RequestID: r.ID, Branch: branch}); errors.Is(err, pgx.ErrNoRows) {
			return refuse(http.StatusNotFound, "%s has no source %s.", r.QualifiedID, branch)
		} else if err != nil {
			return err
		}
		return q.SetSourcePriority(ctx, store.SetSourcePriorityParams{RequestID: r.ID, Branch: branch, Priority: priority})
	})
	if err != nil {
		return View{}, err
	}
	return s.view(ctx, r.ID)
}

// Move takes one source off an open request and puts it on the request
// queued behind it, opening that one when there is none. The request it
// left folds again without it.
func (s *Service) Move(ctx context.Context, repoID, ref, rawBranch, rawReason string, c Caller) (Moved, error) {
	reason := strings.TrimSpace(rawReason)
	if reason == "" {
		return Moved{}, refuse(http.StatusBadRequest, "reason is required: say why the source moves.")
	}
	branch := strings.TrimPrefix(strings.TrimSpace(rawBranch), "refs/heads/")
	if branch == "" {
		return Moved{}, refuse(http.StatusBadRequest, "branch is required.")
	}
	r, err := resolve(ctx, s.queries(), repoID, ref)
	if err != nil {
		return Moved{}, err
	}
	if err := c.admitRequest(ctx, s.queries(), ruleMove, r, branch); err != nil {
		return Moved{}, err
	}
	live, err := s.repository(ctx, r.RepoID)
	if err != nil {
		return Moved{}, err
	}
	if live.Archived {
		return Moved{}, archived(live)
	}
	repo := repositoryOf(r)
	hold := manualDeployFrom(s.readRepoSettings(ctx, repo.Repository))
	var to string
	var box outbox
	err = s.act(ctx, r, c, func(q *store.Queries) error {
		r, err = q.GetRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		if !isOpen(r) {
			return s.closed(ctx, q, r, "its sources do not move any more")
		}
		if r.State == Queued {
			return refuse(http.StatusConflict, "%s is queued; a source moves only from the active request.", r.QualifiedID)
		}
		src, err := q.GetSource(ctx, store.GetSourceParams{RequestID: r.ID, Branch: branch})
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse(http.StatusNotFound, "%s has no source %s.", r.QualifiedID, branch)
		} else if err != nil {
			return err
		}
		if branch == r.MainBranch {
			return refuse(http.StatusConflict, "%s is a source of every request; it does not move.", branch)
		}
		sources, err := q.ListSources(ctx, r.ID)
		if err != nil {
			return err
		}
		others := 0
		for _, other := range sources {
			if other.Branch != branch && other.Branch != r.MainBranch {
				others++
			}
		}
		if others == 0 {
			return refuse(http.StatusConflict, "%s is the only branch of %s besides %s; withdraw the request instead.", branch, r.QualifiedID, r.MainBranch)
		}
		queued, err := q.ListRequestsQueuedBehind(ctx, store.ListRequestsQueuedBehindParams{QueuedBehind: &r.ID, States: []string{Queued}})
		if err != nil {
			return err
		}
		// Whoever added the branch asked for the next request as much as for
		// this one.
		adder := who{src.AddedBy, src.AddedByAgentID}
		automatic, err := automaticOn(ctx, q, r.ID, src.AddedBy)
		if err != nil {
			return err
		}
		minted := len(queued) == 0
		var next store.ReleaseRequest
		if minted {
			repo.ShortSlug = &r.ShortSlug
			if next, err = s.mint(ctx, q, repo, &r.ID, adder, automatic, hold, &box); err != nil {
				return err
			}
		} else {
			next = queued[0]
		}
		to = next.ID
		if err := q.InsertSource(ctx, store.InsertSourceParams{
			RequestID: next.ID, Branch: branch, Priority: src.Priority, AddedBy: src.AddedBy, AddedByAgentID: src.AddedByAgentID,
			AddedAt: src.AddedAt, Feature: src.Feature, ExplicitJoin: false,
		}); err != nil {
			return err
		}
		if err := q.DeleteSource(ctx, store.DeleteSourceParams{RequestID: r.ID, Branch: branch}); err != nil {
			return err
		}
		if err := s.participate(ctx, q, next.ID, adder, automatic); err != nil {
			return err
		}
		at := now()
		if err := q.InsertMove(ctx, store.InsertMoveParams{
			Branch: branch, FromRequest: r.ID, ToRequest: next.ID, Minted: minted, MovedBy: c.principal(), MovedByAgentID: c.agentID(), Reason: reason, MovedAt: at,
		}); err != nil {
			return err
		}
		if err := s.sourcesChanged(ctx, q, r, &box); err != nil {
			return err
		}
		s.recordDelivery(ctx, q, next, deliveryUpdate{
			Branch: branch, Step: DeliveryMoved, FoldSha: next.MergedSha,
			PreviousQualifiedID: ptr(r.QualifiedID), At: at,
		}, &box)
		moved := events.SourceMoved{
			ProjectID: events.IDUnnamed(r.ProjectID, text(r.ProjectSlug)), ProjectSlug: text(r.ProjectSlug), RepoName: r.RepoName, Branch: branch,
			FromQualifiedID: r.QualifiedID, ToQualifiedID: next.QualifiedID,
			Minted: minted, MovedBy: c.Principal, Reason: reason, MovedAt: events.Instant(at),
		}
		box.add(func(ctx context.Context) { _ = s.Events.Publish(ctx, events.NameSourceMoved, at, moved) })
		return nil
	})
	if err != nil {
		return Moved{}, err
	}
	box.send(ctx)
	s.foldUntilSettled(ctx, r.ID)
	from, err := s.view(ctx, r.ID)
	if err != nil {
		return Moved{}, err
	}
	next, err := s.view(ctx, to)
	return Moved{from, next}, err
}

// Withdraw ends an open request, or (for a person or an admin agent) a RELEASED request whose
// deployment is not settled (deploymentSettled). The request queued behind
// it, if any, becomes the active one and folds, and any waiting release is
// kicked.
func (s *Service) Withdraw(ctx context.Context, repoID, ref, reason string, c Caller) (View, error) {
	r, err := resolve(ctx, s.queries(), repoID, ref)
	if err != nil {
		return View{}, err
	}
	detail := strings.TrimSpace(reason)
	if detail == "" {
		detail = "Withdrawn"
		if c.Principal != "" {
			detail = "Withdrawn by " + c.Principal
		}
	}
	var activated []string
	var kick bool
	var box outbox
	err = s.act(ctx, r, c, func(q *store.Queries) error {
		r, err = q.GetRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		// Admitted under the lock: the rule reads the request's branches,
		// and no other may join between the check and the end.
		if err := c.admitRequest(ctx, q, ruleWithdraw, r, ""); err != nil {
			return err
		}
		switch {
		case isOpen(r):
		case (r.State == Released || taggedFailed(r)) && c.Admin():
			rel, err := currentRelease(ctx, q, r)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if err == nil {
				if rel.Stage == StageFinalized || rel.Stage == StageMerging || deploymentSettled(rel) {
					return s.closed(ctx, q, r, "a release that is past its deployment cannot be withdrawn")
				}
				if rel.Stage != StageSuperseded && rel.Stage != StageFailed {
					from := rel.Stage
					rel.Stage, rel.Detail, rel.DueAt = StageSuperseded, ptr(clip(detail)), nil
					if err := s.saveRelease(ctx, q, from, rel); err != nil {
						return err
					}
				}
			}
			kick = true
		default:
			return s.closed(ctx, q, r, "only an open request can be withdrawn")
		}
		activated, err = s.end(ctx, q, r, detail, &box)
		return err
	})
	if err != nil {
		return View{}, err
	}
	box.send(ctx)
	for _, id := range activated {
		s.foldUntilSettled(ctx, id)
	}
	if kick {
		// A given reason is all the request keeps, and this one was tagged.
		s.log().Info("a tagged release was withdrawn", "request", r.QualifiedID, "by", c.AdminName())
		s.Kick()
	}
	return s.view(ctx, r.ID)
}

// end withdraws r; save promotes the request queued behind it. It answers
// the ids of the promoted ones, which owe a fold.
func (s *Service) end(ctx context.Context, q *store.Queries, r store.ReleaseRequest, detail string, box *outbox) ([]string, error) {
	queued, err := q.ListRequestsQueuedBehind(ctx, store.ListRequestsQueuedBehindParams{QueuedBehind: &r.ID, States: []string{Queued}})
	if err != nil {
		return nil, err
	}
	after := r
	after.State, after.Detail = Withdrawn, &detail
	if err := s.save(ctx, q, r, after, box); err != nil {
		return nil, err
	}
	if len(queued) == 0 {
		return nil, nil
	}
	return []string{queued[0].ID}, nil
}

// concluded is called on every write of a request's state: a request
// that is no longer open frees the repository's active slot, and the
// request queued behind it is promoted at once (qits-3770). It runs on
// every such write, RELEASED, FINALIZED, OBSOLETE and WITHDRAWN alike, and
// is idempotent: promote acts only on a queue that waits for nothing.
func (s *Service) concluded(ctx context.Context, q *store.Queries, after store.ReleaseRequest, box *outbox) error {
	if open(after.State) {
		return nil
	}
	promoted, err := s.promote(ctx, q, after.RepoID, box)
	if err == nil && len(promoted) > 0 {
		box.add(func(context.Context) { s.Kick() })
	}
	return err
}

// promote activates, in repoID under its lock, every queued request whose
// predecessor is gone or no longer open: the oldest one queued behind it
// becomes PENDING and owes its first fold, and any other queued behind the
// same predecessor queues behind that one instead. It answers the ids of
// the promoted requests. A repository whose queue waits on an open request
// is left as it is.
func (s *Service) promote(ctx context.Context, q *store.Queries, repoID string, box *outbox) ([]string, error) {
	rows, err := q.ListRequestsInStates(ctx, store.ListRequestsInStatesParams{RepoID: repoID, States: OpenStates})
	if err != nil {
		return nil, err
	}
	live := map[string]bool{}
	for _, r := range rows {
		if isOpen(r) {
			live[r.ID] = true
		}
	}
	heads := map[string]string{} // concluded predecessor -> the request promoted in its place
	var promoted []string
	for _, r := range rows {
		if r.State != Queued {
			continue
		}
		behind := ""
		if r.QueuedBehind != nil {
			behind = *r.QueuedBehind
		}
		if live[behind] {
			continue
		}
		after := r
		if head, ok := heads[behind]; ok {
			after.QueuedBehind = &head
			if err := s.save(ctx, q, r, after, box); err != nil {
				return nil, err
			}
			continue
		}
		after.State, after.QueuedBehind, after.Detail = Pending, nil, nil
		if err := s.save(ctx, q, r, after, box); err != nil {
			return nil, err
		}
		if err := q.OweFold(ctx, r.ID); err != nil {
			return nil, err
		}
		heads[behind] = r.ID
		promoted = append(promoted, r.ID)
	}
	return promoted, nil
}

// PromoteStranded promotes, repository by repository under its lock, every
// queued request whose predecessor concluded without promoting it: the
// start-up and every folder round repair what a lost write left behind.
func (s *Service) PromoteStranded(ctx context.Context) error {
	repos, err := s.queries().ListReposWithStrandedQueue(ctx, OpenStates)
	if err != nil {
		return err
	}
	for _, repoID := range repos {
		var box outbox
		var promoted []string
		err := s.tx(ctx, repoID, func(q *store.Queries) error {
			promoted, err = s.promote(ctx, q, repoID, &box)
			return err
		})
		if err != nil {
			return err
		}
		box.send(ctx)
		for _, id := range promoted {
			s.log().Info("a queued request whose predecessor concluded is promoted", "request", id, "repository", repoID)
		}
	}
	return nil
}

// closed is the 409 for a request that is no longer open, naming the
// repository's next open request.
func (s *Service) closed(ctx context.Context, q *store.Queries, r store.ReleaseRequest, why string) error {
	msg := fmt.Sprintf("%s is %s; %s.", r.QualifiedID, r.State, why)
	rows, err := q.ListRequestsInStates(ctx, store.ListRequestsInStatesParams{RepoID: r.RepoID, States: OpenStates})
	if err == nil {
		if active := activeOf(rows); active != nil {
			msg += fmt.Sprintf(" The repository's open request is %s.", active.QualifiedID)
		}
	}
	return refuse(http.StatusConflict, "%s", msg)
}

// mint opens a request with main as its one source. queuedBehind makes it
// a queued one; else it is pending and owes its first fold. automatic says
// that by opens it for the platform, with nobody asking. hold applies the
// repository's manual-deploy setting from main atomically on creation.
func (s *Service) mint(ctx context.Context, q *store.Queries, repo ownedRepository, queuedBehind *string, by who, automatic bool, hold initialDeployHold, box *outbox) (store.ReleaseRequest, error) {
	n, err := q.NextNumber(ctx, repo.ID)
	if err != nil {
		return store.ReleaseRequest{}, err
	}
	qid := fmt.Sprintf("%s-rr-%d", *repo.ShortSlug, n)
	at := now()
	state := Pending
	if queuedBehind != nil {
		state = Queued
	}
	var slug *string
	if repo.ProjectSlug != "" {
		slug = &repo.ProjectSlug
	}
	p := store.InsertRequestParams{
		ID: ids.New().String(), RepoID: repo.ID, ProjectID: repo.ProjectID, ProjectSlug: slug, RepoName: repo.Name,
		ShortSlug: *repo.ShortSlug, Number: n, QualifiedID: qid, FoldBranch: "rel/" + qid + "/fold",
		MainBranch: repo.Main(), State: state, QueuedBehind: queuedBehind, CreatedAt: at,
	}
	if hold.on {
		if hold.problem != nil {
			msg := "invalid manual-deploy in release-requests.yml; starting the request with a deploy hold"
			if hold.unread {
				msg = "release-requests.yml could not be read; starting the request with a deploy hold"
			}
			s.log().Warn(msg, "request", qid, "repository", repo.ID, "path", repositorySettings, "error", hold.problem)
		}
		byConfig := repositorySettings
		why := hold.reason
		p.DeployHold = true
		p.DeployHoldBy = &byConfig
		p.DeployHoldAt = &at
		p.DeployHoldReason = &why
	}
	if err := q.InsertRequest(ctx, p); err != nil {
		return store.ReleaseRequest{}, err
	}
	// The database's clock, as every owed fold: a fold clears only what was
	// owed before it began, by that same clock.
	if state == Pending {
		if err := q.OweFold(ctx, p.ID); err != nil {
			return store.ReleaseRequest{}, err
		}
	}
	if err := q.InsertSource(ctx, store.InsertSourceParams{
		RequestID: p.ID, Branch: p.MainBranch, Priority: DefaultPriority, AddedBy: by.name, AddedByAgentID: by.agentID, AddedAt: at,
	}); err != nil {
		return store.ReleaseRequest{}, err
	}
	if err := s.participate(ctx, q, p.ID, by, automatic); err != nil {
		return store.ReleaseRequest{}, err
	}
	r, err := q.GetRequest(ctx, p.ID)
	if err != nil {
		return r, err
	}
	return r, s.announceState(ctx, q, r, "", box)
}

// addSource puts branch on r. main is already there, so naming it adds
// nothing.
func (s *Service) addSource(ctx context.Context, q *store.Queries, r store.ReleaseRequest, branch, priority string, by who, feature, explicit bool, box *outbox) error {
	if priority == "" {
		priority = DefaultPriority
	}
	if branch == r.MainBranch {
		if priority != DefaultPriority {
			return q.SetSourcePriority(ctx, store.SetSourcePriorityParams{RequestID: r.ID, Branch: branch, Priority: priority})
		}
		return nil
	}
	if err := q.InsertSource(ctx, store.InsertSourceParams{
		RequestID: r.ID, Branch: branch, Priority: priority, AddedBy: by.name, AddedByAgentID: by.agentID, AddedAt: now(), Feature: feature, ExplicitJoin: explicit,
	}); err != nil {
		return err
	}
	s.recordDelivery(ctx, q, r, deliveryUpdate{
		Branch: branch, Step: DeliveryJoined, FoldSha: r.MergedSha, AddedBy: by.name, At: now(),
	}, box)
	return s.sourcesChanged(ctx, q, r, box)
}

// sourcesChanged: a request that folds is pending again until its next
// fold lands, and owes that fold. A queued one waits.
func (s *Service) sourcesChanged(ctx context.Context, q *store.Queries, r store.ReleaseRequest, box *outbox) error {
	if !isFoldable(r) {
		return nil
	}
	after := r
	after.State, after.Detail, after.Conflict = Pending, nil, nil
	if err := s.save(ctx, q, r, after, box); err != nil {
		return err
	}
	return q.OweFold(ctx, r.ID)
}

// participate names by as a participant of the request. automatic says that
// it takes part for the platform, with nobody asking; one that asked once
// stays one that asked.
func (s *Service) participate(ctx context.Context, q *store.Queries, id string, by who, automatic bool) error {
	if by.name == nil || *by.name == "" {
		return nil
	}
	if err := q.AddParticipant(ctx, store.AddParticipantParams{RequestID: id, Principal: *by.name, Automatic: automatic, AgentID: by.agentID}); err != nil {
		return err
	}
	return learnAgent(ctx, q, id, by)
}

// automaticOn says whether principal takes part in the request only
// automatically. One that does not take part is not automatic.
func automaticOn(ctx context.Context, q *store.Queries, id string, principal *string) (bool, error) {
	participants, err := q.ListParticipantsOf(ctx, []string{id})
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(participants, func(p store.ReleaseRequestParticipant) bool {
		return p.Principal == text(principal) && p.Automatic
	}), nil
}

// isAttemptFinish reports whether state concludes a release attempt ($finish):
// a rejection, conflict, missing source, release failure, withdrawal or
// finalization. A subsequent commit, rerun or retry starts a fresh attempt
// ($start) at that new event point.
func isAttemptFinish(state string) bool {
	switch state {
	case Rejected, Conflicted, SourceMissing, Failed, Withdrawn, Obsolete, Finalized:
		return true
	}
	return false
}

// applyAttemptTiming updates after's AttemptStartedAt and AttemptFinishedAt on
// a state transition at instant at.
func applyAttemptTiming(before, after *store.ReleaseRequest, at time.Time) {
	if before.State == after.State {
		return
	}
	if isAttemptFinish(after.State) {
		after.AttemptFinishedAt = &at
		return
	}
	if before.State == Queued || isAttemptFinish(before.State) || before.AttemptFinishedAt != nil {
		if before.State == Queued || after.AttemptFinishedAt != nil {
			after.AttemptStartedAt = at
			after.AttemptFinishedAt = nil
		}
	}
}

// save writes after over before, and announces a state that moved.
func (s *Service) save(ctx context.Context, q *store.Queries, before, after store.ReleaseRequest, box *outbox) error {
	after.UpdatedAt = now()
	applyAttemptTiming(&before, &after, after.UpdatedAt)
	if err := q.UpdateRequest(ctx, store.UpdateRequestParams{
		ID: after.ID, State: after.State, Detail: after.Detail, Conflict: after.Conflict,
		MergedSha: after.MergedSha, QueuedBehind: after.QueuedBehind, UpdatedAt: after.UpdatedAt,
		AttemptStartedAt: after.AttemptStartedAt, AttemptFinishedAt: after.AttemptFinishedAt,
	}); err != nil {
		return err
	}
	if before.State == after.State {
		return nil
	}
	if err := s.announceState(ctx, q, after, before.State, box); err != nil {
		return err
	}
	return s.concluded(ctx, q, after, box)
}

// announceState queues ReleaseRequestStateChanged for r.
func (s *Service) announceState(ctx context.Context, q *store.Queries, r store.ReleaseRequest, previous string, box *outbox) error {
	sources, err := q.ListSources(ctx, r.ID)
	if err != nil {
		return err
	}
	at := r.UpdatedAt
	e := events.StateChanged{
		ReleaseRequestQualifiedID: r.QualifiedID, ProjectID: events.IDUnnamed(r.ProjectID, text(r.ProjectSlug)),
		ProjectSlug: text(r.ProjectSlug), RepoName: r.RepoName, BackingBranch: r.FoldBranch, State: r.State,
		PreviousState: previous, ChangedAt: events.Instant(at), MergedSha: r.MergedSha, Detail: r.Detail,
		Branches: branchesOf(sources, r.MainBranch), Version: r.Version,
	}
	box.add(func(ctx context.Context) { _ = s.Events.Publish(ctx, events.NameStateChanged, at, e) })
	s.recordDeliveryForState(ctx, q, r, previous, sources, box)
	return s.announceEnded(ctx, q, r, previous, box)
}

// activeOf is the repository's active request: the oldest open one that is
// not queued.
func activeOf(rows []store.ReleaseRequest) *store.ReleaseRequest {
	for i := range rows {
		if rows[i].QueuedBehind == nil && rows[i].State != Queued && isOpen(rows[i]) {
			return &rows[i]
		}
	}
	return nil
}

// ownedRepository is a repository with the id of its project, which this
// service stores and which a caller's token names. The githost's row names
// the project by its slug.
type ownedRepository struct {
	githost.Repository
	ProjectID string
}

// project names the repository's project to the githost: by its slug, or by
// its id when no slug is known.
func (r ownedRepository) project() string {
	if r.ProjectSlug != "" {
		return r.ProjectSlug
	}
	return r.ProjectID
}

// projectOf finds the id of the project of a githost row: what the
// repository's own requests and branches were written with, else what
// qits-projects has for the slug. Whoever asks stores the id and decides
// rights on it, so a project that cannot be found is refused, never guessed.
func (s *Service) projectOf(ctx context.Context, repo githost.Repository) (ownedRepository, error) {
	id, err := s.queries().ProjectIDOfRepository(ctx, store.ProjectIDOfRepositoryParams{RepoID: repo.ID, Slug: repo.ProjectSlug})
	if err == nil {
		return ownedRepository{repo, id}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return ownedRepository{}, err
	}
	if repo.ProjectSlug == "" {
		return ownedRepository{}, refuse(http.StatusConflict, "The githost knows no project slug for repository %s, so its project is not known; ask again once it does.", nameOf(repo))
	}
	if s.Projects == nil {
		return ownedRepository{}, projectsUnavailable(repo.ProjectSlug)
	}
	id, err = s.Projects.ProjectID(ctx, repo.ProjectSlug)
	switch {
	case errors.Is(err, projects.ErrNotFound):
		return ownedRepository{}, refuse(http.StatusConflict, "Repository %s is in the project %s, which qits-projects does not have.", nameOf(repo), repo.ProjectSlug)
	case err != nil:
		s.log().Warn("the project's id could not be read", "project", repo.ProjectSlug, "error", err)
		return ownedRepository{}, projectsUnavailable(repo.ProjectSlug)
	}
	return ownedRepository{repo, id}, nil
}

// repositoryOf is the githost row as the request copied it.
func repositoryOf(r store.ReleaseRequest) ownedRepository {
	repo := ownedRepository{githost.Repository{ID: r.RepoID, Name: r.RepoName, MainBranch: &r.MainBranch, ShortSlug: &r.ShortSlug}, r.ProjectID}
	if r.ProjectSlug != nil {
		repo.ProjectSlug = *r.ProjectSlug
	}
	return repo
}

// branchesOf are the source branches in fold order: main first, then in
// the order they were added.
func branchesOf(sources []store.ReleaseRequestSource, main string) []string {
	out := []string{}
	if slices.ContainsFunc(sources, func(s store.ReleaseRequestSource) bool { return s.Branch == main }) {
		out = append(out, main)
	}
	for _, src := range sources {
		if src.Branch != main {
			out = append(out, src.Branch)
		}
	}
	return out
}

func nameOf(repo githost.Repository) string {
	if repo.Name != nil && *repo.Name != "" {
		return *repo.Name
	}
	return repo.ID
}

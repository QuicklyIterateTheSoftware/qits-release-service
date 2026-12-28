package requests

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/enum"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/parity"
	"qits.wohlben.eu/qits-release-service/internal/projects"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The parity view's actions (qits-3721): from an entry of the project's
// parity, a caller files a ticket to make the operation in the app that
// lacks it (add) or to drop it from the app that makes it (remove), or an admin has
// it ignored: the exclusion is committed to the release.yml of the app
// that lacks it, which is where the check reads it, on a maintenance
// branch that goes on a release request like every other automation's.
// Each entry and kind is done once: a second call answers the first one's
// action and files nothing.

// ParityClaimTTL is how long a pending action holds its entry: a second
// call inside it is refused; past it the attempt is taken to have died and
// the call takes the entry over.
const ParityClaimTTL = 2 * time.Minute

// ParityBranchPrefix starts the branch an ignore commits its exclusion on,
// in the maintenance automations' namespace, as the item asked. The
// githost's push hook refuses refs/heads/maintenance/automations/* to
// every credential but a bump run's exact git_refs entry, qits:system
// included (refrules.RejectOutsideScope), so nobody pushes onto it by
// hand; this service writes it through the commits door (commitFiles),
// which checks the message and expectedOld but no push scope. A
// maintenance/ branch counts toward no feature freeze and no branch
// delivery here, as an automation's should; rel/ cannot carry it, since
// a release flow's own branch is never a source.
const ParityBranchPrefix = "maintenance/automations/parity-ignore/"

// parityAuthor is who an ignore's commit names; the person who asked is in
// its message.
var parityAuthor = releaseAuthor

// ParityEntryRef names an entry of the project's parity: the operation and
// the repository that makes it.
type ParityEntryRef struct {
	Provider    string `json:"provider"`
	OperationID string `json:"operationId"`
	MadeBy      string `json:"madeBy"`
}

// ParityAction is what was done about one entry.
type ParityAction struct {
	apigen.ParityActionDto
	// Created says this call did it, rather than answering an earlier one.
	Created bool
}

// actionOf is row as the API answers it; repoName is the name of the
// repository an ignore changed, nil when there is none.
func actionOf(row store.ReleaseParityAction, repoName *string) ParityAction {
	return ParityAction{ParityActionDto: apigen.ParityActionDto{Kind: enum.Of(apigen.ParseParityActionDtoKind, row.Kind),
		State: enum.Of(apigen.ParseParityActionDtoState, row.State), Ticket: row.Ticket, RepoName: repoName, Branch: row.Branch, Commit: row.CommitSha,
		Request: row.RequestQualifiedID, Reason: row.Reason, Actor: row.Actor, At: row.UpdatedAt}}
}

// earlierAction is an action that was done before: the name of its
// repository is its request's.
func (s *Service) earlierAction(ctx context.Context, row store.ReleaseParityAction) (ParityAction, error) {
	if row.RequestID == nil {
		return actionOf(row, nil), nil
	}
	r, err := s.queries().GetRequest(ctx, *row.RequestID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return ParityAction{}, err
	}
	return actionOf(row, r.RepoName), nil
}

func setAction(a *apigen.ParityActionsDto, row store.ReleaseParityAction, repoName *string) {
	v := actionOf(row, repoName).ParityActionDto
	switch row.Kind {
	case apigen.ParityActionDtoKindAdd.String():
		a.Add = &v
	case apigen.ParityActionDtoKindRemove.String():
		a.Remove = &v
	case apigen.ParityActionDtoKindIgnore.String():
		a.Ignore = &v
	}
}

func refKey(provider, operation, madeBy string) string {
	return provider + " " + operation + " " + madeBy
}

// parityEntry finds ref among the project's parity and answers it, its
// repository's row and the project's id; 404 when the parity has no such
// entry.
func (s *Service) parityEntry(ctx context.Context, project string, ref ParityEntryRef) (parityEntryView, repositoryParity, string, error) {
	if ref.Provider == "" || ref.OperationID == "" || ref.MadeBy == "" {
		return parityEntryView{}, repositoryParity{}, "", refuse(http.StatusBadRequest, "An entry is named by its provider, operationId and madeBy.")
	}
	repositories, projectID, err := s.projectParity(ctx, project)
	if err != nil {
		return parityEntryView{}, repositoryParity{}, "", err
	}
	for _, rp := range repositories {
		for _, e := range rp.entries {
			if e.Provider == ref.Provider && e.OperationID == ref.OperationID && e.MadeBy == ref.MadeBy {
				return e, rp, projectID, nil
			}
		}
	}
	return parityEntryView{}, repositoryParity{}, "", refuse(http.StatusNotFound,
		"The parity of project %s has no entry %s %s made by %s.", project, ref.Provider, ref.OperationID, ref.MadeBy)
}

// AdmitParity holds a bound caller (an agent, the desk too) to its own
// project, before anything of the body is read (the API runs it before
// it decodes the body, and each action again): a write to another
// project's parity is refused by who asks, never by what it asks.
// project is the path's id or slug; a slug is resolved through the
// project's requests, and one that names no project admits no bound caller.
// An entry belongs to no request and no branch, so an agent without a project
// claim is refused in every project.
func (s *Service) AdmitParity(ctx context.Context, project string, c Caller) error {
	if !c.boundAgent() || c.coversProject(project) {
		return c.admit(ruleParity, project, "")
	}
	id, err := s.queries().ProjectIDOf(ctx, project)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return c.admit(ruleParity, id, "")
}

// claimParity claims an entry's action of one kind. claimed is false when
// it is done already: row is that action. A pending claim younger than
// ParityClaimTTL is refused; an older one is taken over.
func (s *Service) claimParity(ctx context.Context, p store.ClaimParityActionParams) (row store.ReleaseParityAction, claimed bool, err error) {
	q := s.queries()
	row, err = q.ClaimParityAction(ctx, p)
	if err == nil {
		return row, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return row, false, err
	}
	key := store.GetParityActionParams{ProjectID: p.ProjectID, Provider: p.Provider, OperationID: p.OperationID, MadeBy: p.MadeBy, Kind: p.Kind}
	got, err := q.GetParityAction(ctx, key)
	if errors.Is(err, pgx.ErrNoRows) {
		return row, false, refuse(http.StatusConflict, "The %s of %s %s is being done right now; ask again in a moment.", p.Kind, p.Provider, p.OperationID)
	}
	if err != nil {
		return row, false, err
	}
	if got.State == apigen.ParityActionDtoStateDone.String() {
		return got, false, nil
	}
	if p.At.Sub(got.CreatedAt) < ParityClaimTTL {
		return got, false, refuse(http.StatusConflict, "%s is doing the %s of %s %s right now; ask again in a moment.", got.Actor, p.Kind, p.Provider, p.OperationID)
	}
	row, err = q.RetakeParityAction(ctx, store.RetakeParityActionParams{Reason: p.Reason, Actor: p.Actor, At: p.At, ProjectID: p.ProjectID,
		Provider: p.Provider, OperationID: p.OperationID, MadeBy: p.MadeBy, Kind: p.Kind, Was: got.CreatedAt})
	if errors.Is(err, pgx.ErrNoRows) {
		return row, false, refuse(http.StatusConflict, "The %s of %s %s is being done right now; ask again in a moment.", p.Kind, p.Provider, p.OperationID)
	}
	return row, err == nil, err
}

// dropParity lets go of a claim whose outside call failed.
func (s *Service) dropParity(p store.ClaimParityActionParams) {
	// The caller's context may be gone with its request; the claim must go
	// regardless, or the entry stays held until ParityClaimTTL.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.queries().DropParityAction(ctx, store.DropParityActionParams{ProjectID: p.ProjectID, Provider: p.Provider,
		OperationID: p.OperationID, MadeBy: p.MadeBy, Kind: p.Kind}); err != nil {
		s.log().Warn("a failed parity action's claim was not dropped", "kind", p.Kind, "provider", p.Provider, "operation", p.OperationID, "error", err)
	}
}

// FileParityTicket files the ticket of an entry of the project's parity:
// add, to make the operation in the app that lacks it, or remove, to drop
// it from the app that makes it. A ticket already filed for the entry and
// kind is answered instead (Created false).
func (s *Service) FileParityTicket(ctx context.Context, project string, ref ParityEntryRef, kind string, c Caller) (ParityAction, error) {
	if err := s.AdmitParity(ctx, project, c); err != nil {
		return ParityAction{}, err
	}
	kind = strings.ToLower(kind)
	if kind != apigen.ParityActionDtoKindAdd.String() && kind != apigen.ParityActionDtoKindRemove.String() {
		return ParityAction{}, refuse(http.StatusBadRequest, "kind is %s or %s, not %q.", apigen.ParityActionDtoKindAdd.String(), apigen.ParityActionDtoKindRemove.String(), kind)
	}
	if s.Work == nil {
		return ParityAction{}, refuse(http.StatusServiceUnavailable, "This service files no tickets: it has no qits-projects client.")
	}
	e, rp, projectID, err := s.parityEntry(ctx, project, ref)
	if err != nil {
		return ParityAction{}, err
	}
	claim := store.ClaimParityActionParams{ProjectID: projectID, Provider: e.Provider, OperationID: e.OperationID, MadeBy: e.MadeBy,
		Kind: kind, Actor: c.name(), At: now()}
	row, claimed, err := s.claimParity(ctx, claim)
	if err != nil {
		return ParityAction{}, err
	}
	if !claimed {
		return s.earlierAction(ctx, row)
	}
	id, err := s.Work.CreateTicket(ctx, parityTicket(projectID, kind, e.Entry, rp, c.name()))
	if err != nil {
		s.dropParity(claim)
		return ParityAction{}, refuse(http.StatusBadGateway, "qits-projects did not file the ticket: %s", clipText(err.Error()))
	}
	row, err = s.queries().FinishParityAction(ctx, store.FinishParityActionParams{Ticket: &id, At: now(), ProjectID: projectID,
		Provider: e.Provider, OperationID: e.OperationID, MadeBy: e.MadeBy, Kind: kind})
	if err != nil {
		return ParityAction{}, fmt.Errorf("ticket %s was filed, but not recorded: %w", id, err)
	}
	a := actionOf(row, nil)
	a.Created = true
	return a, nil
}

// parityTicket is the ticket of an add or a remove.
func parityTicket(projectID, kind string, e parity.Entry, rp repositoryParity, actor string) projects.Ticket {
	op := fmt.Sprintf("`%s` `%s`", e.Provider, e.OperationID)
	var b strings.Builder
	fmt.Fprintf(&b, "Feature parity (qits-3721): **%s** makes %s and **%s** does not.\n\n", e.MadeBy, op, e.LackedBy)
	fmt.Fprintf(&b, "- %s records it in `%s`, as of its release %s.\n", e.MadeBy, e.Pact, rp.Version)
	if in := e.Introduction; in != nil {
		tickets := "no ticket"
		if len(in.Tickets) > 0 {
			tickets = strings.Join(in.Tickets, ", ")
		}
		fmt.Fprintf(&b, "- Its interaction came with commit %s of %s, %q (%s).\n", in.ShortSha, e.MadeBy, in.Subject, tickets)
	}
	fmt.Fprintf(&b, "- Filed from the parity view by %s.\n\n", actor)
	t := projects.Ticket{Archetype: "TICKET", Project: projectID, TicketType: "IMPROVEMENT"}
	if kind == apigen.ParityActionDtoKindAdd.String() {
		t.Title = fmt.Sprintf("Make %s %s in %s (feature parity)", e.Provider, e.OperationID, e.LackedBy)
		t.Impetus = fmt.Sprintf("%s asked from the parity view for %s to make %s %s, which %s makes.", actor, e.LackedBy, e.Provider, e.OperationID, e.MadeBy)
		fmt.Fprintf(&b, "Make the operation in %s, the command or page that calls it and its pact interaction, so the parity report reads it matched.", e.LackedBy)
	} else {
		t.Title = fmt.Sprintf("Stop making %s %s in %s (feature parity)", e.Provider, e.OperationID, e.MadeBy)
		t.Impetus = fmt.Sprintf("%s asked from the parity view for %s to stop making %s %s, which %s does not make.", actor, e.MadeBy, e.Provider, e.OperationID, e.LackedBy)
		fmt.Fprintf(&b, "Drop the call from %s, with its pact interaction, so the parity report no longer lists it.", e.MadeBy)
	}
	t.Description = b.String()
	return t
}

// IgnoreParityEntry ignores an unmatched entry of the project's parity:
// it commits the exclusion, with reason, to the release.yml of the
// repository that lacks the operation, on a branch of its own off main,
// and puts the branch on the repository's release request. An ignore
// already done for the entry is answered instead (Created false).
func (s *Service) IgnoreParityEntry(ctx context.Context, project string, ref ParityEntryRef, reason string, c Caller) (ParityAction, error) {
	if err := s.AdmitParity(ctx, project, c); err != nil {
		return ParityAction{}, err
	}
	reason, err := parity.CheckExclusion(ref.Provider, ref.OperationID, reason)
	if err != nil {
		return ParityAction{}, refuse(http.StatusBadRequest, "%s.", upperFirst(err.Error()))
	}
	if s.Releases == nil {
		return ParityAction{}, refuse(http.StatusServiceUnavailable, "This service writes no commits: it has no githost writes.")
	}
	e, _, projectID, err := s.parityEntry(ctx, project, ref)
	if err != nil {
		return ParityAction{}, err
	}
	claim := store.ClaimParityActionParams{ProjectID: projectID, Provider: e.Provider, OperationID: e.OperationID, MadeBy: e.MadeBy,
		Kind: apigen.ParityActionDtoKindIgnore.String(), Reason: &reason, Actor: c.name(), At: now()}
	if e.Status == apigen.ParityStatusIgnored.String() {
		// Done already, through this door or by hand: answer this door's
		// action when there is one.
		row, err := s.queries().GetParityAction(ctx, store.GetParityActionParams{ProjectID: projectID, Provider: e.Provider,
			OperationID: e.OperationID, MadeBy: e.MadeBy, Kind: apigen.ParityActionDtoKindIgnore.String()})
		if err == nil {
			return s.earlierAction(ctx, row)
		}
		return ParityAction{}, refuse(http.StatusConflict, "%s already excludes %s %s: %s", e.LackedBy, e.Provider, e.OperationID, e.Reason)
	}
	row, claimed, err := s.claimParity(ctx, claim)
	if err != nil {
		return ParityAction{}, err
	}
	if !claimed {
		return s.earlierAction(ctx, row)
	}
	done, err := s.ignore(ctx, projectID, e.Entry, reason, c.name())
	if err != nil {
		s.dropParity(claim)
		return ParityAction{}, err
	}
	row, err = s.queries().FinishParityAction(ctx, store.FinishParityActionParams{RepoID: &done.repoID, Branch: &done.branch,
		CommitSha: &done.commit, RequestID: &done.requestID, RequestQualifiedID: &done.request, At: now(), ProjectID: projectID,
		Provider: e.Provider, OperationID: e.OperationID, MadeBy: e.MadeBy, Kind: apigen.ParityActionDtoKindIgnore.String()})
	if err != nil {
		return ParityAction{}, fmt.Errorf("the exclusion is on %s in %s, but not recorded: %w", done.request, done.branch, err)
	}
	a := actionOf(row, done.repoName)
	a.Created = true
	return a, nil
}

// ignored is what an ignore wrote.
type ignored struct {
	repoID, branch, commit, requestID, request string
	repoName                                   *string
}

// ignore commits the exclusion and opens the request.
func (s *Service) ignore(ctx context.Context, projectID string, e parity.Entry, reason, actor string) (ignored, error) {
	repos, err := s.Githost.ProjectRepositories(ctx, projectID)
	if err != nil {
		return ignored{}, fmt.Errorf("%w: %v", ErrGithost, err)
	}
	var repo *githost.Repository
	for i := range repos {
		if text(repos[i].Name) == e.LackedBy {
			repo = &repos[i]
		}
	}
	if repo == nil {
		return ignored{}, refuse(http.StatusConflict, "%s, which lacks the operation, is not a repository of the project.", e.LackedBy)
	}
	if repo.Archived {
		return ignored{}, archived(*repo)
	}
	main, err := s.Githost.Branch(ctx, repo.ID, repo.Main())
	if err != nil {
		return ignored{}, fmt.Errorf("%w: %v", ErrGithost, err)
	}
	content, err := s.Githost.File(ctx, repo.ID, main.SHA, parity.ReleasePath)
	if errors.Is(err, githost.ErrNotFound) {
		return ignored{}, refuse(http.StatusConflict, "%s has no %s on %s, so no check reads an exclusion there.", e.LackedBy, parity.ReleasePath, repo.Main())
	}
	if err != nil {
		return ignored{}, fmt.Errorf("%w: %v", ErrGithost, err)
	}
	written, err := parity.AddExclusion([]byte(content), e.Provider, e.OperationID, reason)
	switch {
	case errors.Is(err, parity.ErrAlreadyExcluded):
		return ignored{}, refuse(http.StatusConflict, "%s already excludes %s %s on %s; the entry reads ignored once %s releases it.",
			e.LackedBy, e.Provider, e.OperationID, repo.Main(), e.LackedBy)
	case err != nil:
		return ignored{}, refuse(http.StatusConflict, "The exclusion cannot be written into %s of %s: %s.", parity.ReleasePath, e.LackedBy, err.Error())
	}
	branch := ParityBranchPrefix + e.Provider + "/" + e.OperationID
	commit, err := s.ignoreCommit(ctx, ownedRepository{*repo, projectID}, main.SHA, branch, written, e, reason, actor)
	if err != nil {
		return ignored{}, err
	}
	a, err := s.Open(ctx, repo.ID, branch, "", SystemCaller(actor))
	if err != nil {
		return ignored{}, err
	}
	return ignored{repoID: repo.ID, repoName: repo.Name, branch: branch, commit: commit, requestID: a.Request.ID, request: a.Request.QualifiedID}, nil
}

// ignoreCommit writes the exclusion on branch, a new ref on main's head;
// a branch an earlier attempt left that already excludes the operation is
// taken as it is.
func (s *Service) ignoreCommit(ctx context.Context, repo ownedRepository, mainSHA, branch string, written []byte, e parity.Entry, reason, actor string) (string, error) {
	present, err := s.Githost.Branch(ctx, repo.ID, branch)
	switch {
	case err == nil:
		content, err := s.Githost.File(ctx, repo.ID, present.SHA, parity.ReleasePath)
		if err != nil {
			return "", fmt.Errorf("%w: %v", ErrGithost, err)
		}
		if m, err := parity.ReadMirror([]byte(content)); err == nil && m != nil && excludes(m, e.Provider, e.OperationID) {
			return present.SHA, nil
		}
		return "", refuse(http.StatusConflict, "%s has a branch %s that does not exclude %s %s; delete it, then ask again.", e.LackedBy, branch, e.Provider, e.OperationID)
	case !errors.Is(err, githost.ErrNotFound):
		return "", fmt.Errorf("%w: %v", ErrGithost, err)
	}
	subject := "platform"
	if in := e.Introduction; in != nil && len(in.Tickets) > 0 {
		subject = in.Tickets[0]
	}
	msg := fmt.Sprintf("chore(%s): contracts.mirror excludes %s %s\n\n"+
		"%s makes %s %s and %s does not; ignored from the parity view (qits-3721).\n\nReason: %s\n\nIgnored-by: %s\n",
		subject, e.Provider, e.OperationID, e.MadeBy, e.Provider, e.OperationID, e.LackedBy, reason, actor)
	c, err := s.Releases.Commit(ctx, repo.ID, githost.CommitFiles{Ref: "refs/heads/" + branch, Message: msg,
		Files: map[string]string{parity.ReleasePath: string(written)}, Author: parityAuthor, ProjectID: repo.ProjectID, RepoName: text(repo.Name),
		Parent: mainSHA, ExpectedOld: githost.NoSha})
	if errors.Is(err, githost.ErrRefMoved) {
		return "", refuse(http.StatusConflict, "Branch %s of %s appeared while the exclusion was written; ask again.", branch, e.LackedBy)
	}
	if err != nil {
		return "", refuse(http.StatusBadGateway, "The githost did not write the exclusion: %s", clipText(err.Error()))
	}
	return c.SHA, nil
}

// excludes says whether m excludes operation of provider.
func excludes(m *parity.Mirror, provider, operation string) bool {
	e, ok := m.Excluded[provider]
	if !ok {
		return false
	}
	_, named := e.Operations[operation]
	return e.Reason != "" || named
}

// clipText keeps an outside answer short in a refusal.
func clipText(s string) string {
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

package requests

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/enum"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// View is one request: what the API answers of it, and what this service
// keeps to itself.
type View struct {
	apigen.ReleaseRequestDto
	// State is the stored state, which the code compares; the DTO's is the
	// same one as JSON. render sets both.
	State string `json:"-"`
	// These are for this service only: the answer names the request, its
	// project, its repository and the request it waits behind by readable ids
	// (qits-4928).
	ID, ProjectID, RepoID string
	QueuedBehind          *string
	// created and updated order the lists.
	created, updated time.Time
	// rank is the request's place among those with live steps; live says
	// it has one.
	rank int
	live bool
}

// Answers are views as the API answers them.
func Answers(views []View) []apigen.ReleaseRequestDto {
	out := make([]apigen.ReleaseRequestDto, len(views))
	for i, v := range views {
		out[i] = v.ReleaseRequestDto
	}
	return out
}

// ReleaseView is one release of a fold (release_release).
type ReleaseView = apigen.ReleaseDto

// releaseView adds the request's release fields and rel, the release of its
// current fold (nil when the fold has none yet). A release of an earlier fold is history (Builds), never the
// request's status (qits-3929): the version and retryable it left on the
// request are shown only while the current fold's release carries them.
func releaseView(r store.ReleaseRequest, rel *store.ReleaseRelease, v *View) {
	v.DeployHold, v.DeployHoldBy, v.DeployHoldReason = r.DeployHold, r.DeployHoldBy, r.DeployHoldReason
	v.DeployHoldByAgentID = r.DeployHoldByAgentID
	v.DeployHoldAt = instantOf(r.DeployHoldAt)
	if rel == nil {
		return
	}
	if r.Version != nil && *r.Version == rel.Version {
		v.Version = r.Version
	}
	v.Retryable = r.Retryable
	if rel.TaggedAt != nil {
		v.ReleasedSha = rel.ReleaseSha
	}
	v.MergedToMainAt = instantOf(rel.MergedAt)
	v.Release = releaseViewOf(*rel)
}

// currentRelease is the release of r's current fold (r.MergedSha):
// pgx.ErrNoRows when the request has no fold or its fold no release yet.
func currentRelease(ctx context.Context, q *store.Queries, r store.ReleaseRequest) (store.ReleaseRelease, error) {
	if r.MergedSha == nil {
		return store.ReleaseRelease{}, pgx.ErrNoRows
	}
	return q.GetReleaseOfFold(ctx, store.GetReleaseOfFoldParams{RequestID: r.ID, FoldSha: *r.MergedSha})
}

func releaseViewOf(rel store.ReleaseRelease) *ReleaseView {
	return &ReleaseView{FoldSha: rel.FoldSha, Mode: rel.Mode, Stage: rel.Stage, Version: rel.Version, GoVersion: rel.GoVersion,
		Tag: rel.Tag, Plan: json.RawMessage(rel.Plan), Attempts: rel.Attempts, ReleaseSha: rel.ReleaseSha, TaggedAt: instantOf(rel.TaggedAt),
		PublishState: rel.PublishState, PublishDetail: rel.PublishDetail, DeployState: rel.DeployState, DeployDetail: rel.DeployDetail,
		MergedSha: rel.MergedSha, MergedAt: instantOf(rel.MergedAt), Detail: rel.Detail,
		CreatedAt: events.Raw(rel.CreatedAt), UpdatedAt: events.Raw(rel.UpdatedAt)}
}

// instantOf is *t as the document's Instant; null for nil.
func instantOf(t *time.Time) apigen.Instant {
	if t == nil {
		return nil
	}
	return events.Raw(*t)
}

// QualityGateView is one gate of the fold (Java ReleaseQualityGateDto).
// The build's steps are the standing checkout's: GET …/steps reads them.
type QualityGateView = apigen.ReleaseQualityGateDto

// VerdictView is the build verdict of the fold (new; Java reads qits-ci's).
type VerdictView = apigen.ReleaseBuildVerdictDto

// RequirementView is one approval requirement of the fold (Java
// ApprovalRequirementDto).
type RequirementView = apigen.ApprovalRequirementDto

// SatisfiedView is the approval that satisfied a requirement.
type SatisfiedView = apigen.SatisfiedBy

// SourceView is one source: either a named branch or an implicit
// RELEASED_TAG for an unfinalized release of the repository.
type SourceView = apigen.ReleaseRequestSourceDto

// FreezeView is the feature freeze of the request's repository.
type FreezeView = apigen.FeatureFreezeDto

// ParticipantView is one who takes part, by name and agent id.
type ParticipantView = apigen.ReleaseRequestParticipantDto

// MoveView is one source moved into or out of the request.
type MoveView = apigen.ReleaseRequestSourceMoveDto

// conflictView is the githost's merge-conflict answer, as the Java
// MergeConflictDto names it.
type conflictView = apigen.MergeConflictDto

type conflictedPath = apigen.ConflictedPath

// Get reads one request of the repository by its id or qualified id.
func (s *Service) Get(ctx context.Context, repoID, ref string) (View, error) {
	r, err := resolve(ctx, s.queries(), repoID, ref)
	if err != nil {
		return View{}, err
	}
	return s.view(ctx, r.ID)
}

// GetInProject reads one request of the project (its id or slug) by its id
// or qualified id.
func (s *Service) GetInProject(ctx context.Context, project, ref string) (View, error) {
	r, err := s.queries().GetProjectRequest(ctx, store.GetProjectRequestParams{Project: project, Ref: ref})
	if errors.Is(err, pgx.ErrNoRows) {
		return View{}, Missing(NoSuchReleaseRequest, "No release request %s in project %s.", ref, project)
	}
	if err != nil {
		return View{}, err
	}
	return s.view(ctx, r.ID)
}

// GetAny reads a request of any project by its qualified id, its id or the start
// of it (qits-5892).
func (s *Service) GetAny(ctx context.Context, ref string) (View, error) {
	_, id, err := s.findRequest(ctx, "", "", Named{Repository: AnyRepository, Request: ref})
	if err != nil {
		return View{}, err
	}
	return s.view(ctx, id)
}

// List reads a repository's requests, newest first. state is "" for the
// open ones (including RELEASED) plus the last RecentFinalizedLimit finalized
// requests, "all", or one state's name (Java ReleaseRequests.listByRepo).
func (s *Service) List(ctx context.Context, repoID, state string) ([]View, error) {
	keep, recentFinalized, err := stateFilter(state)
	if err != nil {
		return nil, err
	}
	rows, err := s.queries().ListRepositoryRequests(ctx, repoID)
	if err != nil {
		return nil, err
	}
	views, err := s.render(ctx, s.queries(), filterListing(rows, keep, recentFinalized), false, nil)
	queueOrder(views)
	return views, err
}

// ProjectList narrows a project's list of requests.
type ProjectList struct {
	// State is as List takes it.
	State string
	// Repository is the id of the only repository to list. Its default list
	// is the open requests alone, without the last finalized ones.
	Repository string
	// Last asks for each repository's last request (LastReleases) instead.
	Last bool
	// Agent is the only agent whose requests to list, those it takes part in:
	// its id, or the name of a long-running agent, of any project.
	Agent string
	// Participant is the only participant whose requests to list, by stored
	// principal (such as a user's qits-idp subject UUID).
	Participant string
	// Limit keeps the first ones of the list; 0 keeps all.
	Limit int
}

// agentSubjectStart is how every token subject of the agent with this id
// starts, or "" when agent is no id. qits-idp names a token after what it is
// for, "agent-<id>", cut to 24 characters, and a random end that each renewal
// changes: tok-workspace-agent-01a2aa21-3f3d-7a48-<random>.
func agentSubjectStart(agent string) string {
	if !agentID.MatchString(agent) {
		return ""
	}
	return "tok-workspace-agent-" + strings.ToLower(agent[:18]) + "-"
}

// standingSubjects are the token subjects of the long-running agents of this
// name, one for each project: a subject keeps the slug of the project its
// agent was created for. None for an id. The query adds the projects that have
// a request here, so the list is answered without qits-projects too.
func (s *Service) standingSubjects(ctx context.Context, name string) []string {
	out := []string{}
	if s.Projects == nil || agentID.MatchString(name) {
		return out
	}
	all, err := s.Projects.Projects(ctx)
	if err != nil {
		s.log().Warn("the projects could not be read; an agent's list knows only the projects with a request", "error", err)
		return out
	}
	for _, p := range all {
		out = append(out, "tok-project-agent-"+p.Slug+"-"+name)
	}
	return out
}

var agentID = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// ListProject reads a project's requests (its id or slug), most recently
// changed first. Without a state it is the open ones (including RELEASED) plus
// the last RecentFinalizedLimit finalized requests (Java ReleaseRequests.listByProject).
// Without a limit, a repository or an agent it answers at most the
// ProjectEndedLimit newest ended requests, and every open one.
func (s *Service) ListProject(ctx context.Context, project string, l ProjectList) ([]View, error) {
	var views []View
	if l.Last {
		if l.State != "" {
			return nil, refuse(http.StatusBadRequest, "last takes no state: it is each repository's last release request.")
		}
		if l.Agent != "" {
			return nil, refuse(http.StatusBadRequest, "last takes no agent: it is each repository's last release request.")
		}
		if l.Participant != "" {
			return nil, refuse(http.StatusBadRequest, "last takes no participant: it is each repository's last release request.")
		}
		all, err := s.LastReleases(ctx, project)
		if err != nil {
			return nil, err
		}
		views = all
		if l.Repository != "" {
			views = slices.DeleteFunc(all, func(v View) bool { return v.RepoID != l.Repository })
		}
	} else {
		keep, recentFinalized, err := stateFilter(l.State)
		if err != nil {
			return nil, err
		}
		if l.Agent != "" && l.Participant != "" {
			return nil, refuse(http.StatusBadRequest, "agent and participant exclude each other.")
		}
		if l.Repository != "" {
			recentFinalized = false
		}
		var rows []store.ReleaseRequest
		switch {
		case l.Agent != "":
			rows, err = s.queries().ListAgentRequests(ctx, store.ListAgentRequestsParams{
				Projects: []string{project}, SubjectStart: agentSubjectStart(l.Agent), Agent: l.Agent, Subjects: s.standingSubjects(ctx, l.Agent)})
			rows = slices.DeleteFunc(rows, func(r store.ReleaseRequest) bool { return l.Repository != "" && r.RepoID != l.Repository })
		case l.Participant != "":
			rows, err = s.queries().ListParticipantRequests(ctx, store.ListParticipantRequestsParams{
				Projects: []string{project}, Participant: l.Participant})
			rows = slices.DeleteFunc(rows, func(r store.ReleaseRequest) bool { return l.Repository != "" && r.RepoID != l.Repository })
		case l.Repository != "":
			rows, err = s.queries().ListRepositoryRequests(ctx, l.Repository)
			rows = slices.DeleteFunc(rows, func(r store.ReleaseRequest) bool { return r.ProjectID != project && text(r.ProjectSlug) != project })
		default:
			rows, err = s.queries().ListProjectRequests(ctx, store.ListProjectRequestsParams{
				Projects: []string{project}, States: keep, Finalized: finalizedWith(recentFinalized)})
		}
		if err != nil {
			return nil, err
		}
		rows = filterListing(rows, keep, recentFinalized)
		wanted := -1 // every ended request
		switch {
		case l.Limit > 0:
			wanted = l.Limit
		case l.Repository == "" && l.Agent == "" && l.Participant == "":
			wanted = ProjectEndedLimit
		}
		if views, err = s.render(ctx, s.queries(), keepEnded(rows, wanted, l.Limit > 0), false, nil); err != nil {
			return nil, err
		}
		queueOrder(views)
	}
	if l.Limit > 0 && len(views) > l.Limit {
		views = views[:l.Limit]
	}
	return views, nil
}

// ListAcross reads the requests of the projects (ids or slugs), or of all
// projects when there is none (qits-5892): the rows of ListProject, all of them
// in one queue, and the RecentFinalizedLimit last finalized ones of all these
// projects together. Without a limit it answers at most the ProjectEndedLimit
// newest ended ones.
//
// With an agent or participant and no project (qits-5418) each request has its
// place in the queue of its own project.
func (s *Service) ListAcross(ctx context.Context, projects []string, agent, participant, state string, limit int) ([]View, error) {
	if agent != "" && participant != "" {
		return nil, refuse(http.StatusBadRequest, "agent and participant exclude each other.")
	}
	keep, recentFinalized, err := stateFilter(state)
	if err != nil {
		return nil, err
	}
	projects = append([]string{}, projects...)
	over := &oneQueue{projects}
	var rows []store.ReleaseRequest
	switch {
	case agent != "":
		if len(projects) == 0 {
			over = nil
		}
		rows, err = s.queries().ListAgentRequests(ctx, store.ListAgentRequestsParams{
			Projects: projects, EveryProject: len(projects) == 0, SubjectStart: agentSubjectStart(agent), Agent: agent, Subjects: s.standingSubjects(ctx, agent)})
	case participant != "":
		if len(projects) == 0 {
			over = nil
		}
		rows, err = s.queries().ListParticipantRequests(ctx, store.ListParticipantRequestsParams{
			Projects: projects, EveryProject: len(projects) == 0, Participant: participant})
	default:
		rows, err = s.queries().ListProjectRequests(ctx, store.ListProjectRequestsParams{
			Projects: projects, EveryProject: len(projects) == 0, States: keep, Finalized: finalizedWith(recentFinalized)})
	}
	if err != nil {
		return nil, err
	}
	wanted := ProjectEndedLimit
	if limit > 0 {
		wanted = limit
	}
	views, err := s.render(ctx, s.queries(), keepEnded(filterListing(rows, keep, recentFinalized), wanted, limit > 0), false, over)
	if err != nil {
		return nil, err
	}
	queueOrder(views)
	if limit > 0 && len(views) > limit {
		views = views[:limit]
	}
	return views, nil
}

// finalizedWith is how many finalized requests a list reads beside those of its
// states.
func finalizedWith(recent bool) int32 {
	if recent {
		return RecentFinalizedLimit
	}
	return 0
}

// LastReleases reads each repository's last release request in a project
// (its id or slug; qits-4011): its newest open request, else its newest
// RELEASED or FINALIZED one with a version. A repository with neither is
// not listed. It is what a repository's card shows, without reading the
// project's whole history.
func (s *Service) LastReleases(ctx context.Context, project string) ([]View, error) {
	rows, err := s.queries().ListProjectLastReleases(ctx, store.ListProjectLastReleasesParams{
		Project: project, Open: OpenStates, Released: []string{Released, Finalized}})
	if err != nil {
		return nil, err
	}
	return s.render(ctx, s.queries(), rows, false, nil)
}

// keepEnded keeps every open row of rows and, of the ended ones, the
// newest wanted (all of them when wanted is negative), so that only what a
// list answers is rendered (qits-5112). An ended request's place is
// Finished, last in execution order and newest first there, which its row
// alone decides; with limited, wanted counts the open rows as well, which
// come first. The rows keep their input order.
func keepEnded(rows []store.ReleaseRequest, wanted int, limited bool) []store.ReleaseRequest {
	if wanted < 0 {
		return rows
	}
	var open, ended []store.ReleaseRequest
	for _, r := range rows {
		if slices.Contains(ListedOpenStates, r.State) {
			open = append(open, r)
		} else {
			ended = append(ended, r)
		}
	}
	if limited {
		wanted = max(0, wanted-len(open))
	}
	if len(ended) <= wanted {
		return rows
	}
	slices.SortStableFunc(ended, func(a, b store.ReleaseRequest) int {
		return cmp.Or(b.UpdatedAt.Compare(a.UpdatedAt), cmp.Compare(a.ID, b.ID))
	})
	kept := make(map[string]bool, wanted)
	for _, r := range ended[:wanted] {
		kept[r.ID] = true
	}
	return slices.DeleteFunc(slices.Clone(rows), func(r store.ReleaseRequest) bool {
		return !slices.Contains(ListedOpenStates, r.State) && !kept[r.ID]
	})
}

func stateFilter(state string) (states []string, recentFinalized bool, err error) {
	switch w := strings.ToUpper(strings.TrimSpace(state)); {
	case w == "":
		return ListedOpenStates, true, nil
	case w == "ALL":
		return AllStates, false, nil
	case slices.Contains(AllStates, w):
		return []string{w}, false, nil
	}
	return nil, false, refuse(http.StatusBadRequest, "state must be all or one of %s, not %q.", strings.Join(AllStates, ", "), state)
}

// filterListing keeps every row whose state is in keep and, when
// recentFinalized is true, up to RecentFinalizedLimit FINALIZED rows with
// the newest UpdatedAt, preserving rows' input order.
func filterListing(rows []store.ReleaseRequest, keep []string, recentFinalized bool) []store.ReleaseRequest {
	var recentIDs map[string]bool
	if recentFinalized {
		var finalized []store.ReleaseRequest
		for _, r := range rows {
			if r.State == Finalized {
				finalized = append(finalized, r)
			}
		}
		if len(finalized) > 0 {
			slices.SortFunc(finalized, func(a, b store.ReleaseRequest) int {
				if !a.UpdatedAt.Equal(b.UpdatedAt) {
					if a.UpdatedAt.After(b.UpdatedAt) {
						return -1
					}
					return 1
				}
				return strings.Compare(a.ID, b.ID)
			})
			limit := min(len(finalized), RecentFinalizedLimit)
			recentIDs = make(map[string]bool, limit)
			for _, r := range finalized[:limit] {
				recentIDs[r.ID] = true
			}
		}
	}
	out := make([]store.ReleaseRequest, 0, len(rows))
	for _, r := range rows {
		if slices.Contains(keep, r.State) || recentIDs[r.ID] {
			out = append(out, r)
		}
	}
	return out
}

func (s *Service) view(ctx context.Context, id string) (View, error) {
	q := s.queries()
	r, err := q.GetRequest(ctx, id)
	if err != nil {
		return View{}, err
	}
	views, err := s.render(ctx, q, []store.ReleaseRequest{r}, true, nil)
	if err != nil {
		return View{}, err
	}
	return views[0], nil
}

// render builds the views of rows, with a few queries for all of them: one for
// each row makes every list slow (qits-5573). over is the queue the rows stand
// in; nil is each row's own project's.
func (s *Service) render(ctx context.Context, q *store.Queries, rows []store.ReleaseRequest, askDeploy bool, over *oneQueue) ([]View, error) {
	out := make([]View, 0, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	places, err := s.summaries(ctx, q, rows, over)
	if err != nil {
		return nil, err
	}
	facts, err := s.facts(ctx, q, rows)
	if err != nil {
		return nil, err
	}
	var reqIDs, repoIDs, uniqueRepoIDs, inProgressIDs, behind []string
	seenRepos := map[string]bool{}
	seenReqs := map[string]bool{}
	for _, r := range rows {
		reqIDs = append(reqIDs, r.ID)
		seenReqs[r.ID] = true
		repoIDs = append(repoIDs, r.RepoID)
		if !seenRepos[r.RepoID] {
			seenRepos[r.RepoID] = true
			uniqueRepoIDs = append(uniqueRepoIDs, r.RepoID)
		}
		if inProgressState(r.State) {
			inProgressIDs = append(inProgressIDs, r.ID)
		}
		if r.QueuedBehind != nil {
			behind = append(behind, *r.QueuedBehind)
		}
		if r.SupersededBy != nil {
			behind = append(behind, *r.SupersededBy)
		}
	}
	sources, err := q.ListSourcesOf(ctx, reqIDs)
	if err != nil {
		return nil, err
	}
	bySource := map[string][]store.ReleaseRequestSource{}
	for _, src := range sources {
		bySource[src.RequestID] = append(bySource[src.RequestID], src)
	}
	participants, err := q.ListParticipantsOf(ctx, reqIDs)
	if err != nil {
		return nil, err
	}
	byParticipant := map[string][]string{}
	named := map[string][]ParticipantView{}
	askedFor := map[string]bool{} // by a participant that is not automatic
	for _, p := range participants {
		byParticipant[p.RequestID] = append(byParticipant[p.RequestID], p.Principal)
		named[p.RequestID] = withParticipant(named[p.RequestID], p)
		askedFor[p.RequestID] = askedFor[p.RequestID] || !p.Automatic
	}
	moves, err := q.ListMovesOf(ctx, reqIDs)
	if err != nil {
		return nil, err
	}
	counters, err := q.CountersOf(ctx, repoIDs)
	if err != nil {
		return nil, err
	}
	implicitTags, err := q.ListUnfinalizedReleasedTags(ctx, uniqueRepoIDs)
	if err != nil {
		return nil, err
	}
	byImplicitTag := map[string][]store.ListUnfinalizedReleasedTagsRow{}
	for _, t := range implicitTags {
		byImplicitTag[t.RepoID] = append(byImplicitTag[t.RepoID], t)
	}
	freeze := map[string]Freeze{}
	for _, c := range counters {
		freeze[c.RepoID] = Freeze{int(c.FreezeThreshold), c.FreezeSource}
	}
	qualified := map[string]string{}
	if len(behind) > 0 {
		names, err := q.QualifiedIDsOf(ctx, behind)
		if err != nil {
			return nil, err
		}
		for _, n := range names {
			qualified[n.ID] = n.QualifiedID
		}
	}
	next, err := q.QueuedNextOf(ctx, reqIDs)
	if err != nil {
		return nil, err
	}
	nextOf := map[string]store.QueuedNextOfRow{}
	for _, n := range next {
		nextOf[*n.QueuedBehind] = n
	}
	histRows, err := q.RecentFinalizedForTiming(ctx, store.RecentFinalizedForTimingParams{
		RepoIds: uniqueRepoIDs,
		PerRepo: p95SampleSize,
	})
	if err != nil {
		return nil, err
	}
	timingIDs := slices.Clone(reqIDs)
	var approvedCheckIDs []string
	for _, h := range histRows {
		if !seenReqs[h.ID] {
			seenReqs[h.ID] = true
			timingIDs = append(timingIDs, h.ID)
		}
		if h.ApprovalRequired && h.VerdictUpdatedAt != nil {
			approvedCheckIDs = append(approvedCheckIDs, h.ID)
		}
	}
	clock := s.queueOf().Clock()
	timing, err := readTimingFacts(ctx, q, timingIDs, inProgressIDs, approvedCheckIDs)
	if err != nil {
		return nil, err
	}
	p95ByRepo := repoP95ReleaseSeconds(histRows, timing)
	gates, err := readGateFacts(ctx, q, rows, bySource)
	if err != nil {
		return nil, err
	}
	threads, err := readThreadFacts(ctx, q, reqIDs)
	if err != nil {
		return nil, err
	}
	releases, err := readReleases(ctx, q, rows)
	if err != nil {
		return nil, err
	}
	runs, err := readPhaseRuns(ctx, q, rows, releases)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		v := View{
			ID: r.ID, QualifiedID: r.QualifiedID, ProjectID: r.ProjectID, ProjectSlug: r.ProjectSlug, RepoID: r.RepoID, RepoName: r.RepoName,
			BackingBranch: r.FoldBranch, MergedSha: r.MergedSha, State: r.State, Detail: r.Detail,
			QueuedBehind: r.QueuedBehind, Participants: nonNil(byParticipant[r.ID]), ParticipantDetails: append([]ParticipantView{}, named[r.ID]...),
			Automatic: len(byParticipant[r.ID]) > 0 && !askedFor[r.ID], SourceMoves: []MoveView{},
			CreatedAt: events.Raw(r.CreatedAt), UpdatedAt: events.Raw(r.UpdatedAt),
			AttemptStartedAt: events.Raw(r.AttemptStartedAt), AttemptFinishedAt: instantOf(r.AttemptFinishedAt),
		}
		v.ReleaseRequestDto.State = enum.Raw(r.State)
		if r.QueuedBehind != nil {
			if name, ok := qualified[*r.QueuedBehind]; ok {
				v.QueuedBehindQualifiedID = &name
			}
		}
		if r.SupersededBy != nil {
			if name, ok := qualified[*r.SupersededBy]; ok {
				v.SupersededByQualifiedID = name
			}
		}
		if n, ok := nextOf[r.ID]; ok {
			v.QueuedNextQualifiedID = &n.QualifiedID
		}
		if len(r.Conflict) > 0 {
			var c conflictView
			if json.Unmarshal(r.Conflict, &c) == nil {
				v.Conflict = &c
			}
		}
		srcs := ordered(bySource[r.ID], r.MainBranch)
		tags := byImplicitTag[r.RepoID]
		v.Sources = make([]SourceView, 0, len(srcs)+len(tags))
		features := 0
		for i, src := range srcs {
			v.Sources = append(v.Sources, SourceView{
				Kind: "BRANCH", Name: src.Branch, Ref: "refs/heads/" + src.Branch, Priority: src.Priority,
				AddedBy: src.AddedBy, AddedByAgentID: src.AddedByAgentID, Feature: src.Feature, ExplicitJoin: src.ExplicitJoin, HeadSha: src.HeadSha,
				Implicit: false,
			})
			if src.Feature {
				features++
			}
			// Show unfinalized released tags right after main on open requests,
			// matching fold order (Java ReleaseRequests.implicitFor).
			if i == 0 && isOpen(r) {
				for _, t := range tags {
					if t.RequestID == r.ID || t.Tag == "" {
						continue
					}
					v.Sources = append(v.Sources, SourceView{
						Kind: "RELEASED_TAG", Name: t.Tag, Ref: "refs/tags/" + t.Tag,
						Implicit: true, Priority: DefaultPriority, HeadSha: t.ReleaseSha,
						AddedBy: nil, AddedByAgentID: nil, Feature: false, ExplicitJoin: false,
					})
				}
			}
		}
		v.Priority = priorityOfSources(srcs)
		f, ok := freeze[r.RepoID]
		if !ok {
			f = Freeze{DefaultFreeze, FromPlatform}
		}
		v.FeatureFreeze = FreezeView{
			Features: int32(features), Threshold: int32(f.Threshold), Source: f.Source,
			Frozen: r.QueuedBehind == nil && isOpen(r) && r.State != Queued && f.freezes(features),
		}
		for _, m := range moves {
			if m.FromRequest == r.ID || m.ToRequest == r.ID {
				v.SourceMoves = append(v.SourceMoves, MoveView{
					Branch: m.Branch, FromQualifiedID: m.FromQualifiedID, ToQualifiedID: m.ToQualifiedID,
					MovedBy: m.MovedBy, MovedByAgentID: m.MovedByAgentID, Reason: m.Reason, MovedAt: events.Raw(m.MovedAt),
				})
			}
		}
		if err := s.gatesView(ctx, r, gates, &v); err != nil {
			return nil, err
		}
		threadsView(r, threads, &v)
		releaseView(r, releases[r.ID], &v)
		s.pipelineView(ctx, r, releases[r.ID], runs[r.ID], &v, askDeploy)
		if r.TimingValid {
			v.ReleaseSeconds = releaseSeconds(v, timing)
		}
		v.P95ReleaseSeconds = p95ByRepo[r.RepoID]
		v.Timing = liveTiming(v, timing, clock)
		sum, live := places[r.ID]
		rf := facts[r.ID]
		v.Queue, v.created, v.updated = placeOf(v, rf, sum, live), r.CreatedAt, r.UpdatedAt
		v.rank, v.live = sum.Rank, live && sum.Group == v.Queue.Group && v.Queue.Group != queue.Finished
		v.Placement = placementOf(v, rf, sum, live)
		if v.Now = queue.Now(v.Placement); v.Now == nil {
			v.Now = v.Queue.Reason
		}
		out = append(out, v)
	}
	return out, nil
}

// withParticipant adds p to list. An agent whose token was renewed takes part
// under each token's name; it is added once, under the first (qits-5274).
func withParticipant(list []ParticipantView, p store.ReleaseRequestParticipant) []ParticipantView {
	if p.AgentID != nil && slices.ContainsFunc(list, func(v ParticipantView) bool { return text(v.AgentID) == *p.AgentID }) {
		return list
	}
	return append(list, ParticipantView{Name: p.Principal, AgentID: p.AgentID})
}

// ordered puts main first, the others in the order they were added.
func ordered(sources []store.ReleaseRequestSource, main string) []store.ReleaseRequestSource {
	out := make([]store.ReleaseRequestSource, 0, len(sources))
	for _, s := range sources {
		if s.Branch == main {
			out = append(out, s)
		}
	}
	for _, s := range sources {
		if s.Branch != main {
			out = append(out, s)
		}
	}
	return out
}

// MayRerun resolves the request whose fold's build a caller asks to run
// again, and admits the caller by the rerun's rule (ruleRerun).
func (s *Service) MayRerun(ctx context.Context, repoID, ref string, c Caller) (View, error) {
	return s.may(ctx, ruleRerun, repoID, ref, c)
}

// MaySteer is MayRerun for the cancel of a step and the move to another
// node, by their own rule (ruleSteer).
func (s *Service) MaySteer(ctx context.Context, repoID, ref string, c Caller) (View, error) {
	return s.may(ctx, ruleSteer, repoID, ref, c)
}

func (s *Service) may(ctx context.Context, rule rule, repoID, ref string, c Caller) (View, error) {
	r, err := resolve(ctx, s.queries(), repoID, ref)
	if err != nil {
		return View{}, err
	}
	if err := c.admitRequest(ctx, s.queries(), rule, r, ""); err != nil {
		return View{}, err
	}
	return s.view(ctx, r.ID)
}

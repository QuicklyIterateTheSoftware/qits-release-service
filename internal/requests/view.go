package requests

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/failures"
	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// View is one request as the API answers it: the Java ReleaseRequestDto's
// names for what this model has. The gate, approval, automation and release
// fields come with their features.
type View struct {
	ID          string `json:"id"`
	QualifiedID string `json:"qualifiedId"`
	// ProjectID is for this service only: the answer names the project by its
	// slug.
	ProjectID               string        `json:"-"`
	ProjectSlug             *string       `json:"projectSlug"`
	RepoID                  string        `json:"repoId"`
	RepoName                *string       `json:"repoName"`
	BackingBranch           string        `json:"backingBranch"`
	Sources                 []SourceView  `json:"sources"`
	Priority                string        `json:"priority"`
	MergedSha               *string       `json:"mergedSha"`
	State                   string        `json:"state"`
	Detail                  *string       `json:"detail"`
	Conflict                *conflictView `json:"conflict"`
	QueuedBehind            *string       `json:"queuedBehind"`
	QueuedBehindQualifiedID *string       `json:"queuedBehindQualifiedId"`
	QueuedNext              *string       `json:"queuedNext"`
	QueuedNextQualifiedID   *string       `json:"queuedNextQualifiedId"`
	SupersededBy            *string       `json:"supersededBy,omitempty"`
	SupersededByQualifiedID *string       `json:"supersededByQualifiedId,omitempty"`
	FeatureFreeze           FreezeView    `json:"featureFreeze"`
	Participants            []string      `json:"participants"`
	SourceMoves             []MoveView    `json:"sourceMoves"`
	CreatedAt               string        `json:"createdAt"`
	UpdatedAt               string        `json:"updatedAt"`
	AttemptStartedAt        string        `json:"attemptStartedAt"`
	AttemptFinishedAt       *string       `json:"attemptFinishedAt"`
	// ReleaseSeconds is the release time of the latest attempt in seconds
	// (qits-3996, releaseTiming): from its latest trigger (a fold that
	// landed, a rerun, a retry) until main took the release, or until the
	// attempt ended; queue waits and approval waits left out. Null while the
	// attempt runs.
	ReleaseSeconds *int64 `json:"releaseSeconds"`
	// P95ReleaseSeconds is the repository's historical p95 release duration
	// in whole seconds (qits-4160), computed from up to the newest 25
	// finalized releases using the same non-wait attempt timing. Null when
	// the repository has no completed releases.
	P95ReleaseSeconds *int64 `json:"p95ReleaseSeconds"`
	// Timing is the live timing of an in-progress attempt for client-side
	// duration calculation without re-fetching (qits-4160): accumulated
	// active work seconds so far (excluding queue and approval waits), the
	// start of the current active work segment (null when ended or paused),
	// and per-step elapsed durations.
	Timing TimingView `json:"timing"`

	// The fold's gates and approval (qits-3377), the Java DTO's names.
	QualityGates         []QualityGateView `json:"qualityGates"`
	BuildVerdict         *VerdictView      `json:"buildVerdict"`
	ApprovalRequired     bool              `json:"approvalRequired"`
	ApprovalState        *string           `json:"approvalState"`
	ApprovedBy           *string           `json:"approvedBy"`
	ApprovedAt           *string           `json:"approvedAt"`
	ApprovalNote         *string           `json:"approvalNote"`
	ApprovalRequirements []RequirementView `json:"approvalRequirements"`

	// The release (qits-3379), the Java DTO's names: the version once
	// tagged, the tagged commit, when main took it, whether a failed
	// release is tried again, and the deploy hold.
	Version          *string `json:"version"`
	ReleasedSha      *string `json:"releasedSha"`
	MergedToMainAt   *string `json:"mergedToMainAt"`
	Retryable        bool    `json:"retryable"`
	DeployHold       bool    `json:"deployHold"`
	DeployHoldBy     *string `json:"deployHoldBy"`
	DeployHoldAt     *string `json:"deployHoldAt"`
	DeployHoldReason *string `json:"deployHoldReason"`
	// Release is the release of the request's current fold (new): its
	// mode, stage and plan, null until that fold has one (an earlier
	// fold's release is in GET …/builds). A shadow release shows here what
	// it would have done.
	Release *ReleaseView `json:"release"`
	// Pipeline is the phases of the request's current fold (QA, PUBLISH,
	// and DEPLOY when the release deploys) and the gates between them
	// (Java ReleasePipelineDto).
	Pipeline *PipelineView `json:"pipeline"`
	// Queue is where the request stands in the order the platform runs
	// work (qits-3953); the lists answer in that order.
	Queue queue.Place `json:"queue"`
	// Placement is where an open request runs and what it does there: its
	// node, its container and the step it runs now or what it waits for
	// (qits-3961); every field null once it ended.
	Placement queue.Placement `json:"placement"`
	// Now is Placement in one line, else the queue's reason; null once it ended.
	Now *string `json:"now"`

	// created and updated order the lists.
	created, updated time.Time
	// rank is the request's place among those with live steps; live says
	// it has one.
	rank int
	live bool
}

// ReleaseView is one release of a fold (release_release).
type ReleaseView struct {
	FoldSha       string          `json:"foldSha"`
	Mode          string          `json:"mode"`
	Stage         string          `json:"stage"`
	Version       string          `json:"version"`
	GoVersion     *string         `json:"goVersion"`
	Tag           string          `json:"tag"`
	Plan          json.RawMessage `json:"plan"`
	Attempts      int32           `json:"attempts"`
	ReleaseSha    *string         `json:"releaseSha"`
	TaggedAt      *string         `json:"taggedAt"`
	PublishState  *string         `json:"publishState"`
	PublishDetail *string         `json:"publishDetail"`
	DeployState   *string         `json:"deployState"`
	DeployDetail  *string         `json:"deployDetail"`
	MergedSha     *string         `json:"mergedSha"`
	MergedAt      *string         `json:"mergedAt"`
	Detail        *string         `json:"detail"`
	CreatedAt     string          `json:"createdAt"`
	UpdatedAt     string          `json:"updatedAt"`
}

// releaseView adds the request's release fields and the release of its
// current fold, returning the release row (or nil when the fold has none
// yet). A release of an earlier fold is history (Builds), never the
// request's status (qits-3929): the version and retryable it left on the
// request are shown only while the current fold's release carries them.
func releaseView(ctx context.Context, q *store.Queries, r store.ReleaseRequest, v *View) (*store.ReleaseRelease, error) {
	v.DeployHold, v.DeployHoldBy, v.DeployHoldReason = r.DeployHold, r.DeployHoldBy, r.DeployHoldReason
	v.DeployHoldAt = instantOf(r.DeployHoldAt)
	rel, err := currentRelease(ctx, q, r)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if r.Version != nil && *r.Version == rel.Version {
		v.Version = r.Version
	}
	v.Retryable = r.Retryable
	if rel.TaggedAt != nil {
		v.ReleasedSha = rel.ReleaseSha
	}
	v.MergedToMainAt = instantOf(rel.MergedAt)
	v.Release = releaseViewOf(rel)
	return &rel, nil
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
		CreatedAt: events.Instant(rel.CreatedAt), UpdatedAt: events.Instant(rel.UpdatedAt)}
}

func instantOf(t *time.Time) *string {
	if t == nil {
		return nil
	}
	return ptr(events.Instant(*t))
}

// QualityGateView is one gate of the fold (Java ReleaseQualityGateDto).
// The build's steps are the standing checkout's: GET …/steps reads them.
type QualityGateView struct {
	Kind     string   `json:"kind"`
	Label    string   `json:"label"`
	Position string   `json:"position"`
	State    string   `json:"state"`
	Detail   *string  `json:"detail"`
	Checks   []string `json:"checks"`
	RunID    *string  `json:"runId"`
	Link     *string  `json:"link"`
	// Failures are what failed in the step that turned a BUILD gate red,
	// read from its log: the failing tests or the compiler errors
	// (qits-4026). Empty for every other gate, and when the log names none.
	Failures failures.List `json:"failures"`
}

// VerdictView is the build verdict of the fold (new; Java reads qits-ci's).
type VerdictView struct {
	Sha       string  `json:"sha"`
	State     string  `json:"state"`
	Reason    *string `json:"reason"`
	StepRunID *int64  `json:"stepRunId"`
	Detail    *string `json:"detail"`
	// Failures are what failed in the step StepRunID names, when the
	// verdict is RED (qits-4026).
	Failures  failures.List `json:"failures"`
	UpdatedAt string        `json:"updatedAt"`
}

// RequirementView is one approval requirement of the fold (Java
// ApprovalRequirementDto).
type RequirementView struct {
	ID              string         `json:"id"`
	Reason          string         `json:"reason"`
	Admits          []string       `json:"admits"`
	ExcludesAuthors bool           `json:"excludesAuthors"`
	Detail          []string       `json:"detail"`
	Satisfied       bool           `json:"satisfied"`
	SatisfiedBy     *SatisfiedView `json:"satisfiedBy"`
}

// SatisfiedView is the approval that satisfied a requirement.
type SatisfiedView struct {
	Approver string   `json:"approver"`
	Roles    []string `json:"roles"`
	At       string   `json:"at"`
	// Kind and MergedSha (qits-4032) are the approval's kind and the fold
	// it was given at: a REQUEST approval carried from an earlier fold names
	// that fold, not the current one.
	Kind      string `json:"kind"`
	MergedSha string `json:"mergedSha"`
}

// SourceView is one source: either a named branch or an implicit
// RELEASED_TAG for an unfinalized release of the repository.
type SourceView struct {
	Kind         string  `json:"kind"`
	Name         string  `json:"name"`
	Ref          string  `json:"ref"`
	Implicit     bool    `json:"implicit"`
	Priority     string  `json:"priority"`
	AddedBy      *string `json:"addedBy"`
	Feature      bool    `json:"feature"`
	ExplicitJoin bool    `json:"explicitJoin"`
	// HeadSha is the branch's commit in the last fold that used it.
	HeadSha *string `json:"headSha"`
}

// FreezeView is the feature freeze of the request's repository.
type FreezeView struct {
	Features  int    `json:"features"`
	Threshold int    `json:"threshold"`
	Frozen    bool   `json:"frozen"`
	Source    string `json:"source"`
}

// MoveView is one source moved into or out of the request.
type MoveView struct {
	Branch          string  `json:"branch"`
	FromQualifiedID string  `json:"fromQualifiedId"`
	ToQualifiedID   string  `json:"toQualifiedId"`
	MovedBy         *string `json:"movedBy"`
	Reason          string  `json:"reason"`
	MovedAt         string  `json:"movedAt"`
}

// conflictView is the githost's merge-conflict answer, as the Java
// MergeConflictDto names it.
type conflictView struct {
	Target    string           `json:"target"`
	Conflicts []conflictedPath `json:"conflicts"`
}

type conflictedPath struct {
	Path    string  `json:"path"`
	Head    string  `json:"head"`
	HeadSha string  `json:"headSha"`
	Reason  string  `json:"reason"`
	Kind    string  `json:"kind"`
	Base    *string `json:"base"`
	Ours    *string `json:"ours"`
	Theirs  *string `json:"theirs"`
}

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
	views, err := s.render(ctx, s.queries(), filterListing(rows, keep, recentFinalized), false)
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
	// Limit keeps the first ones of the list; 0 keeps all.
	Limit int
}

// ListProject reads a project's requests (its id or slug), most recently
// changed first. Without a state it is the open ones (including RELEASED) plus
// the last RecentFinalizedLimit finalized requests (Java ReleaseRequests.listByProject).
// Without a limit or a repository it answers at most the ProjectEndedLimit
// newest ended requests, and every open one.
func (s *Service) ListProject(ctx context.Context, project string, l ProjectList) ([]View, error) {
	var views []View
	if l.Last {
		if l.State != "" {
			return nil, refuse(http.StatusBadRequest, "last takes no state: it is each repository's last release request.")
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
		var rows []store.ReleaseRequest
		if l.Repository != "" {
			recentFinalized = false
			rows, err = s.queries().ListRepositoryRequests(ctx, l.Repository)
			rows = slices.DeleteFunc(rows, func(r store.ReleaseRequest) bool { return r.ProjectID != project && text(r.ProjectSlug) != project })
		} else {
			rows, err = s.queries().ListProjectRequests(ctx, project)
		}
		if err != nil {
			return nil, err
		}
		rows = filterListing(rows, keep, recentFinalized)
		wanted := -1 // every ended request
		switch {
		case l.Limit > 0:
			wanted = l.Limit
		case l.Repository == "":
			wanted = ProjectEndedLimit
		}
		if views, err = s.render(ctx, s.queries(), keepEnded(rows, wanted, l.Limit > 0), false); err != nil {
			return nil, err
		}
		queueOrder(views)
	}
	if l.Limit > 0 && len(views) > l.Limit {
		views = views[:l.Limit]
	}
	return views, nil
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
	return s.render(ctx, s.queries(), rows, false)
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
	views, err := s.render(ctx, q, []store.ReleaseRequest{r}, true)
	if err != nil {
		return View{}, err
	}
	return views[0], nil
}

// render builds the views of rows, with a few queries for all of them.
func (s *Service) render(ctx context.Context, q *store.Queries, rows []store.ReleaseRequest, askDeploy bool) ([]View, error) {
	out := make([]View, 0, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	places, err := s.summaries(ctx, q, rows)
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
	for _, p := range participants {
		byParticipant[p.RequestID] = append(byParticipant[p.RequestID], p.Principal)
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
	for _, r := range rows {
		v := View{
			ID: r.ID, QualifiedID: r.QualifiedID, ProjectID: r.ProjectID, ProjectSlug: r.ProjectSlug, RepoID: r.RepoID, RepoName: r.RepoName,
			BackingBranch: r.FoldBranch, MergedSha: r.MergedSha, State: r.State, Detail: r.Detail,
			QueuedBehind: r.QueuedBehind, Participants: nonNil(byParticipant[r.ID]), SourceMoves: []MoveView{},
			CreatedAt: events.Instant(r.CreatedAt), UpdatedAt: events.Instant(r.UpdatedAt),
			AttemptStartedAt: events.Instant(r.AttemptStartedAt), AttemptFinishedAt: instantOf(r.AttemptFinishedAt),
		}
		if r.QueuedBehind != nil {
			if name, ok := qualified[*r.QueuedBehind]; ok {
				v.QueuedBehindQualifiedID = &name
			}
		}
		if r.SupersededBy != nil {
			v.SupersededBy = r.SupersededBy
			if name, ok := qualified[*r.SupersededBy]; ok {
				v.SupersededByQualifiedID = &name
			}
		}
		if n, ok := nextOf[r.ID]; ok {
			v.QueuedNext, v.QueuedNextQualifiedID = &n.ID, &n.QualifiedID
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
				AddedBy: src.AddedBy, Feature: src.Feature, ExplicitJoin: src.ExplicitJoin, HeadSha: src.HeadSha,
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
			Features: features, Threshold: f.Threshold, Source: f.Source,
			Frozen: r.QueuedBehind == nil && isOpen(r) && r.State != Queued && f.freezes(features),
		}
		for _, m := range moves {
			if m.FromRequest == r.ID || m.ToRequest == r.ID {
				v.SourceMoves = append(v.SourceMoves, MoveView{
					Branch: m.Branch, FromQualifiedID: m.FromQualifiedID, ToQualifiedID: m.ToQualifiedID,
					MovedBy: m.MovedBy, Reason: m.Reason, MovedAt: events.Instant(m.MovedAt),
				})
			}
		}
		if err := s.gatesView(ctx, q, r, &v); err != nil {
			return nil, err
		}
		if err := threadsView(ctx, q, r, &v); err != nil {
			return nil, err
		}
		rel, err := releaseView(ctx, q, r, &v)
		if err != nil {
			return nil, err
		}
		if err := s.pipelineView(ctx, q, r, rel, &v, askDeploy); err != nil {
			return nil, err
		}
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
		if v.Now = v.Placement.Now(); v.Now == nil {
			v.Now = v.Queue.Reason
		}
		out = append(out, v)
	}
	return out, nil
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
	if err := c.admitRequest(ctx, s.queries(), rule, r); err != nil {
		return View{}, err
	}
	return s.view(ctx, r.ID)
}

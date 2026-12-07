package requests

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// View is one request as the API answers it: the Java ReleaseRequestDto's
// names for what this model has. The gate, approval, automation and release
// fields come with their features.
type View struct {
	ID                      string        `json:"id"`
	QualifiedID             string        `json:"qualifiedId"`
	ProjectID               string        `json:"projectId"`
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
	FeatureFreeze           FreezeView    `json:"featureFreeze"`
	Participants            []string      `json:"participants"`
	SourceMoves             []MoveView    `json:"sourceMoves"`
	CreatedAt               string        `json:"createdAt"`
	UpdatedAt               string        `json:"updatedAt"`
}

// SourceView is one source. Every source is a named branch: the released
// tags of the Java flow come with qits-3379.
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
		return View{}, refuse(http.StatusNotFound, "No release request %s in project %s.", ref, project)
	}
	if err != nil {
		return View{}, err
	}
	return s.view(ctx, r.ID)
}

// List reads a repository's requests, newest first. state is "" for the
// open ones, "all", or one state's name.
func (s *Service) List(ctx context.Context, repoID, state string) ([]View, error) {
	keep, err := stateFilter(state)
	if err != nil {
		return nil, err
	}
	rows, err := s.queries().ListRepositoryRequests(ctx, repoID)
	if err != nil {
		return nil, err
	}
	return s.render(ctx, s.queries(), filter(rows, keep))
}

// ListProject reads a project's requests (its id or slug), most recently
// changed first.
func (s *Service) ListProject(ctx context.Context, project, state string) ([]View, error) {
	keep, err := stateFilter(state)
	if err != nil {
		return nil, err
	}
	rows, err := s.queries().ListProjectRequests(ctx, project)
	if err != nil {
		return nil, err
	}
	return s.render(ctx, s.queries(), filter(rows, keep))
}

func stateFilter(state string) ([]string, error) {
	switch w := strings.ToUpper(strings.TrimSpace(state)); {
	case w == "":
		return OpenStates, nil
	case w == "ALL":
		return AllStates, nil
	case slices.Contains(AllStates, w):
		return []string{w}, nil
	}
	return nil, refuse(http.StatusBadRequest, "state must be all or one of %s, not %q.", strings.Join(AllStates, ", "), state)
}

func filter(rows []store.ReleaseRequest, keep []string) []store.ReleaseRequest {
	out := rows[:0]
	for _, r := range rows {
		if slices.Contains(keep, r.State) {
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
	views, err := s.render(ctx, q, []store.ReleaseRequest{r})
	if err != nil {
		return View{}, err
	}
	return views[0], nil
}

// render builds the views of rows, with a few queries for all of them.
func (s *Service) render(ctx context.Context, q *store.Queries, rows []store.ReleaseRequest) ([]View, error) {
	out := make([]View, 0, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	var reqIDs, repoIDs, behind []string
	for _, r := range rows {
		reqIDs = append(reqIDs, r.ID)
		repoIDs = append(repoIDs, r.RepoID)
		if r.QueuedBehind != nil {
			behind = append(behind, *r.QueuedBehind)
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
	for _, r := range rows {
		v := View{
			ID: r.ID, QualifiedID: r.QualifiedID, ProjectID: r.ProjectID, RepoID: r.RepoID, RepoName: r.RepoName,
			BackingBranch: r.FoldBranch, MergedSha: r.MergedSha, State: r.State, Detail: r.Detail,
			QueuedBehind: r.QueuedBehind, Participants: nonNil(byParticipant[r.ID]), SourceMoves: []MoveView{},
			CreatedAt: events.Instant(r.CreatedAt), UpdatedAt: events.Instant(r.UpdatedAt),
		}
		if r.QueuedBehind != nil {
			if name, ok := qualified[*r.QueuedBehind]; ok {
				v.QueuedBehindQualifiedID = &name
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
		features := 0
		for _, src := range srcs {
			v.Sources = append(v.Sources, SourceView{
				Kind: "BRANCH", Name: src.Branch, Ref: "refs/heads/" + src.Branch, Priority: src.Priority,
				AddedBy: src.AddedBy, Feature: src.Feature, ExplicitJoin: src.ExplicitJoin, HeadSha: src.HeadSha,
			})
			if src.Feature {
				features++
			}
		}
		if v.Sources == nil {
			v.Sources = []SourceView{}
		}
		v.Priority = priorityOfSources(srcs)
		f, ok := freeze[r.RepoID]
		if !ok {
			f = Freeze{DefaultFreeze, FromPlatform}
		}
		v.FeatureFreeze = FreezeView{
			Features: features, Threshold: f.Threshold, Source: f.Source,
			Frozen: r.QueuedBehind == nil && open(r.State) && r.State != Queued && f.freezes(features),
		}
		for _, m := range moves {
			if m.FromRequest == r.ID || m.ToRequest == r.ID {
				v.SourceMoves = append(v.SourceMoves, MoveView{
					Branch: m.Branch, FromQualifiedID: m.FromQualifiedID, ToQualifiedID: m.ToQualifiedID,
					MovedBy: m.MovedBy, Reason: m.Reason, MovedAt: events.Instant(m.MovedAt),
				})
			}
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

// Commits is what the request's fold holds: the Java
// ReleaseRequestCommitsDto's names.
type Commits struct {
	MergedSha   *string      `json:"mergedSha"`
	Commits     []Commit     `json:"commits"`
	Detail      *string      `json:"detail"`
	FoldParents []FoldParent `json:"foldParents"`
	Sources     []FoldSource `json:"sources"`
}

// Commit is one commit of the fold.
type Commit struct {
	Hash      string   `json:"hash"`
	ShortHash string   `json:"shortHash"`
	Author    *string  `json:"author"`
	Email     *string  `json:"email"`
	Date      *string  `json:"date"`
	Message   string   `json:"message"`
	Files     []string `json:"files"`
	Parents   []string `json:"parents"`
	Fold      bool     `json:"fold"`
}

// FoldParent is one parent of the fold commit and the source it stands for.
type FoldParent struct {
	SHA    string  `json:"sha"`
	Role   string  `json:"role"`
	Source *string `json:"source"`
	Ref    *string `json:"ref"`
}

// FoldSource is one source of the fold and its commit in it.
type FoldSource struct {
	Name   string  `json:"name"`
	Kind   string  `json:"kind"`
	Ref    string  `json:"ref"`
	TipSha *string `json:"tipSha"`
}

// noLog says why only the fold commit is listed.
const noLog = "The githost serves no commit log yet, so only the fold's own commit is listed."

// CommitsOf reads what the request's fold holds. The githost has no log
// API, so the list is the fold commit alone, read from the fold branch,
// with its parents named after their sources.
func (s *Service) CommitsOf(ctx context.Context, repoID, ref string) (Commits, error) {
	q := s.queries()
	r, err := resolve(ctx, q, repoID, ref)
	if err != nil {
		return Commits{}, err
	}
	out := Commits{MergedSha: r.MergedSha, Commits: []Commit{}, FoldParents: []FoldParent{}, Sources: []FoldSource{}}
	if r.MergedSha == nil {
		out.Detail = ptr("Nothing is folded yet.")
		return out, nil
	}
	fold, err := q.LatestLandedFold(ctx, r.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Commits{}, err
	}
	var heads []head
	_ = json.Unmarshal(fold.Heads, &heads)
	for _, h := range heads {
		out.Sources = append(out.Sources, FoldSource{Name: h.Branch, Kind: "BRANCH", Ref: "refs/heads/" + h.Branch, TipSha: h.SHA})
	}
	b, err := s.Githost.Branch(ctx, r.RepoID, r.FoldBranch)
	switch {
	case errors.Is(err, githost.ErrNotFound):
		out.Detail = ptr("The fold branch " + r.FoldBranch + " is not in the githost any more.")
		return out, nil
	case err != nil:
		return Commits{}, errors.Join(ErrGithost, err)
	case b.SHA != *r.MergedSha:
		out.Detail = ptr("The fold branch has moved past the request's fold; read again once it has folded.")
		return out, nil
	}
	merge := len(b.Parents) > 1
	out.Commits = append(out.Commits, Commit{
		Hash: b.SHA, ShortHash: b.SHA[:min(7, len(b.SHA))], Message: b.Message, Files: []string{},
		Parents: nonNil(b.Parents), Fold: merge,
	})
	if merge {
		for _, p := range b.Parents {
			fp := FoldParent{SHA: p, Role: "SOURCE"}
			for _, h := range heads {
				if h.SHA != nil && *h.SHA == p {
					fp.Source, fp.Ref = ptr(h.Branch), ptr("refs/heads/"+h.Branch)
					if h.Branch == r.MainBranch {
						fp.Role = "MAIN"
					}
					break
				}
			}
			out.FoldParents = append(out.FoldParents, fp)
		}
	}
	out.Detail = ptr(noLog)
	return out, nil
}

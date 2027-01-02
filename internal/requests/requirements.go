package requests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"gopkg.in/yaml.v3"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/reviewpaths"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// Requirement is one approval a fold needs (Java ApprovalRequirement): who
// it admits, and whether the request's own authors are refused.
type Requirement struct {
	ID              string   `json:"id"`
	Reason          string   `json:"reason"`
	Admits          []string `json:"admits"`
	ExcludesAuthors bool     `json:"excludesAuthors"`
	// Detail names what made it: the paths, as Java's detail list.
	Detail []string `json:"detail"`
	// Items are the whole of what made it, which Detail may cut short: the
	// paths, for config-directory and review-paths each with the hash of its
	// change (changeItems). Empty where nothing but the requirement itself is
	// approved, nil where the list of changes was cut off or invalid (qits-5220).
	Items []string `json:"-"`
	// Position orders the requirements, as Java's source order.
	Position int `json:"-"`
}

// The requirements this service reads, by the Java source each ports
// (domain/.../control/approval/*Source.java). Java's
// artifact-declarations (a declarations-only release.yml change, which an
// agent may approve too) is not ported: such a change needs the stricter
// config-directory, a person's approval.
const (
	reqManualReview    = "manual-review"
	reqConfigDirectory = "config-directory"
	reqReviewPaths     = "review-paths"
	reqNoChanges       = "no-changes"
	reqContractPrefix  = "contract:"
)

// configDir is the directory whose change needs a person (ConfigDirectorySource).
const configDir = ".config/qits/"

// goldenMastersDir is where a repository records what its APIs answer;
// consumers in other projects build their pacts from it.
const goldenMastersDir = "golden-masters/"

// refreshRequirements makes the stored requirements of r's fold at sha the
// ones it needs now: it reads them when they were never read, and again when
// the fold's base is another commit than the one they were read against. A
// fold keeps its commit when main reaches one it holds already, such as an
// earlier release that finalized (qits-5220). A request that owes a fold keeps
// what is stored, as its base is about to change with the fold. A githost that
// cannot be read is ErrGithost: the fold waits, and nothing may be decided on
// it yet.
//
// It answers no requirements: a decision is judged by the ones readingAt finds
// under the repository's lock, which replaceReading takes too.
func (s *Service) refreshRequirements(ctx context.Context, r store.ReleaseRequest, sha string) error {
	stored, err := readingAt(ctx, s.queries(), r.ID, sha)
	if err != nil || stored != nil && r.FoldOwedAt != nil {
		return err
	}
	heads, err := s.headsOf(ctx, r.ID, sha)
	if err != nil {
		return err
	}
	base, err := s.baseOf(ctx, r, heads)
	if err != nil {
		return fmt.Errorf("%w: the base of %s: %v", ErrGithost, short(sha), err)
	}
	if stored != nil && stored.base == base.SHA {
		return nil
	}
	reqs, err := s.readRequirements(ctx, r, sha, base.SHA)
	if err != nil {
		return err
	}
	return s.replaceReading(ctx, r, stored, reading{sha: sha, base: base.SHA, reqs: reqs})
}

// readingAt is the stored reading of the request's fold at sha; nil when its
// requirements are not read yet.
func readingAt(ctx context.Context, q *store.Queries, id, sha string) (*reading, error) {
	row, err := q.GetRequirementsReading(ctx, store.GetRequirementsReadingParams{RequestID: id, Sha: sha})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := q.ListRequirements(ctx, store.ListRequirementsParams{RequestID: id, Sha: sha})
	if err != nil {
		return nil, err
	}
	out := &reading{sha: sha, base: text(row.Base), reqs: make([]Requirement, 0, len(rows))}
	for _, row := range rows {
		out.reqs = append(out.reqs, requirementOf(row))
	}
	return out, nil
}

// requirementOf is a stored requirement.
func requirementOf(row store.ReleaseApprovalRequirement) Requirement {
	return Requirement{ID: row.RequirementID, Reason: row.Reason, Admits: row.Admits, ExcludesAuthors: row.ExcludesAuthors,
		Detail: row.Detail, Items: row.Items, Position: int(row.Position)}
}

// replaceReading stores now in the place of was, the reading it was made
// after; nil when there was none. It leaves the stored one alone when that is
// another by now, or the request moved on or owes a fold: the next pass
// compares again. What the desk was told of the fold is corrected with it.
func (s *Service) replaceReading(ctx context.Context, r store.ReleaseRequest, was *reading, now reading) error {
	var box outbox
	err := s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		cur, err := q.GetRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		stored, err := readingAt(ctx, q, r.ID, now.sha)
		if err != nil {
			return err
		}
		switch {
		case text(cur.MergedSha) != now.sha,
			(stored == nil) != (was == nil),
			stored != nil && (stored.base != was.base || cur.FoldOwedAt != nil):
			return nil
		}
		if err := storeReading(ctx, q, r.ID, now); err != nil || stored == nil {
			return err
		}
		return s.correctNotices(ctx, q, cur, now, &box)
	})
	if err != nil {
		return err
	}
	box.send(ctx)
	return nil
}

// storeReading replaces the rows of a fold's reading.
func storeReading(ctx context.Context, q *store.Queries, id string, at reading) error {
	if err := q.DeleteRequirements(ctx, store.DeleteRequirementsParams{RequestID: id, Sha: at.sha}); err != nil {
		return err
	}
	for _, r := range at.reqs {
		if err := q.InsertRequirement(ctx, store.InsertRequirementParams{RequestID: id, Sha: at.sha, RequirementID: r.ID,
			Position: int32(r.Position), Reason: r.Reason, Admits: r.Admits, ExcludesAuthors: r.ExcludesAuthors,
			Detail: nonNil(r.Detail), Items: r.Items}); err != nil {
			return err
		}
	}
	return q.MarkRequirementsRead(ctx, store.MarkRequirementsReadParams{RequestID: id, Sha: at.sha, ReadAt: now(), Base: &at.base})
}

// correctNotices makes what was announced of r's fold true of the reading that
// replaced another there. A requirement that is gone goes out as VOID. One that
// needs an approval anew, or that is back, forgets its notices, so the next
// evaluation announces it again.
func (s *Service) correctNotices(ctx context.Context, q *store.Queries, r store.ReleaseRequest, now reading, box *outbox) error {
	announced, err := q.ListNoticesAt(ctx, store.ListNoticesAtParams{RequestID: r.ID, Sha: now.sha})
	if err != nil || len(announced) == 0 {
		return err
	}
	decisions, err := s.decisionsAt(ctx, q, r, now.sha)
	if err != nil {
		return err
	}
	authors, err := authorsOf(ctx, q, r)
	if err != nil {
		return err
	}
	var needed, open []string
	for _, req := range now.reqs {
		needed = append(needed, req.ID)
	}
	for _, req := range standingOf(now, decisions, authors).openReqs() {
		open = append(open, req.ID)
	}
	for _, id := range announced {
		if slices.Contains(needed, id) {
			continue
		}
		gone := Requirement{ID: id, Reason: "main moved on, and the fold does not need it any more", Admits: []string{}}
		if err := s.announceRequirement(ctx, q, r, now.sha, gone, noticeVoid, nil, box); err != nil {
			return err
		}
	}
	if err := q.ForgetNotices(ctx, store.ForgetNoticesParams{RequestID: r.ID, Sha: now.sha, RequirementIds: nonNil(open),
		States: []string{noticeSatisfied, noticeDeclined}}); err != nil {
		return err
	}
	return q.ForgetNotices(ctx, store.ForgetNoticesParams{RequestID: r.ID, Sha: now.sha, RequirementIds: nonNil(needed), States: []string{noticeVoid}})
}

// readRequirements reads the requirements of r's fold at sha from the
// githost: the repository's settings at main, the platform's own wrapper's
// front_desk.delivery.approves (when delivery is enabled there), and what the fold
// changes against base (baseOf).
func (s *Service) readRequirements(ctx context.Context, r store.ReleaseRequest, sha, base string) ([]Requirement, error) {
	projectRepos, reposErr := s.Githost.ProjectRepositories(ctx, r.ProjectID)
	if reposErr != nil {
		s.log().Warn("the project's repositories could not be read", "project", r.ProjectID, "error", reposErr)
	}
	deskApproves := s.deskApprovesOf(ctx)

	var reqs []Requirement
	settings, found, err := s.readRepositorySettings(ctx, r)
	if err != nil {
		return nil, err
	}
	if found && settings.ParseErr != nil {
		// Fail closed to strictly person-only review with nil Items so desk
		// cannot bypass a broken settings file that may have held review-paths.
		reqs = append(reqs, Requirement{
			ID:       reqManualReview,
			Reason:   "could not parse " + repositorySettings + "; failing closed to manual person review",
			Admits:   []string{rolePerson},
			Items:    nil,
			Position: 100,
		})
	} else if settings.ManualReview {
		reqs = append(reqs, Requirement{ID: reqManualReview, Reason: "the repository asks a person to review every release (" + repositorySettings + ")",
			Admits: admitDesk([]string{rolePerson}, deskApproves[reqManualReview]), Items: []string{}, Position: 100})
	}
	// Every page (qits-4002): a fold past the githost's 2000 files is
	// judged by all of its paths, not by the first page with the rest
	// read as "cut off".
	changes, err := githost.AllChanges(ctx, s.Githost, r.RepoID, sha, base)
	if err != nil {
		return nil, fmt.Errorf("%w: the changes of %s: %v", ErrGithost, short(sha), err)
	}
	var paths []string
	for _, f := range changes.Files {
		paths = append(paths, f.Path)
		if f.OldPath != nil {
			paths = append(paths, *f.OldPath)
		}
	}
	under := func(dir string) []string {
		var out []string
		for _, p := range paths {
			if strings.HasPrefix(p, dir) && !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
		return out
	}
	// A cut-off list may hide any path: fail closed, as Java's display
	// reading does, with a person's review (never desk on a cut-off list).
	if touched := under(configDir); len(touched) > 0 || changes.Truncated {
		if changes.Truncated {
			touched = append(touched, "(the list of changes is cut off)")
		}
		reqs = append(reqs, Requirement{ID: reqConfigDirectory, Reason: "changes " + configDir + ", which decides how the repository releases",
			Admits: admitDesk([]string{rolePerson}, !changes.Truncated && deskApproves[reqConfigDirectory]), Detail: touched, Items: configItems(changes), Position: 200})
	}
	if settings.ParseErr == nil {
		if settings.ReviewPathsErr != nil {
			reqs = append(reqs, Requirement{
				ID:              reqReviewPaths,
				Reason:          "invalid review-paths in " + repositorySettings,
				Admits:          []string{rolePerson},
				ExcludesAuthors: false,
				Detail:          []string{settings.ReviewPathsErr.Error()},
				Items:           nil,
				Position:        300,
			})
		} else if effective := reviewpaths.EffectivePaths(settings.ReviewPaths); len(effective) > 0 {
			var matched []string
			seenMatched := map[string]bool{}
			for _, p := range paths {
				if reviewpaths.Matches(effective, p) && !seenMatched[p] {
					seenMatched[p] = true
					matched = append(matched, p)
				}
			}
			slices.Sort(matched)
			if len(matched) > 0 || changes.Truncated {
				detail := matched
				if changes.Truncated {
					detail = append(detail, "(the list of changes is cut off)")
				}
				matchChange := func(f githost.FileChange) bool {
					return reviewpaths.Matches(effective, f.Path) || f.OldPath != nil && reviewpaths.Matches(effective, *f.OldPath)
				}
				reqs = append(reqs, Requirement{
					ID:              reqReviewPaths,
					Reason:          "changes paths requiring manual review (" + repositorySettings + ")",
					Admits:          []string{rolePerson},
					ExcludesAuthors: false,
					Detail:          detail,
					Items:           changeItems(changes, matchChange),
					Position:        300,
				})
			}
		}
	}
	if len(paths) == 0 && !changes.Truncated {
		reqs = append(reqs, Requirement{ID: reqNoChanges, Reason: "the fold adds nothing to " + r.MainBranch,
			Admits: admitDesk([]string{rolePerson}, deskApproves[reqNoChanges]), Items: []string{}, Position: 400})
	}
	if touched := under(goldenMastersDir); len(touched) > 0 || changes.Truncated {
		items := touched
		if changes.Truncated {
			items = nil
		}
		if s.needsContractReview(ctx, r, projectRepos, reposErr, changes.Truncated) {
			name := r.ShortSlug
			if r.RepoName != nil {
				name = *r.RepoName
			}
			reqs = append(reqs, Requirement{ID: reqContractPrefix + name,
				Reason: "changes the golden masters other projects' consumers build their pacts from; this service cannot tell which, so a person reviews it",
				Admits: admitDesk([]string{rolePerson}, !changes.Truncated && deskApproves["contract"]), ExcludesAuthors: true, Detail: touched, Items: items, Position: 500})
		}
	}
	more, err := s.automations().Requirements(ctx, r, sha, paths)
	if err != nil {
		return nil, err
	}
	if changes.Truncated {
		for i := range more {
			more[i].Items = nil
		}
	}
	if deskApproves["automation"] {
		for i := range more {
			if strings.HasPrefix(more[i].ID, "automation:") {
				more[i].Admits = admitDesk(more[i].Admits, true)
			}
		}
	}
	return append(reqs, more...), nil
}

// admitDesk appends roleDeskA to admits when allow is true and it is not
// already present.
func admitDesk(admits []string, allow bool) []string {
	if allow && !slices.Contains(admits, roleDeskA) {
		return append(admits, roleDeskA)
	}
	return admits
}

// deskApprovesOf reads front_desk.delivery.approves from the
// .config/qits/project.yml of the platform's own project (PlatformProject)
// when front_desk.delivery.enabled is true there (matching Java
// ProjectConfig.DeliverySettings). It holds for every project's requests; what
// another project's file says of its own desk counts for nothing (qits-5058).
// Missing, disabled, or unreadable config returns an empty set (fail closed:
// person-only).
func (s *Service) deskApprovesOf(ctx context.Context) map[string]bool {
	out := map[string]bool{}
	projectRepos, err := s.Githost.ProjectRepositories(ctx, PlatformProject)
	if err != nil {
		s.log().Warn("the platform's repositories could not be read; desk approval policy is not read", "project", PlatformProject, "error", err)
		return out
	}
	var wrapper *githost.Repository
	for i := range projectRepos {
		if projectRepos[i].Archetype != nil && *projectRepos[i].Archetype == "PROJECT" {
			wrapper = &projectRepos[i]
			break
		}
	}
	if wrapper == nil {
		return out
	}
	content, err := s.Githost.File(ctx, wrapper.ID, wrapper.Main(), projectSettings)
	if err != nil {
		if !errors.Is(err, githost.ErrNotFound) {
			s.log().Warn("the platform's project config could not be read; desk approval policy is not read", "repository", wrapper.ID, "error", err)
		}
		return out
	}
	var doc struct {
		FrontDesk struct {
			Delivery struct {
				Enabled  bool     `yaml:"enabled"`
				Approves []string `yaml:"approves"`
			} `yaml:"delivery"`
		} `yaml:"front_desk"`
	}
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		s.log().Warn("the platform's project config does not parse; desk approval policy is not read", "repository", wrapper.ID, "error", err)
		return out
	}
	if !doc.FrontDesk.Delivery.Enabled {
		return out
	}
	for _, name := range doc.FrontDesk.Delivery.Approves {
		name = strings.TrimSpace(name)
		if name != "" {
			out[name] = true
		}
	}
	return out
}

// needsContractReview reports whether a golden-masters change may affect a
// consumer outside the request's own project (Java ContractChangeSource:
// same-project consumers add nothing because CI verifies their pacts).
// Fails closed (returns true) when changes were truncated, project repos could
// not be read, or the downstream closure is unknown.
func (s *Service) needsContractReview(ctx context.Context, r store.ReleaseRequest, projectRepos []githost.Repository, reposErr error, truncated bool) bool {
	if truncated || reposErr != nil {
		return true
	}
	down, err := s.downstream().Of(ctx, r.RepoID)
	if err != nil {
		return true
	}
	inProject := make(map[string]bool, len(projectRepos))
	for _, repo := range projectRepos {
		if repo.Name != nil && *repo.Name != "" {
			inProject[*repo.Name] = true
		}
		if repo.ID != "" {
			inProject[repo.ID] = true
		}
	}
	for _, name := range down {
		if !inProject[name] {
			return true
		}
	}
	return false
}

// readRepositorySettings reads and parses .config/qits/release-requests.yml at
// the repository's main branch once per requirement reading (qits-6232).
// Transient githost errors (other than ErrNotFound) return wrapped ErrGithost.
func (s *Service) readRepositorySettings(ctx context.Context, r store.ReleaseRequest) (reviewpaths.ParseResult, bool, error) {
	content, err := s.Githost.File(ctx, r.RepoID, r.MainBranch, repositorySettings)
	if errors.Is(err, githost.ErrNotFound) {
		return reviewpaths.ParseResult{}, false, nil
	}
	if err != nil {
		return reviewpaths.ParseResult{}, false, fmt.Errorf("%w: %s: %v", ErrGithost, repositorySettings, err)
	}
	return reviewpaths.Parse([]byte(content)), true, nil
}

// headsOf are the sources the fold at sha took.
func (s *Service) headsOf(ctx context.Context, id, sha string) ([]head, error) {
	landed, err := s.queries().LandedFold(ctx, store.LandedFoldParams{RequestID: id, Sha: &sha})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var heads []head
	_ = json.Unmarshal(landed.Heads, &heads)
	return heads, nil
}

func short(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

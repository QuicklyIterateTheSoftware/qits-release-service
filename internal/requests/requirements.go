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
	// Content is the hash of the changes that made it, for config-directory
	// alone; nil when they could not be read whole (qits-5125).
	Content *string `json:"-"`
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
	reqNoChanges       = "no-changes"
	reqContractPrefix  = "contract:"
)

// configDir is the directory whose change needs a person (ConfigDirectorySource).
const configDir = ".config/qits/"

// goldenMastersDir is where a repository records what its APIs answer;
// consumers in other projects build their pacts from it.
const goldenMastersDir = "golden-masters/"

// requirementsOf answers the approval requirements of r's fold at sha,
// reading them once per fold. A githost that cannot be read is
// ErrGithost: the fold waits, and nothing may be decided on it yet.
func (s *Service) requirementsOf(ctx context.Context, r store.ReleaseRequest, sha string) ([]Requirement, error) {
	q := s.queries()
	read, err := q.RequirementsRead(ctx, store.RequirementsReadParams{RequestID: r.ID, Sha: sha})
	if err != nil {
		return nil, err
	}
	if !read {
		reqs, err := s.readRequirements(ctx, r, sha)
		if err != nil {
			return nil, err
		}
		if err := s.storeRequirements(ctx, r.ID, sha, reqs); err != nil {
			return nil, err
		}
	}
	rows, err := q.ListRequirements(ctx, store.ListRequirementsParams{RequestID: r.ID, Sha: sha})
	if err != nil {
		return nil, err
	}
	out := make([]Requirement, 0, len(rows))
	for _, row := range rows {
		out = append(out, requirementOf(row))
	}
	return out, nil
}

// requirementOf is a stored requirement.
func requirementOf(row store.ReleaseApprovalRequirement) Requirement {
	return Requirement{ID: row.RequirementID, Reason: row.Reason, Admits: row.Admits, ExcludesAuthors: row.ExcludesAuthors,
		Detail: row.Detail, Content: row.Content, Position: int(row.Position)}
}

func (s *Service) storeRequirements(ctx context.Context, id, sha string, reqs []Requirement) error {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := store.Open(tx)
	for _, r := range reqs {
		if err := q.InsertRequirement(ctx, store.InsertRequirementParams{RequestID: id, Sha: sha, RequirementID: r.ID,
			Position: int32(r.Position), Reason: r.Reason, Admits: r.Admits, ExcludesAuthors: r.ExcludesAuthors,
			Detail: nonNil(r.Detail), Content: r.Content}); err != nil {
			return err
		}
	}
	if err := q.MarkRequirementsRead(ctx, store.MarkRequirementsReadParams{RequestID: id, Sha: sha, ReadAt: now()}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// readRequirements reads the requirements of r's fold at sha from the
// githost: the repository's settings at main, the platform's own wrapper's
// front_desk.delivery.approves (when delivery is enabled there), and what the fold
// changes against what it was folded onto.
func (s *Service) readRequirements(ctx context.Context, r store.ReleaseRequest, sha string) ([]Requirement, error) {
	projectRepos, reposErr := s.Githost.ProjectRepositories(ctx, r.ProjectID)
	if reposErr != nil {
		s.log().Warn("the project's repositories could not be read", "project", r.ProjectID, "error", reposErr)
	}
	deskApproves := s.deskApprovesOf(ctx)

	var reqs []Requirement
	manual, err := s.manualReview(ctx, r)
	if err != nil {
		return nil, err
	}
	if manual {
		reqs = append(reqs, Requirement{ID: reqManualReview, Reason: "the repository asks a person to review every release (" + repositorySettings + ")",
			Admits: admitDesk([]string{rolePerson}, deskApproves[reqManualReview]), Position: 100})
	}
	heads, err := s.headsOf(ctx, r.ID, sha)
	if err != nil {
		return nil, err
	}
	base, err := s.baseOf(ctx, r, heads)
	if err != nil {
		return nil, fmt.Errorf("%w: the base of %s: %v", ErrGithost, short(sha), err)
	}
	// Every page (qits-4002): a fold past the githost's 2000 files is
	// judged by all of its paths, not by the first page with the rest
	// read as "cut off".
	changes, err := githost.AllChanges(ctx, s.Githost, r.RepoID, sha, base.SHA)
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
			Admits: admitDesk([]string{rolePerson}, !changes.Truncated && deskApproves[reqConfigDirectory]), Detail: touched, Content: configContent(changes), Position: 200})
	}
	if len(paths) == 0 && !changes.Truncated {
		reqs = append(reqs, Requirement{ID: reqNoChanges, Reason: "the fold adds nothing to " + r.MainBranch,
			Admits: admitDesk([]string{rolePerson}, deskApproves[reqNoChanges]), Position: 400})
	}
	if touched := under(goldenMastersDir); len(touched) > 0 || changes.Truncated {
		if s.needsContractReview(ctx, r, projectRepos, reposErr, changes.Truncated) {
			name := r.ShortSlug
			if r.RepoName != nil {
				name = *r.RepoName
			}
			reqs = append(reqs, Requirement{ID: reqContractPrefix + name,
				Reason: "changes the golden masters other projects' consumers build their pacts from; this service cannot tell which, so a person reviews it",
				Admits: admitDesk([]string{rolePerson}, !changes.Truncated && deskApproves["contract"]), ExcludesAuthors: true, Detail: touched, Position: 500})
		}
	}
	more, err := s.automations().Requirements(ctx, r, sha, paths)
	if err != nil {
		return nil, err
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

// manualReview reads manual-review: true from the repository's
// .config/qits/release-requests.yml at main (Java ManualReviewSource,
// ReleaseRequestSettingsParser.java:35-106). A file that does not parse
// asks for the review: it fails closed.
func (s *Service) manualReview(ctx context.Context, r store.ReleaseRequest) (bool, error) {
	content, err := s.Githost.File(ctx, r.RepoID, r.MainBranch, repositorySettings)
	if errors.Is(err, githost.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%w: %s: %v", ErrGithost, repositorySettings, err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		return true, nil
	}
	on, _ := doc["manual-review"].(bool)
	return on, nil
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

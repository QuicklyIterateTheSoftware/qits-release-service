package requests

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/projects"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The words a caller may put in the place of a repository or a request.
const (
	// AnyRepository stands for the repository of the request that is named,
	// and, on a step's routes, AnyRequest for the request of the step.
	AnyRepository = "-"
	AnyRequest    = "-"
	// AnyProject stands for the project of the step run that is named, on the
	// project's step route alone.
	AnyProject = "-"
	// OpenRequest is the repository's only open request.
	OpenRequest = "open"
	// CurrentFold, as a decision's mergedSha, is the fold the request is on.
	CurrentFold = "current"
)

// Projects lists the projects and tells the id of one by its slug;
// *projects.Client is one.
type Projects interface {
	Projects(ctx context.Context) ([]projects.Project, error)
	ProjectID(ctx context.Context, slug string) (string, error)
}

// Named is what a call's path and query name, as the caller wrote it.
type Named struct {
	// Project narrows the names to one project; "" to none.
	Project string
	// Repository is an id, a name or AnyRepository.
	Repository string
	// Request is a qualified id, an id, the start of one, OpenRequest or, with
	// Step, AnyRequest; "" on a route of the repository alone.
	Request string
	// Step is the step run's id on a step's route.
	Step string
}

var (
	uuidForm  = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
	uuidStart = regexp.MustCompile(`^[0-9a-fA-F][0-9a-fA-F-]{0,35}$`)
	// A caller's text goes into a query or the path of a call only when it has
	// one of these forms. Anything else names nothing.
	plainName     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	projectName   = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{M}\p{N}\p{P}\p{S} ]{0,199}$`)
	qualifiedForm = regexp.MustCompile(`(?i)^[a-z0-9][a-z0-9-]{0,78}-rr-[0-9]{1,18}$`)
)

// ResolveProject is what the project with this id, slug or name is stored
// under: its id, or its slug when no request or branch has the slug. The
// stored rows and the githost are asked by either.
//
// The requests hold the ids and slugs. Only a name, or a project without a
// request, asks qits-projects.
func (s *Service) ResolveProject(ctx context.Context, ref string) (string, error) {
	if uuidForm.MatchString(ref) {
		return strings.ToLower(ref), nil
	}
	unknown := refuse(http.StatusNotFound, "No project has the slug, name or id %s.", ref)
	if !projectName.MatchString(ref) {
		return "", unknown
	}
	if plainName.MatchString(ref) {
		id, err := s.queries().ProjectIDOf(ctx, ref)
		if err == nil || !errors.Is(err, pgx.ErrNoRows) {
			return id, err
		}
	}
	var all []projects.Project
	if s.Projects != nil {
		var err error
		if all, err = s.Projects.Projects(ctx); err != nil {
			s.log().Warn("the projects could not be read", "error", err)
			return "", projectsUnavailable(ref)
		}
	}
	// A slug is one project's alone, so it wins over a name.
	if slices.ContainsFunc(all, func(p projects.Project) bool { return p.Slug == ref }) {
		return ref, nil
	}
	var found []projects.Project
	for _, p := range all {
		if p.Name == ref {
			found = append(found, p)
		}
	}
	switch len(found) {
	case 1:
		slug := found[0].Slug
		id, err := s.queries().ProjectIDOf(ctx, slug)
		if errors.Is(err, pgx.ErrNoRows) {
			return slug, nil
		}
		return id, err
	case 0:
		return "", unknown
	}
	var which []string
	for _, p := range found {
		which = append(which, p.Slug)
	}
	return "", refuse(http.StatusConflict, "%s is the name of more than one project: %s. Name it by its slug.", ref, strings.Join(which, ", "))
}

// ResolveProjects is what the projects that a list is narrowed to are stored
// under, as ResolveProject, each once and in order; none when refs is empty,
// which is every project. One that nobody knows is refused, also among known
// ones, and so is a blank one: neither may read as every project.
func (s *Service) ResolveProjects(ctx context.Context, refs []string) ([]string, error) {
	var out, asked []string
	for _, ref := range refs {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			return nil, refuse(http.StatusBadRequest, "project names a project by its slug, name or id; leave it out for every project.")
		}
		if slices.Contains(asked, ref) {
			continue
		}
		asked = append(asked, ref)
		id, err := s.ResolveProject(ctx, ref)
		if err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func projectsUnavailable(ref string) error {
	return &Problem{Status: http.StatusServiceUnavailable, Code: "PROJECTS_UNAVAILABLE",
		Message: "qits-projects could not be read to find the project " + ref + "; ask again shortly."}
}

// ResolveRepository is the id of the repository with this name or id, in the
// project with this id or slug when it is not "".
//
// The githost says who has a name now: a request may have the old one until
// the rename is heard, or has the last one of a deleted repository.
func (s *Service) ResolveRepository(ctx context.Context, projectID, ref string) (string, error) {
	if !plainName.MatchString(ref) {
		return "", refuse(http.StatusNotFound, "No repository has the name or id %s.", ref)
	}
	in := []string{projectID}
	if projectID == "" {
		if uuidForm.MatchString(ref) {
			return strings.ToLower(ref), nil
		}
		q := s.queries()
		if known, err := q.KnowsRepository(ctx, ref); err != nil || known {
			return ref, err
		}
		var err error
		if in, err = q.ListProjectIDs(ctx); err != nil {
			return "", err
		}
	}
	type match struct {
		githost.Repository
		project string // the id it was found under
	}
	var found []match
	for _, project := range in {
		rows, err := s.Githost.ProjectRepositories(ctx, project)
		if err != nil {
			return "", errors.Join(ErrGithost, err)
		}
		for _, r := range rows {
			if strings.EqualFold(r.ID, ref) {
				return r.ID, nil
			}
			if text(r.Name) == ref {
				found = append(found, match{r, project})
			}
		}
	}
	switch {
	case len(found) == 1:
		return found[0].ID, nil
	case len(found) > 1:
		var which []string
		for _, r := range found {
			project := r.ProjectSlug
			if project == "" {
				project = r.project
			}
			which = append(which, project+"/"+ref)
		}
		return "", refuse(http.StatusConflict, "%s is the name of more than one repository: %s. Name its project too, with project=, or the repository by its id.",
			ref, strings.Join(which, ", "))
	case projectID != "":
		return "", refuse(http.StatusNotFound, "The project has no repository with the name or id %s.", ref)
	}
	// An id in another form than a uuid, of a repository without a request.
	r, err := s.Githost.Repository(ctx, ref)
	switch {
	case err == nil:
		return r.ID, nil
	case errors.Is(err, githost.ErrNotFound):
		return "", refuse(http.StatusNotFound, "No repository has the name or id %s. Name its project too, with project=, if it has no release request yet.", ref)
	}
	return "", errors.Join(ErrGithost, err)
}

// Resolve is the ids of the repository and the request that n names.
//
// Whoever calls it decides on these ids whether the caller may go on: a name
// passes no check that its id fails. With ids alone it asks nobody, and an id
// that nobody has is refused where it is used.
func (s *Service) Resolve(ctx context.Context, n Named) (repoID, requestID string, err error) {
	projectID := ""
	if n.Project != "" {
		if projectID, err = s.ResolveProject(ctx, n.Project); err != nil {
			return "", "", err
		}
	}
	if n.Repository != AnyRepository {
		if repoID, err = s.ResolveRepository(ctx, projectID, n.Repository); err != nil {
			return "", "", err
		}
	} else if n.Request == "" || n.Request == OpenRequest {
		return "", "", refuse(http.StatusBadRequest, "Name the request by its id, or its repository.")
	}
	switch {
	case n.Request == "":
		return repoID, "", nil
	case n.Request == AnyRequest && n.Step != "":
		return s.requestOfStep(ctx, projectID, repoID, n.Step)
	case n.Request == OpenRequest:
		requestID, err = s.openRequestOf(ctx, repoID, n.Repository)
		return repoID, requestID, err
	case uuidForm.MatchString(n.Request) && repoID != "" && projectID == "":
		return repoID, strings.ToLower(n.Request), nil
	}
	return s.findRequest(ctx, projectID, repoID, n)
}

// requestOfStep is the request a step run belongs to.
func (s *Service) requestOfStep(ctx context.Context, projectID, repoID, step string) (string, string, error) {
	missing := Missing(NoSuchStepRun, "No step run %s here.", step)
	id, err := strconv.ParseInt(step, 10, 64)
	if err != nil {
		return "", "", missing
	}
	r, err := s.queries().RequestOfStep(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (projectID != "" && r.ProjectID != projectID || repoID != "" && r.RepoID != repoID) {
		return "", "", missing
	}
	return r.RepoID, r.ID, err
}

// openRequestOf is the only request of the repository that takes branches.
func (s *Service) openRequestOf(ctx context.Context, repoID, repository string) (string, error) {
	rows, err := s.queries().ListRequestsInStates(ctx, store.ListRequestsInStatesParams{RepoID: repoID, States: OpenStates})
	if err != nil {
		return "", err
	}
	switch len(rows) {
	case 1:
		return rows[0].ID, nil
	case 0:
		return "", refuse(http.StatusNotFound, "Repository %s has no open release request. Name one by its id.", repository)
	}
	var which []string
	for _, r := range rows {
		which = append(which, r.QualifiedID+" ("+r.State+")")
	}
	return "", refuse(http.StatusConflict, "Repository %s has more than one open release request: %s. Name one by its id.", repository, strings.Join(which, ", "))
}

// findRequest finds a request by its qualified id, its id or the start of one.
func (s *Service) findRequest(ctx context.Context, projectID, repoID string, n Named) (string, string, error) {
	var rows []store.FindRequestsRow
	if qualifiedForm.MatchString(n.Request) || uuidStart.MatchString(n.Request) {
		var err error
		if rows, err = s.queries().FindRequests(ctx, store.FindRequestsParams{ProjectID: projectID, RepoID: repoID, Ref: n.Request}); err != nil {
			return "", "", err
		}
	}
	if len(rows) > 0 && rows[0].Named {
		// One repository may have the same number twice, once from the old
		// service; the first is the one of this service.
		rows = slices.DeleteFunc(rows, func(r store.FindRequestsRow) bool { return !r.Named || r != rows[0] && r.RepoID == rows[0].RepoID })
	}
	switch len(rows) {
	case 1:
		return rows[0].RepoID, rows[0].ID, nil
	case 0:
		where := ""
		if n.Repository != AnyRepository {
			where = " in repository " + n.Repository
		} else if n.Project != "" {
			where = " in project " + n.Project
		}
		return "", "", Missing(NoSuchReleaseRequest, "No release request %s%s.", n.Request, where)
	}
	var which []string
	for _, r := range rows {
		which = append(which, r.QualifiedID+" "+r.ID+" ("+r.State+")")
	}
	return "", "", refuse(http.StatusConflict, "%s names more than one release request: %s. Name its repository or project too, or more of its id.",
		n.Request, strings.Join(which, ", "))
}

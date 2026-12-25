package checkout

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/maintenance"
	"qits.wohlben.eu/qits-release-service/internal/origins"
	"qits.wohlben.eu/qits-release-service/internal/projects"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// Artifacts lists every artifact the platform's repositories released, by
// the repository that released it. *maintenance.Client is one.
type Artifacts interface {
	Artifacts(ctx context.Context) ([]maintenance.Artifact, error)
}

// ProjectList lists the projects. *projects.Client is one.
type ProjectList interface {
	Projects(ctx context.Context) ([]projects.Project, error)
}

// foreignTTL is how long a foreign set that was read is used.
const foreignTTL = 5 * time.Minute

// foreignCache is the foreign set read last, and when.
type foreignCache struct {
	mu   sync.Mutex
	set  foreignSet
	read time.Time
}

// foreignSet is what foreignEnv tells: the encoded packages, and the id of
// the project qits, for a request that names no slug.
type foreignSet struct {
	encoded    string
	platformID string
}

// foreignEnv tells `check lockfile origins` of a request of the project qits
// the go and npm artifacts that repositories of other projects release
// (qits-5177): a repository of qits names none of them. A request of
// another project is told nothing, so it may name qits modules. A read that
// fails tells the step why instead, and never waits or fails: the step then
// checks the origins alone, as a step that waited on qits-maintenance would
// keep qits-maintenance from releasing its own fix.
func (s *Service) foreignEnv(ctx context.Context, r store.ReleaseRequest, _ store.ReleaseStepRun, step dsl.PlanStep) (map[string]string, error) {
	if step.Builtin != dsl.BuiltinLockfileOrigins {
		return nil, nil
	}
	slug := text(r.ProjectSlug)
	if slug != "" && slug != requests.PlatformProject {
		return nil, nil
	}
	set, err := s.foreignSet(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		s.log().Warn("the modules of other projects are not known; check lockfile origins checks the origins alone",
			"request", r.QualifiedID, "error", err)
		return map[string]string{dsl.ForeignPackagesUnknownEnv: reason(err)}, nil
	}
	if slug == "" && r.ProjectID != set.platformID {
		return nil, nil
	}
	return map[string]string{dsl.ForeignPackagesEnv: set.encoded}, nil
}

// reason is err in a few words on one line, for the step's log.
func reason(err error) string {
	why := clip(strings.Join(strings.Fields(err.Error()), " "))
	if len(why) > 200 {
		cut := 200
		for cut > 0 && !utf8.RuneStart(why[cut]) {
			cut--
		}
		why = why[:cut] + "…"
	}
	return why
}

// foreignSet is the foreign set, from the cache while it is fresh.
func (s *Service) foreignSet(ctx context.Context) (foreignSet, error) {
	c := &s.foreign
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.read.IsZero() && s.now().Before(c.read.Add(foreignTTL)) {
		return c.set, nil
	}
	set, err := s.readForeign(ctx)
	if err != nil {
		return foreignSet{}, err
	}
	c.set, c.read = set, s.now()
	return set, nil
}

// readForeign reads the go and npm artifacts whose repository a row of a
// project other than qits knows, by its name or a former one. An artifact
// of a repository no row knows (a deleted one) is not foreign, and neither
// is one whose name a row of qits knows too: a wrong refusal stops every
// release of the repository.
func (s *Service) readForeign(ctx context.Context) (foreignSet, error) {
	if s.Artifacts == nil || s.Projects == nil || s.Githost == nil {
		return foreignSet{}, errors.New("qits-release has no client of qits-maintenance or qits-projects")
	}
	artifacts, err := s.Artifacts.Artifacts(ctx)
	if err != nil {
		return foreignSet{}, fmt.Errorf("qits-maintenance's artifacts: %w", err)
	}
	all, err := s.Projects.Projects(ctx)
	if err != nil {
		return foreignSet{}, fmt.Errorf("qits-projects' projects: %w", err)
	}
	var set foreignSet
	slugs := make([]string, 0, len(all))
	for _, p := range all {
		if p.Slug == requests.PlatformProject {
			set.platformID = p.ID
		}
		if p.Slug != "" {
			slugs = append(slugs, p.Slug)
		}
	}
	sort.Strings(slugs)
	if !slices.Contains(slugs, requests.PlatformProject) {
		return foreignSet{}, errors.New("qits-projects lists no project " + requests.PlatformProject)
	}
	// The project of each name a row of another project knows; "" for a
	// name qits knows too.
	projectOf := map[string]string{}
	platform := map[string]bool{}
	for _, slug := range slugs {
		rows, err := s.Githost.ProjectRepositories(ctx, slug)
		if err != nil {
			return foreignSet{}, fmt.Errorf("the githost's repositories of %s: %w", slug, err)
		}
		for _, row := range rows {
			names := append([]string{}, row.Names...)
			if row.Name != nil {
				names = append(names, *row.Name)
			}
			for _, n := range names {
				switch {
				case n == "":
				case slug == requests.PlatformProject:
					platform[n] = true
				case projectOf[n] == "":
					projectOf[n] = slug
				}
			}
		}
	}
	var foreign []origins.Package
	for _, a := range artifacts {
		if a.Ecosystem != origins.EcosystemGo && a.Ecosystem != origins.EcosystemNpm || a.Name == "" {
			continue
		}
		project := projectOf[a.Repository]
		if project == "" || platform[a.Repository] {
			continue
		}
		foreign = append(foreign, origins.Package{Ecosystem: a.Ecosystem, Name: a.Name, Repository: a.Repository, Project: project})
	}
	set.encoded, err = origins.EncodePackages(foreign)
	return set, err
}

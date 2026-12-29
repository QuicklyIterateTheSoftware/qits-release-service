package requests

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
)

// The platform has one delivery desk (qits-5058): that of the project
// PlatformProject. It serves every project: it decides, with the approvals
// that project's project.yml lists, on every project's requests. A desk of
// another project approves nothing, its own project's requests included.

// PlatformProject is the slug of the platform's own project.
const PlatformProject = "qits"

type platformKey struct{}

// WithPlatformProject puts the id of the platform's own project into the
// context of a desk's request, for CallerFrom. When it cannot be read a desk
// with a project claim is held to its own project and approves nothing. The
// platform's desk without the claim is known without it, so nothing is read.
func (s *Service) WithPlatformProject(ctx context.Context) context.Context {
	if c := CallerFrom(ctx); !c.desk() || c.platformDesk() {
		return ctx
	}
	id, err := s.queries().ProjectIDOf(ctx, PlatformProject)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			s.log().Warn("the platform's project could not be read; the desk is held to its own project and approves nothing", "error", err)
		}
		return ctx
	}
	return context.WithValue(ctx, platformKey{}, id)
}

// NodesAllowed refuses a caller that may not change what the nodes of the whole
// platform do (qits-5760): the desk of another project than the platform's.
func NodesAllowed(ctx context.Context) error {
	if c := CallerFrom(ctx); c.wider() || c.platformDesk() {
		return nil
	}
	return refuse(http.StatusForbidden, "Only a person, an admin agent or the platform's delivery desk changes how release requests use a node.")
}

// platformDesk: the platform's delivery desk, which serves every project. Its
// token names that project itself, or has no project claim and the context
// kind desk-delivery (qits-5426); the claim "*" is no desk's.
func (c Caller) platformDesk() bool {
	if !c.desk() {
		return false
	}
	if c.NoProject {
		return c.ContextKind == kindDesk
	}
	return c.PlatformProject != "" && c.Project == c.PlatformProject
}

package requests

import (
	"context"
	"errors"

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
// context of a desk's request, for CallerFrom. When it cannot be read the
// desk is held to its own project and approves nothing.
func (s *Service) WithPlatformProject(ctx context.Context) context.Context {
	if !CallerFrom(ctx).desk() {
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

// platformDesk: the platform's delivery desk, which serves every project. Its
// token names that project itself; the claim "*" is no desk's.
func (c Caller) platformDesk() bool {
	return c.desk() && c.PlatformProject != "" && c.Project == c.PlatformProject
}

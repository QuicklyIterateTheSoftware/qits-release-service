// Package server is the service's HTTP surface: the REST API under
// /release/api, and health and the OpenAPI document under /release/q.
package server

import (
	"maps"
	"net/http"

	"qits.wohlben.eu/qits-integrations-golib/apidocs"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-release-service/docs"
	"qits.wohlben.eu/qits-release-service/internal/api"
	"qits.wohlben.eu/qits-release-service/internal/app"
)

// New builds the whole handler.
func New(d *app.Deps, probes *health.Registry, tables ...api.Table) http.Handler {
	mux := http.NewServeMux()
	Register(mux, d, probes, tables...)
	return httpx.Middleware(mux)
}

// Register registers every route of the service on mux: health and the
// OpenAPI document under /release/q, and the route tables.
func Register(mux app.Mux, d *app.Deps, probes *health.Registry, tables ...api.Table) {
	q := http.NewServeMux()
	probes.Register(q)
	q.Handle("GET /q/openapi", apidocs.Handler(docs.OpenAPI))
	// SmallRye's startup probe. This handler is served only once main has
	// migrated both databases, so being served is being started.
	q.HandleFunc("GET /q/health/started", func(w http.ResponseWriter, _ *http.Request) {
		app.JSON(w, http.StatusOK, health.Response{Status: health.Up, Checks: []health.CheckResult{}})
	})
	mux.Handle("/release/q/", http.StripPrefix("/release", q))
	var handlers map[string]http.Handler
	if d.Requests != nil {
		handlers = api.Handlers(d.Requests, d.Checkout, d.Log)
	}
	if d.SigningKeys != nil {
		if handlers == nil {
			handlers = map[string]http.Handler{}
		}
		maps.Copy(handlers, api.SigningKeyHandlers(d.SigningKeys, d.Log))
	}
	api.Register(mux, desks{d.Auth, d}, handlers, tables...)
}

// desks is the guard that also tells, behind the role check, which project is
// the platform's own, so that its delivery desk is known (qits-5058).
type desks struct {
	app.Guard
	d *app.Deps
}

func (g desks) Middleware(roles ...string) func(http.Handler) http.Handler {
	checked := g.Guard.Middleware(roles...)
	return func(next http.Handler) http.Handler {
		return checked(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if g.d.Requests != nil {
				r = r.WithContext(g.d.Requests.WithPlatformProject(r.Context()))
			}
			next.ServeHTTP(w, r)
		}))
	}
}

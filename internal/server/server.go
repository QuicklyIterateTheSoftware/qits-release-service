// Package server is the service's HTTP surface: the REST API under
// /release/api, and health and the OpenAPI document under /release/q.
package server

import (
	"log/slog"
	"net/http"

	"qits.wohlben.eu/qits-integrations-golib/apidocs"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-release-service/docs"
	"qits.wohlben.eu/qits-release-service/internal/api"
	"qits.wohlben.eu/qits-release-service/internal/app"
)

// New builds the whole handler.
func New(d *app.Deps, probes *health.Registry) http.Handler {
	mux := http.NewServeMux()
	Register(mux, d, probes)
	return httpx.Middleware(mux)
}

// Register registers every route of the service on mux: health and the
// OpenAPI document under /release/q, and the operations of docs/openapi.yml.
func Register(mux app.Mux, d *app.Deps, probes *health.Registry) {
	q := http.NewServeMux()
	probes.Register(q)
	q.Handle("GET /q/openapi", apidocs.Handler(docs.OpenAPI))
	// SmallRye's startup probe. This handler is served only once main has
	// migrated both databases, so being served is being started.
	q.HandleFunc("GET /q/health/started", func(w http.ResponseWriter, _ *http.Request) {
		app.JSON(w, http.StatusOK, health.Response{Status: health.Up, Checks: []health.CheckResult{}})
	})
	mux.Handle("/release/q/", http.StripPrefix("/release", q))
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	// The step daemon's door (qits-5338), a WebSocket: any caller the guard
	// admits, since a lease's token holds no platform role; the door itself
	// admits only the subject of a daemon's token.
	door := d.Daemon
	if door == nil {
		door = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "the step daemon's door is not served here", http.StatusServiceUnavailable)
		})
	}
	mux.Handle("/release/daemon", d.Auth.Middleware()(door))
	api.Register(mux, d.Auth, api.API{Requests: d.Requests, Checkout: d.Checkout, Keys: d.SigningKeys, Builders: d.Builders, Nodes: d.Nodes, Live: d.Live, Log: log})
}

// Package app holds what every handler of the service shares. main builds
// one Deps; the tests build theirs.
package app

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/config"
	"qits.wohlben.eu/qits-release-service/internal/feed"
	"qits.wohlben.eu/qits-release-service/internal/imagebuilder"
	"qits.wohlben.eu/qits-release-service/internal/nodehome"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/signingkeys"
)

// Mux is what the routes register on. *http.ServeMux is one; so is the
// recorder the OpenAPI check (contracts.CheckOpenAPI) registers them on.
type Mux interface {
	Handle(pattern string, handler http.Handler)
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
}

// Guard checks the caller's bearer and roles. *auth.Validator of
// qits-integrations-golib is one: 401 without a valid bearer, 403 with the
// wrong roles, 503 when the idp cannot be reached, and qits:system always
// admitted.
type Guard interface {
	Middleware(roles ...string) func(http.Handler) http.Handler
}

// Bus publishes events. *eventstream.Bus is one.
type Bus interface {
	Publish(ctx context.Context, e eventstream.Event) (string, error)
}

// Deps is everything a handler may use.
type Deps struct {
	Config config.Config
	DB     *db.Pool
	Auth   Guard
	Bus    Bus
	Log    *slog.Logger
	// Requests runs the release requests.
	Requests *requests.Service
	// Checkout reads the requests' standing checkouts.
	Checkout *checkout.Service
	// SigningKeys keeps the Android signing key (qits-4180).
	SigningKeys *signingkeys.Service
	// Builders keeps the nodes' shared image builders (qits-5760).
	Builders *imagebuilder.Service
	// Nodes is the list of nodes with containers of nodes-control (qits-5342).
	Nodes *nodehome.Service
	// Daemon is the step daemon's door (qits-5338, internal/daemonhost);
	// nil answers 503.
	Daemon http.Handler
	// Live serves the live streams (qits-5566); nil answers 503.
	Live *feed.Feed
}

// JSON writes v as a JSON response with status.
func JSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

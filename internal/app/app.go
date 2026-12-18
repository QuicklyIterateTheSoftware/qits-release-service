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
	// Requests runs the release requests. Without it every route answers
	// 501, as the OpenAPI check needs nothing more.
	Requests *requests.Service
	// Checkout reads the requests' standing checkouts.
	Checkout *checkout.Service
	// SigningKeys keeps the Android signing key (qits-4180). Without it
	// its doors answer 501.
	SigningKeys *signingkeys.Service
}

// Problem is the error body, the Java services' ApiError: a message, and a
// code where the refusal has a name.
type Problem struct {
	Message string `json:"message"`
	Code    string `json:"code,omitempty"`
	// Error is the code of a coded refusal, as the Java services' ApiError
	// names it ({"message", "error"}).
	Error string `json:"error,omitempty"`
}

// JSON writes v as a JSON response with status.
func JSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

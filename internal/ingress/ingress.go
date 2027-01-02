// Package ingress puts what the platform edge did in front of the service,
// for when callers reach it without the edge (qits-3260): the credential
// gate (qits-integrations-golib auth.Normalizer) and CORS. TLS and 421 are
// tlsserve's, in main.
//
// It is on only when the deployer hands the service a certificate
// (`tls: wildcard`). Without one, Wrap returns the handler unchanged: the
// service behaves exactly as before.
package ingress

import (
	"net/http"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/cors"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/reports"
)

// HealthPaths are the deployer's probes under /release/q. The gate lets
// them through with no credential, on an exact match. Nothing else but
// openPaths' door is open, /release/q/openapi neither.
var HealthPaths = []string{
	"/release/q/health",
	"/release/q/health/live",
	"/release/q/health/ready",
	"/release/q/health/started",
}

// openPaths are HealthPaths and the doors that check their caller themselves:
// a build's report step (qits-5225, api.PutStepReport) and a release commit
// step reading its generated files (qits-6230, api.GetReleaseCommitFiles)
// authenticate strictly by their step nonce.
func openPaths() []string {
	return append([]string{reports.Path, release.CommitFilesPath}, HealthPaths...)
}

// Options say what to put in front of the handler.
type Options struct {
	// Gate is the credential check; nil for none.
	Gate *auth.Normalizer
	// CORS turns on the edge's CORS rules for Domain.
	CORS bool
	// Domain is the platform domain; QITS_DOMAIN when empty.
	Domain string
}

// Wrap puts the gate and CORS in front of h:
//
//	CORS (preflight answered before the gate)
//	  -> the gate
//	  -> h
func Wrap(h http.Handler, o Options) http.Handler {
	out := h
	if o.Gate != nil {
		o.Gate.HealthPaths = openPaths()
		out = o.Gate.Middleware(h)
	}
	if o.CORS {
		out = cors.MiddlewareWithOptions(cors.Options{
			Domain:                           o.Domain,
			AllowPrivateSubdomainsBearerOnly: true,
		})(out)
	}
	return out
}

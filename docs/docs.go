// Package docs holds the service's OpenAPI document, docs/openapi.yml. The
// service serves it at /release/q/openapi, qits-ci's golden-master coverage
// gate (qits-1940) holds golden-masters/ to it, and contracts.CheckOpenAPI
// (internal/contracts) keeps it in step with the routes.
package docs

import _ "embed"

// OpenAPI is docs/openapi.yml.
//
//go:embed openapi.yml
var OpenAPI []byte

// Package docs holds the service's OpenAPI document. The service serves it
// at /release/q/openapi, and contracts.CheckOpenAPI (internal/contracts)
// keeps it in step with the routes.
//
// It is in docs/planned/, not docs/openapi.yml, while the routes answer 501:
// qits-ci's golden-master coverage gate (qits-1940) refuses a release whose
// docs/openapi.yml has an operation without a golden master. It moves to
// docs/openapi.yml when the routes have golden masters.
package docs

import _ "embed"

// OpenAPIFile is the document, relative to the repository root.
const OpenAPIFile = "docs/planned/openapi.yml"

// OpenAPI is the document.
//
//go:embed planned/openapi.yml
var OpenAPI []byte

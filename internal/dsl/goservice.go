package dsl

import _ "embed"

// GoServiceArchetype is the archetype whose standard Dockerfile the platform
// ships (qits-3026).
const GoServiceArchetype = "go-service"

// GoServiceDockerfile is the shared Dockerfile for standard go-service
// repositories (qits-3026).
//
//go:embed goservice/Dockerfile
var GoServiceDockerfile []byte

// Build args read by GoServiceDockerfile, populated from artifacts[].build
// options (qits-3026).
const (
	GoServiceRuntimePackagesArg = "QITS_RUNTIME_PACKAGES"
	GoServiceRuntimeDirsArg     = "QITS_RUNTIME_DIRS"
	GoServiceVersionVarArg      = "QITS_VERSION_VAR"
	GoServiceVersionArg         = "QITS_VERSION"
)

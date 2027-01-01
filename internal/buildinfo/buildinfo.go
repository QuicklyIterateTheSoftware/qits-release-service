// Package buildinfo holds what is stamped into the binary at link time.
package buildinfo

// Version is set at link time by the shared go-service Dockerfile from
// QITS_VERSION_VAR and QITS_VERSION (configured via build.version-var in
// .config/qits/release.yml). It is empty in a binary built any other way.
var Version = ""

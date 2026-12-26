// Package buildinfo holds what is stamped into the binary at link time.
package buildinfo

// Version is set at link time by docker/Dockerfile from the QITS_VERSION build
// arg. It is empty in a binary built any other way.
var Version = ""

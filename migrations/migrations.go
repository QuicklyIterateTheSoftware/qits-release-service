// Package migrations holds the service's schema as V<NNNN>__<name>.sql files,
// applied at start by qits-integrations-golib's migrator. Never edit an
// applied file; add the next one.
package migrations

import "embed"

// FS is every migration file.
//
//go:embed *.sql
var FS embed.FS

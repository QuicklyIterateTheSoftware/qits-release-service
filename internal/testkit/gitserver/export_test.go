package gitserver

import "testing"

// SetT points a repository's failures at t.
func SetT(r *Repo, t testing.TB) { r.t = t }

// Package testdb is a fresh schema of the package's embedded Postgres with
// the service's migrations applied, for the packages testkit cannot serve
// (testkit imports them).
package testdb

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io/fs"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
	"qits.wohlben.eu/qits-release-service/migrations"
)

// dsn is the embedded Postgres's address; a test replaces it.
var dsn = pgtest.DSN

// dropTimeout bounds the cleanup's drop of the test's schema.
const dropTimeout = 30 * time.Second

// schemaFS are the migrations it applies; a test replaces them.
var schemaFS fs.FS = migrations.FS

// Database returns a pool on a fresh schema of the package's embedded
// Postgres with the service's migrations applied. A test without its
// database fails; it never skips.
func Database(t testing.TB) *db.Pool {
	t.Helper()
	url := dsn(t)
	ctx := context.Background()
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	schema := "t_" + hex.EncodeToString(b)
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "create schema "+schema); err != nil {
		t.Fatal(err)
	}
	// The drop is tidiness only (the embedded Postgres goes with the
	// package), so it is bounded: drop schema cascade waits for every lock on
	// the schema's tables, and a backend still holding one (a step goroutine
	// the test left running, a slow node) kept a package waiting until go
	// test's timeout (qits-4044). It runs after pool.Close (cleanups run last
	// first), so the pool's own connections are gone by then.
	t.Cleanup(func() {
		defer admin.Close()
		ctx, cancel := context.WithTimeout(context.Background(), dropTimeout)
		defer cancel()
		if _, err := admin.Exec(ctx, "drop schema "+schema+" cascade"); err != nil {
			t.Logf("testdb: schema %s left behind: %v", schema, err)
		}
	})
	cfg := admin.Config()
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := db.Migrate(ctx, pool, schemaFS, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	return pool
}

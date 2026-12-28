// Package testdb is a database of the package's embedded Postgres with the
// service's migrations applied, for the packages testkit cannot serve
// (testkit imports them).
package testdb

import (
	"context"
	"io/fs"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
	"qits.wohlben.eu/qits-release-service/migrations"
)

// copied makes the test's database; a test replaces it.
var copied = pgtest.Copy

// schemaFS are the migrations it applies; a test replaces them.
var schemaFS fs.FS = migrations.FS

// Database returns a pool on a database of its own in the package's embedded
// Postgres, with the service's migrations applied: they run once per test run,
// and each test gets a copy (qits-5641). Run for every test, they took most of
// the time of internal/checkout. A test without its database fails; it never
// skips.
func Database(t testing.TB) *db.Pool {
	t.Helper()
	pool, err := open(context.Background(), copied(t, migrate))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func migrate(ctx context.Context, dsn string) error {
	pool, err := open(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	_, err = db.Migrate(ctx, pool, schemaFS, db.MigrateOptions{})
	return err
}

func open(ctx context.Context, dsn string) (*db.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	return db.Open(ctx, cfg)
}

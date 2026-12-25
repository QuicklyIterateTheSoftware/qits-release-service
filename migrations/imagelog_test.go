package migrations_test

// V0061 adds the kept logs of image builds (qits-5234), beside live writers.

import (
	"context"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/migrations"
)

// imageLogVersion is the table's migration.
const imageLogVersion = "V0061__"

// A write of release_request that does not end holds the migration for its
// lock's limit alone: it fails whole and succeeds on the next start.
func TestTheImageLogTableWaitsShortlyForItsLock(t *testing.T) {
	pool := before(t, imageLogVersion)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `lock table release_request in row exclusive mode`); err != nil {
		t.Fatal(err)
	}
	limited, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if _, err := db.Migrate(limited, pool, migrations.FS, db.MigrateOptions{}); err == nil || limited.Err() != nil {
		t.Fatalf("it did not give up on the lock: %v", err)
	}
	if n := count(t, pool, `select count(*) from pg_class where relname = 'release_image_build_log' and relnamespace = current_schema()::regnamespace`); n != 0 {
		t.Fatal("a part of it stayed")
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, pool, `select count(*) from release_image_build_log`); n != 0 {
		t.Fatal(n)
	}
}

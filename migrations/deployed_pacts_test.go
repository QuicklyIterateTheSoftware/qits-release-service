package migrations_test

// V0057 counts every repository released before it as one the platform had
// a deployed pact for (qits-4846).

import (
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/migrations"
)

// deployedPactsVersion is the table's migration.
const deployedPactsVersion = "V0057__"

// Only a finished release counts, once per repository, the imported
// history's too.
func TestRepositoriesReleasedBeforeCountAsHavingHadPacts(t *testing.T) {
	pool := before(t, deployedPactsVersion)
	exec(t, pool, `
insert into release_request (id, repo_id, project_id, project_slug, repo_name, short_slug, number, qualified_id,
    fold_branch, main_branch, state, legacy, created_at, updated_at, attempt_started_at, state_since)
select repo || '-' || n, repo, 'p-qits', 'qits', repo, repo, n, repo || '-rr-' || n, 'rel/' || repo || '-rr-' || n || '/fold',
       'main', state, legacy, now(), now(), now(), now()
from (values ('twice', 1, 'FINALIZED', false), ('twice', 2, 'FINALIZED', false), ('old', 1, 'FINALIZED', true),
             ('tagged', 1, 'RELEASED', false), ('tagged', 2, 'FAILED', false), ('tagged', 3, 'OBSOLETE', false),
             ('tagged', 4, 'WITHDRAWN', true)) r (repo, n, state, legacy)`)
	if _, err := db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := count(t, pool, `select count(*) from release_deployed_pacts where seen_at is not null`); got != 2 {
		t.Fatalf("%d repositories, want twice and old", got)
	}
	if got := count(t, pool, `select count(*) from release_deployed_pacts where repo_id in ('twice', 'old')`); got != 2 {
		t.Fatalf("%d of twice and old", got)
	}
}

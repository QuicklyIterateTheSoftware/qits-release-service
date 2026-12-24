package migrations_test

// V0059 marks the participants that take part only for the platform (qits-5142).

import (
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/migrations"
)

// automaticVersion is the column's migration.
const automaticVersion = "V0059__"

// Whoever ever asked for a dependency bump is automatic on every request it
// takes part in, those that carry no bump too; nobody else is. The previous
// binary's insert still works beside the column.
func TestThePlatformsParticipantsAreAutomatic(t *testing.T) {
	pool := before(t, automaticVersion)
	exec(t, pool, `
insert into release_request (id, repo_id, project_id, project_slug, repo_name, short_slug, number, qualified_id,
    fold_branch, main_branch, state, created_at, updated_at, attempt_started_at, state_since)
select id, id, 'p-qits', 'qits', id, id, 1, id || '-rr-1', 'rel/' || id || '-rr-1/fold', 'main', 'FOLDED', now(), now(), now(), now()
from unnest(array['bump', 'limit', 'mixed', 'person']) id;
insert into release_request_participant (request_id, principal)
values ('bump', 'platform'), ('limit', 'platform'), ('mixed', 'platform'), ('mixed', 'alice'), ('person', 'alice'), ('person', 'other-service');
insert into release_dependency_bump (request_id, changes, asked_by, asked_at, opened)
values ('bump', '[]', 'platform', now(), true)`)
	if _, err := db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := count(t, pool, `select count(*) from release_request_participant where automatic`); got != 3 {
		t.Fatalf("%d automatic participants, want 3", got)
	}
	if got := count(t, pool, `select count(*) from release_request_participant where automatic and principal <> 'platform'`); got != 0 {
		t.Fatalf("%d automatic participants besides the platform", got)
	}
	exec(t, pool, `insert into release_request_participant (request_id, principal) values ('limit', 'alice') on conflict do nothing`)
	if got := count(t, pool, `select count(*) from release_request_participant where request_id = 'limit' and principal = 'alice' and not automatic`); got != 1 {
		t.Fatal("the previous binary's participant is automatic")
	}
}

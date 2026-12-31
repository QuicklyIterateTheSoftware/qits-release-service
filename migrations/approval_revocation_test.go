package migrations_test

// V0087 adds nullable revocation audit columns on release_approval (qits-6100).

import (
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/migrations"
)

// Existing rows default to unrevoked (revoked_at is null), and the previous
// binary's inserts and explicit-column reads stay compatible for rolling
// upgrades and rollbacks.
func TestApprovalRevocationBesideThePreviousBinary(t *testing.T) {
	pool := before(t, "V0087__")
	exec(t, pool, `
insert into release_request (id, repo_id, project_id, project_slug, repo_name, short_slug, number, qualified_id,
    fold_branch, main_branch, state, created_at, updated_at, attempt_started_at, state_since)
values ('r', 'a', 'p', 'qits', 'a', 'a', 1, 'a-rr-1', 'rel/a-rr-1/fold', 'main', 'FOLDED', now(), now(), now(), now());
insert into release_approval (id, request_id, merged_sha, decision, actor, roles, note, decided_at, kind, given, actor_agent_id)
values ('before', 'r', 's1', 'APPROVED', 'alice', '{person}', null, now(), 'SHA', null, null)`)
	if _, err := db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	// Previous binary inserts without naming the new nullable columns.
	exec(t, pool, `
insert into release_approval (id, request_id, merged_sha, decision, actor, roles, note, decided_at, kind, given, actor_agent_id)
values ('old-bin', 'r', 's1', 'APPROVED', 'bob', '{person}', null, now(), 'REQUEST', null, null)`)
	if got := count(t, pool, `select count(*) from release_approval where revoked_at is null and revoked_by is null and revoked_by_agent_id is null`); got != 2 {
		t.Fatalf("%d unrevoked approvals, want 2", got)
	}
}

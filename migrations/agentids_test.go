package migrations_test

// V0062 stores the agent's id beside its name (qits-5274).

import (
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/migrations"
)

// The rows stored before have no id, and the previous binary still writes and
// reads beside the columns.
func TestAgentIDsBesideThePreviousBinary(t *testing.T) {
	pool := before(t, "V0062__")
	exec(t, pool, `
insert into release_request (id, repo_id, project_id, project_slug, repo_name, short_slug, number, qualified_id,
    fold_branch, main_branch, state, created_at, updated_at, attempt_started_at, state_since)
values ('r', 'a', 'p', 'qits', 'a', 'a', 1, 'a-rr-1', 'rel/a-rr-1/fold', 'main', 'FOLDED', now(), now(), now(), now());
insert into release_request_participant (request_id, principal) values ('r', 'tok-workspace-agent-01a2aa21-3f3d-7a48-x')`)
	if _, err := db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, write := range []string{
		`insert into release_request_participant (request_id, principal, automatic) values ('r', 'old', false)`,
		`insert into release_request_source (request_id, branch, priority, added_by, added_at, feature, explicit_join) values ('r', 'main', 'MEDIUM', 'old', now(), false, false)`,
		`insert into release_approval (id, request_id, merged_sha, decision, actor, roles, note, decided_at, kind, given) values ('d', 'r', 's', 'APPROVED', 'old', '{}', null, now(), 'SHA', null)`,
		`insert into release_thread (id, request_id, started_by, started_at) values ('t', 'r', 'old', now())`,
		`insert into release_thread_comment (id, thread_id, author, body, created_at, revision) values ('c', 't', 'old', 'b', now(), 1)`,
		`update release_request set deploy_hold = true, deploy_hold_by = 'old', deploy_hold_at = now() where id = 'r'`,
	} {
		exec(t, pool, write)
	}
	if got := count(t, pool, `select count(*) from release_request_participant where agent_id is null`); got != 2 {
		t.Fatalf("%d participants without an id, want 2", got)
	}
}

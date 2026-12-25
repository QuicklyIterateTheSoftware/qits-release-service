package migrations_test

// V0049 imports the old qits-projects history (qits-4314) from the staged
// schema legacy_projects. That schema's name is fixed and database-wide, so
// these tests run one at a time on this package's own embedded Postgres.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
	"qits.wohlben.eu/qits-release-service/migrations"
)

func TestMain(m *testing.M) { os.Exit(pgtest.Run(m)) }

var ctx = context.Background()

// legacyVersion is the import's migration.
const legacyVersion = "V0049__"

// wantRequests is how many requests the old database held; the import
// fails with fewer.
const wantRequests = 11757

// upTo is the migrations before version.
func upTo(t *testing.T, version string) fs.FS {
	t.Helper()
	all, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		t.Fatal(err)
	}
	out := fstest.MapFS{}
	for _, e := range all {
		if e.Name() >= version {
			continue
		}
		b, err := fs.ReadFile(migrations.FS, e.Name())
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = &fstest.MapFile{Data: b}
	}
	return out
}

// database is a fresh schema migrated to just before the import. It drops
// the staging schema when the test ends.
func database(t *testing.T) *db.Pool {
	t.Helper()
	admin, err := pgxpool.New(ctx, pgtest.DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	schema := "t_" + hex.EncodeToString(b)
	if _, err := admin.Exec(ctx, "create schema "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		defer admin.Close()
		_, _ = admin.Exec(ctx, "drop schema if exists legacy_projects cascade")
		_, _ = admin.Exec(ctx, "drop schema "+schema+" cascade")
	})
	cfg := admin.Config()
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := db.Migrate(ctx, pool, upTo(t, legacyVersion), db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	return pool
}

// migrate applies the rest: the import, then the drop of the staging.
func migrate(pool *db.Pool) error {
	_, err := db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{})
	return err
}

func exec(t *testing.T, pool *db.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(ctx, sql, args...); err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}
}

func count(t *testing.T, pool *db.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}
	return n
}

// stage creates the old tables as the operator copied them (CREATE TABLE
// AS: the old column types, no constraints).
func stage(t *testing.T, pool *db.Pool) {
	t.Helper()
	exec(t, pool, `
create schema legacy_projects;
create table legacy_projects.release_request (
    id varchar, repo_id varchar, project_id varchar, repo_name varchar, merged_sha varchar, state varchar,
    detail text, version varchar, created_at timestamptz, updated_at timestamptz, causation_id uuid,
    armed_at timestamptz, retryable boolean, conflict_detail text, gate_ticket_id varchar, superseded_by varchar,
    rejecting_run_id varchar, gate_ticket_closed_at timestamptz, qa_announced_sha varchar, number bigint,
    qualified_id varchar, backing_branch varchar, rejecting_gate varchar, approval_content_reasons text,
    approval_content_fold varchar, refold_owed_at timestamptz, refold_owed_reason text, qa_interrupted_sha varchar,
    queued_behind varchar, qa_interrupted_by text, deploy_hold boolean, deploy_hold_by text,
    deploy_hold_at timestamptz, deploy_hold_reason text, qa_announced_at timestamptz);
create table legacy_projects.release_request_source (
    id varchar, request_id varchar, kind varchar, name varchar, added_at timestamptz, added_by varchar,
    causation_id uuid, priority varchar, feature boolean, explicit_join boolean, label varchar);
create table legacy_projects.release_request_participant (request_id varchar, principal varchar, first_seen_at timestamptz);
create table legacy_projects.release_request_approval (
    id varchar, request_id varchar, merged_sha varchar, decision varchar, actor varchar, note text,
    decided_at timestamptz, causation_id uuid, approver_roles text);
create table legacy_projects.release_request_approval_notice (
    request_id varchar, merged_sha varchar, requirement_id varchar, state varchar, reason text, admits text,
    excludes_authors boolean, detail text, announced_at timestamptz);
create table legacy_projects.release_request_source_move (
    id varchar, repository_id varchar, from_request_id varchar, to_request_id varchar, branch varchar,
    moved_by varchar, reason text, moved_at timestamptz);
create table legacy_projects.release_request_upstream_override (
    request_id varchar, upstream_request_id varchar, decided_by varchar, decided_at timestamptz, note text, causation_id uuid);
create table legacy_projects.release_request_automation_waiver (
    id varchar, request_id varchar, merged_sha varchar, actor varchar, reason text, waived_at timestamptz, causation_id uuid);
create table legacy_projects.branch_delivery (
    project_id varchar, repo_id varchar, repo_name text, branch text, step varchar, request_id varchar,
    qualified_id text, fold_sha text, run_id text, version varchar, changed_at timestamptz, fold_attempt text,
    deleted_sha text);
create table legacy_projects.repository (id varchar, project_id varchar, url varchar, main_branch varchar);
create table legacy_projects.repository_name (id varchar, project_id varchar, repository_id varchar, name varchar);`)
}

// legacy adds one old request.
func legacy(t *testing.T, pool *db.Pool, id, repo, repoName string, number int, state, sha string, detail, conflict, version, supersededBy, queuedBehind any) {
	t.Helper()
	qid := repoName + "-rr-" + strconv.Itoa(number)
	exec(t, pool, `
insert into legacy_projects.release_request (id, repo_id, project_id, repo_name, merged_sha, state, detail, version,
    created_at, updated_at, retryable, conflict_detail, superseded_by, number, qualified_id, backing_branch, queued_behind,
    deploy_hold)
values ($1, $2, 'p-qits', $3, $4, $5, $6, $7, timestamptz '2026-11-01T10:00:00Z', timestamptz '2026-11-01T11:00:00Z', true,
    $8, $9, $10, $11::varchar, 'release/' || $11::varchar, $12, false)`,
		id, repo, repoName, nilIfEmpty(sha), state, detail, version, conflict, supersededBy, number, qid, queuedBehind)
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// filler stages n more finalized requests of one more repository, numbered
// from 1, so the import reaches the old database's size.
func filler(t *testing.T, pool *db.Pool, n int) {
	t.Helper()
	exec(t, pool, `
insert into legacy_projects.release_request (id, repo_id, project_id, repo_name, merged_sha, state, version, created_at,
    updated_at, number, qualified_id, backing_branch)
select 'fill-' || i, 'repo-c', 'p-qits', 'qits-c-service', lpad(i::text, 40, '0'), 'FINALIZED', '2026.1001.' || i,
       timestamptz '2026-10-01T00:00:00Z' + i * interval '1 minute', timestamptz '2026-10-01T00:00:00Z' + i * interval '1 minute',
       i, 'qits-c-service-rr-' || i, 'release/qits-c-service-rr-' || i
from generate_series(1, $1::int) i`, n)
}

// existing is a request qits-release made itself, before the import.
func existing(t *testing.T, pool *db.Pool) {
	t.Helper()
	exec(t, pool, `
insert into release_request (id, repo_id, project_id, project_slug, repo_name, short_slug, number, qualified_id,
    fold_branch, main_branch, state, merged_sha, version, created_at, updated_at, attempt_started_at, state_since)
values ('new-1', 'repo-a', 'p-qits', 'qits', 'qits-a-goservice', 'qa', 1, 'qa-rr-1', 'rel/qa-rr-1/fold', 'main',
    'FINALIZED', 'aaaa', '2026.1215.1', timestamptz '2026-12-15T00:00:00Z', timestamptz '2026-12-15T00:00:00Z',
    timestamptz '2026-12-15T00:00:00Z', timestamptz '2026-12-15T00:00:00Z');
insert into repository_counter (repo_id, last_number) values ('repo-a', 1);
insert into branch_delivery (project_id, project_slug, repo_id, repo_name, branch, step, request_id, qualified_id, changed_at)
values ('p-qits', 'qits', 'repo-a', 'qits-a-goservice', 'ticket/qits-1', 'LIVE', 'new-1', 'qa-rr-1', timestamptz '2026-12-15T00:00:00Z');`)
}

// fixture stages six hand-made requests with their children and the
// filler, wantRequests in all.
func fixture(t *testing.T, pool *db.Pool) {
	t.Helper()
	stage(t, pool)
	// repo-a has a new request too; repo-b was retired.
	legacy(t, pool, "old-1", "repo-a", "qits-a-service", 1, "FINALIZED", "s1", "Released.", "a conflict", "2026.1101.1", nil, nil)
	legacy(t, pool, "old-2", "repo-a", "qits-a-service", 2, "PENDING", "s2", "Waiting for a CI verdict", nil, nil, nil, "old-1")
	legacy(t, pool, "old-3", "repo-b", "qits-b-service", 1, "RELEASED", "s3", nil, nil, "2026.1101.3", nil, nil)
	legacy(t, pool, "old-4", "repo-b", "qits-b-service", 2, "REJECTED", "s4", "Build failed", nil, nil, nil, nil)
	legacy(t, pool, "old-5", "repo-b", "qits-b-service", 3, "OBSOLETE", "s5", nil, nil, "2026.1101.5", "old-6", nil)
	legacy(t, pool, "old-6", "repo-b", "qits-b-service", 4, "WITHDRAWN", "", "", nil, nil, "gone-id", nil)
	filler(t, pool, wantRequests-6)
	exec(t, pool, `
insert into legacy_projects.release_request_source (id, request_id, kind, name, added_at, added_by, priority, feature, explicit_join)
values ('src-1', 'old-1', 'BRANCH', 'main', timestamptz '2026-11-01T10:00:00Z', null, 'LOWEST', false, false),
       ('src-2', 'old-1', 'BRANCH', 'ticket/qits-7', timestamptz '2026-11-01T10:01:00Z', 'ana', 'HIGH', true, true),
       ('src-3', 'old-2', 'BRANCH', 'ticket/qits-8', null, 'ana', null, null, null);
insert into legacy_projects.release_request_participant (request_id, principal, first_seen_at)
values ('old-1', 'ana', now()), ('old-1', 'bo', now()), ('old-4', 'ana', now());
insert into legacy_projects.release_request_approval (id, request_id, merged_sha, decision, actor, note, decided_at, approver_roles)
values ('ap-1', 'old-1', 's1', 'APPROVED', 'ana', 'fine', timestamptz '2026-11-01T10:30:00Z', 'person'),
       ('ap-2', 'old-4', 's4', 'APPROVED', 'desk-1', null, timestamptz '2026-11-01T10:30:00Z', '');
insert into legacy_projects.release_request_approval_notice (request_id, merged_sha, requirement_id, state, reason, admits, excludes_authors, detail, announced_at)
values ('old-1', 's1', 'manual-review', 'OPEN', 'configured by manual-review', 'person', false, null, timestamptz '2026-11-01T10:05:00Z'),
       ('old-1', 's1', 'manual-review', 'SATISFIED', 'configured by manual-review', 'person', false, null, timestamptz '2026-11-01T10:31:00Z'),
       ('old-1', 's1', 'config-directory', 'OPEN', 'touches .config/qits/', 'person', false, '.config/qits/a.yml, .config/qits/b.yml', timestamptz '2026-11-01T10:04:00Z'),
       ('old-1', 's1', 'automation:screenshot-baselines', 'OPEN', 'Screenshot baselines changed', 'agent person', false, 'a.png, b.png', timestamptz '2026-11-01T10:06:00Z'),
       ('old-1', 's1', 'no-changes', 'OPEN', 'nothing changed', 'desk person', true, null, timestamptz '2026-11-01T10:07:00Z'),
       ('old-1', 's1', 'no-changes', 'VOID', 'nothing changed', 'desk person', true, null, timestamptz '2026-11-01T10:08:00Z'),
       ('old-1', 's0', 'artifact-declarations', 'OPEN', 'declarations', 'agent person', false, '.config/qits/release.yml', timestamptz '2026-11-01T10:02:00Z'),
       ('old-4', 's3', 'manual-review', 'OPEN', 'configured by manual-review', 'person', false, null, timestamptz '2026-11-01T10:02:00Z');
insert into legacy_projects.release_request_source_move (id, repository_id, from_request_id, to_request_id, branch, moved_by, reason, moved_at)
values ('mv-1', 'repo-a', 'old-2', 'old-1', 'ticket/qits-7', 'ana', 'moved on', timestamptz '2026-11-01T10:10:00Z');
insert into legacy_projects.release_request_upstream_override (request_id, upstream_request_id, decided_by, decided_at, note)
values ('old-2', 'old-4', 'ana', timestamptz '2026-11-01T10:20:00Z', 'go ahead');
insert into legacy_projects.release_request_automation_waiver (id, request_id, merged_sha, actor, reason, waived_at)
values ('wv-1', 'old-1', 's1', 'ana', 'not needed', timestamptz '2026-11-01T10:25:00Z');
insert into legacy_projects.branch_delivery (project_id, repo_id, repo_name, branch, step, request_id, qualified_id, fold_sha, changed_at, deleted_sha)
values ('p-qits', 'repo-a', 'qits-a-service', 'ticket/qits-1', 'WITHDRAWN', 'old-2', 'qits-a-service-rr-2', 's2', timestamptz '2026-11-01T10:00:00Z', 'dead'),
       ('p-qits', 'repo-a', 'qits-a-service', 'ticket/qits-7', 'LIVE', 'old-1', 'qits-a-service-rr-1', 's1', timestamptz '2026-11-01T11:00:00Z', null);`)
}

// request is one imported row, as text where that is simpler to compare.
type request struct {
	state, shortSlug, qualifiedID, foldBranch, mainBranch, projectSlug string
	detail, queuedBehind, supersededBy                                 *string
	number                                                             int64
	retryable, timingValid, legacy                                     bool
	refsAt, finishedAt, sinceAt, updatedAt, startedAt, createdAt       string
	owed                                                               *string
}

func read(t *testing.T, pool *db.Pool, id string) request {
	t.Helper()
	var r request
	err := pool.QueryRow(ctx, `
select state, short_slug, qualified_id, fold_branch, main_branch, project_slug, detail, queued_behind, superseded_by,
       number, retryable, timing_valid, legacy, refs_deleted_at::text, attempt_finished_at::text, state_since::text,
       updated_at::text, attempt_started_at::text, created_at::text, fold_owed_at::text
from release_request where id = $1`, id).Scan(&r.state, &r.shortSlug, &r.qualifiedID, &r.foldBranch, &r.mainBranch,
		&r.projectSlug, &r.detail, &r.queuedBehind, &r.supersededBy, &r.number, &r.retryable, &r.timingValid, &r.legacy,
		&r.refsAt, &r.finishedAt, &r.sinceAt, &r.updatedAt, &r.startedAt, &r.createdAt, &r.owed)
	if err != nil {
		t.Fatalf("%s: %v", id, err)
	}
	return r
}

func str(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

// The import brings every old request and child row in as legacy rows,
// ended and done with, and changes nothing qits-release wrote itself.
func TestTheImportBringsTheOldHistory(t *testing.T) {
	pool := database(t)
	existing(t, pool)
	before := count(t, pool, `select count(*) from release_request`)
	fixture(t, pool)
	var oldRow string
	if err := pool.QueryRow(ctx, `select to_jsonb(r)::text from release_request r where id = 'new-1'`).Scan(&oldRow); err != nil {
		t.Fatal(err)
	}
	if err := migrate(pool); err != nil {
		t.Fatal(err)
	}

	// Every request, and nothing qits-release wrote changed.
	if n := count(t, pool, `select count(*) from release_request where legacy`); n != wantRequests {
		t.Fatalf("%d legacy requests, want %d", n, wantRequests)
	}
	if n := count(t, pool, `select count(*) from release_request where not legacy`); n != before {
		t.Fatalf("%d own requests, want %d", n, before)
	}
	var newRow string
	if err := pool.QueryRow(ctx, `select (to_jsonb(r) - 'legacy' - 'deploy_hold_by_agent_id')::text from release_request r where id = 'new-1'`).Scan(&newRow); err != nil {
		t.Fatal(err)
	}
	if newRow != oldRow {
		t.Fatalf("the own request changed:\n%s\n%s", oldRow, newRow)
	}

	// A finalized one: the old number beside the new one, the new short
	// slug of its repository, both details, done with in every clock.
	r := read(t, pool, "old-1")
	if r.state != "FINALIZED" || r.number != 1 || r.shortSlug != "qa" || r.qualifiedID != "qits-a-service-rr-1" ||
		r.foldBranch != "release/qits-a-service-rr-1" || r.mainBranch != "main" || r.projectSlug != "qits" ||
		str(r.detail) != "Released.\na conflict" || r.retryable || r.timingValid || !r.legacy || r.owed != nil {
		t.Fatalf("%+v %s", r, str(r.detail))
	}
	if r.refsAt != r.updatedAt || r.finishedAt != r.updatedAt || r.sinceAt != r.updatedAt || r.startedAt != r.createdAt {
		t.Fatalf("clocks: %+v", r)
	}
	// Open states end WITHDRAWN, naming what they were; nothing is queued.
	for id, want := range map[string]string{
		"old-2": "Ended when qits-projects retired (2026-12-11); was PENDING: Waiting for a CI verdict",
		"old-3": "Ended when qits-projects retired (2026-12-11); was RELEASED",
		"old-4": "Ended when qits-projects retired (2026-12-11); was REJECTED: Build failed",
	} {
		r := read(t, pool, id)
		if r.state != "WITHDRAWN" || str(r.detail) != want || r.queuedBehind != nil {
			t.Fatalf("%s: %s %q %s", id, r.state, str(r.detail), str(r.queuedBehind))
		}
	}
	// A retired repository has no short slug; a successor is kept, an
	// unknown one is not; an empty detail stays empty.
	if r := read(t, pool, "old-3"); r.shortSlug != "" {
		t.Fatalf("short slug %q", r.shortSlug)
	}
	if r := read(t, pool, "old-5"); r.state != "OBSOLETE" || str(r.supersededBy) != "old-6" || r.detail != nil {
		t.Fatalf("%+v", r)
	}
	if r := read(t, pool, "old-6"); r.state != "WITHDRAWN" || r.supersededBy != nil || r.detail != nil {
		t.Fatalf("%+v", r)
	}
	if n := count(t, pool, `select count(*) from release_request where legacy and state not in ('FINALIZED', 'WITHDRAWN', 'OBSOLETE')`); n != 0 {
		t.Fatalf("%d legacy requests open", n)
	}
	if n := count(t, pool, `select count(*) from release_request where legacy and refs_deleted_at is null`); n != 0 {
		t.Fatalf("%d legacy requests owe a ref cleanup", n)
	}

	// Every child row.
	for table, want := range map[string]int{
		"release_request_source": 3, "release_request_participant": 3, "release_approval": 2,
		"release_approval_notice": 8, "release_request_source_move": 1, "release_upstream_override": 1,
		"release_automation_waiver": 1,
	} {
		if n := count(t, pool, `select count(*) from `+table); n != want {
			t.Fatalf("%s: %d rows, want %d", table, n, want)
		}
	}
	var priority, addedAt string
	var feature, explicit bool
	if err := pool.QueryRow(ctx, `select priority, added_at::text, feature, explicit_join from release_request_source
		where request_id = 'old-2' and branch = 'ticket/qits-8' and head_sha is null`).Scan(&priority, &addedAt, &feature, &explicit); err != nil {
		t.Fatal(err)
	}
	if priority != "MEDIUM" || feature || explicit || addedAt != read(t, pool, "old-2").createdAt {
		t.Fatalf("%s %s %v %v", priority, addedAt, feature, explicit)
	}
	var roles []string
	var kind string
	if err := pool.QueryRow(ctx, `select roles, kind from release_approval where id = 'ap-1'`).Scan(&roles, &kind); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(roles, []string{"person"}) || kind != "SHA" {
		t.Fatalf("%v %s", roles, kind)
	}
	if err := pool.QueryRow(ctx, `select roles from release_approval where id = 'ap-2'`).Scan(&roles); err != nil || len(roles) != 0 {
		t.Fatalf("%v %v", roles, err)
	}
	var minted bool
	if err := pool.QueryRow(ctx, `select minted from release_request_source_move where from_request = 'old-2' and to_request = 'old-1'`).Scan(&minted); err != nil || minted {
		t.Fatalf("%v %v", minted, err)
	}

	// The requirements of the last fold, not voided, in the service's
	// order, and their reading: none for a request whose notices were
	// all on another fold.
	type req struct {
		id       string
		position int32
		admits   []string
		excludes bool
		detail   []string
	}
	rows, err := pool.Query(ctx, `select requirement_id, position, admits, excludes_authors, detail from release_approval_requirement
		where request_id = 'old-1' and sha = 's1' order by position, requirement_id`)
	if err != nil {
		t.Fatal(err)
	}
	var got []req
	for rows.Next() {
		var x req
		if err := rows.Scan(&x.id, &x.position, &x.admits, &x.excludes, &x.detail); err != nil {
			t.Fatal(err)
		}
		got = append(got, x)
	}
	if rows.Err() != nil {
		t.Fatal(rows.Err())
	}
	want := []req{
		{"manual-review", 100, []string{"person"}, false, []string{}},
		{"config-directory", 200, []string{"person"}, false, []string{".config/qits/a.yml", ".config/qits/b.yml"}},
		{"automation:screenshot-baselines", 600, []string{"agent", "person"}, false, []string{"a.png", "b.png"}},
	}
	if len(got) != len(want) {
		t.Fatalf("%+v", got)
	}
	for i := range want {
		if got[i].id != want[i].id || got[i].position != want[i].position || !slices.Equal(got[i].admits, want[i].admits) ||
			got[i].excludes != want[i].excludes || !slices.Equal(got[i].detail, want[i].detail) {
			t.Fatalf("%d: %+v, want %+v", i, got[i], want[i])
		}
	}
	if n := count(t, pool, `select count(*) from release_approval_requirement`); n != 3 {
		t.Fatalf("%d requirements", n)
	}
	// Read when the first of them was announced.
	if n := count(t, pool, `select count(*) from release_approval_reading
		where request_id = 'old-1' and sha = 's1' and read_at = timestamptz '2026-11-01T10:04:00Z'`); n != 1 {
		t.Fatal("no reading at the first announcement")
	}
	if n := count(t, pool, `select count(*) from release_approval_reading`); n != 1 {
		t.Fatalf("%d readings", n)
	}

	// A branch's delivery the service recorded stays; an old one of
	// another branch comes in.
	var step string
	if err := pool.QueryRow(ctx, `select step from branch_delivery where repo_id = 'repo-a' and branch = 'ticket/qits-1'`).Scan(&step); err != nil || step != "LIVE" {
		t.Fatalf("%s %v", step, err)
	}
	var slug string
	if err := pool.QueryRow(ctx, `select step, project_slug from branch_delivery where repo_id = 'repo-a' and branch = 'ticket/qits-7'`).Scan(&step, &slug); err != nil || step != "LIVE" || slug != "qits" {
		t.Fatalf("%s %s %v", step, slug, err)
	}
}

// After every migration the staging schema is gone and the imported rows
// stay.
func TestTheStagingIsDroppedAfterTheImport(t *testing.T) {
	pool := database(t)
	existing(t, pool)
	fixture(t, pool)
	if err := migrate(pool); err != nil {
		t.Fatal(err)
	}
	if n := count(t, pool, `select count(*) from pg_namespace where nspname = 'legacy_projects'`); n != 0 {
		t.Fatal("legacy_projects stayed")
	}
	if n := count(t, pool, `select count(*) from release_request where legacy`); n != wantRequests {
		t.Fatalf("%d legacy requests, want %d", n, wantRequests)
	}
	if n := count(t, pool, `select count(*) from release_request_source`); n != 3 {
		t.Fatalf("%d sources", n)
	}
	if n := count(t, pool, `select count(*) from schema_migrations where version = 50`); n != 1 {
		t.Fatal("not applied")
	}
}

// A number is unique among the service's own requests only; a legacy
// request is unique by its qualified id, in any case.
func TestNumbersAndQualifiedIDsAfterTheImport(t *testing.T) {
	pool := database(t)
	existing(t, pool)
	if err := migrate(pool); err != nil {
		t.Fatal(err)
	}
	insert := func(id string, number int, qid string, legacy bool) error {
		_, err := pool.Exec(ctx, `
insert into release_request (id, repo_id, project_id, short_slug, number, qualified_id, fold_branch, main_branch, state,
    created_at, updated_at, legacy)
values ($1::varchar, 'repo-a', 'p-qits', 'qa', $2, $3, 'f-' || $1::varchar, 'main', 'FINALIZED', now(), now(), $4)`, id, number, qid, legacy)
		return err
	}
	unique := func(err error) bool {
		var pg *pgconn.PgError
		return errors.As(err, &pg) && pg.Code == "23505"
	}
	if err := insert("l-1", 1, "qits-a-service-rr-1", true); err != nil {
		t.Fatalf("a legacy request with a taken number: %v", err)
	}
	if err := insert("l-2", 1, "QITS-A-SERVICE-RR-1", true); !unique(err) {
		t.Fatalf("a second legacy request with the same qualified id: %v", err)
	}
	if err := insert("n-2", 1, "qa-rr-1b", false); !unique(err) {
		t.Fatalf("a second own request with number 1: %v", err)
	}
	if err := insert("n-3", 2, "qa-rr-2", false); err != nil {
		t.Fatal(err)
	}
}

// A database without the staging schema and without older requests (a
// fresh one) skips the import.
func TestAFreshDatabaseSkipsTheImport(t *testing.T) {
	pool := database(t)
	existing(t, pool)
	if err := migrate(pool); err != nil {
		t.Fatal(err)
	}
	if n := count(t, pool, `select count(*) from release_request where legacy`); n != 0 {
		t.Fatalf("%d legacy requests", n)
	}
	if n := count(t, pool, `select count(*) from schema_migrations where version = 49`); n != 1 {
		t.Fatal("not applied")
	}
}

// The import stops, leaving nothing behind, when the staging is missing
// on a database that has older requests, when it is short of requests, and
// when a child row cannot come in.
// failure is a staging the import refuses, and the words its error names.
type failure struct {
	name, words string
	prepare     func(t *testing.T, pool *db.Pool)
}

// orphan stages every request and one child row of a request that is not
// staged: that row cannot come in.
func orphan(row, rows, insert string) failure {
	return failure{"an orphan " + row, "0 of 1 " + rows + " imported", func(t *testing.T, pool *db.Pool) {
		stage(t, pool)
		filler(t, pool, wantRequests)
		exec(t, pool, insert)
	}}
}

func TestTheImportFailsLoudly(t *testing.T) {
	for _, c := range []failure{
		{"no staging but older requests", "legacy_projects is missing", func(t *testing.T, pool *db.Pool) {
			exec(t, pool, `update release_request set created_at = timestamptz '2026-12-11T23:59:59Z' where id = 'new-1'`)
		}},
		{"too few requests", "legacy requests imported, want 11757", func(t *testing.T, pool *db.Pool) {
			stage(t, pool)
			legacy(t, pool, "old-1", "repo-a", "qits-a-service", 1, "FINALIZED", "s1", nil, nil, nil, nil, nil)
		}},
		orphan("source", "sources", `insert into legacy_projects.release_request_source (id, request_id, kind, name, added_at, priority, feature, explicit_join)
			values ('s', 'nobody', 'BRANCH', 'main', now(), 'LOWEST', false, false)`),
		orphan("participant", "participants", `insert into legacy_projects.release_request_participant (request_id, principal) values ('nobody', 'ana')`),
		orphan("approval", "approvals", `insert into legacy_projects.release_request_approval (id, request_id, merged_sha, decision, actor, decided_at, approver_roles)
			values ('a', 'nobody', 's', 'APPROVED', 'ana', now(), 'person')`),
		orphan("approval notice", "approval notices", `insert into legacy_projects.release_request_approval_notice (request_id, merged_sha, requirement_id, state, announced_at)
			values ('nobody', 's', 'manual-review', 'OPEN', now())`),
		orphan("source move", "source moves", `insert into legacy_projects.release_request_source_move (id, from_request_id, to_request_id, branch, reason, moved_at)
			values ('m', 'nobody', 'fill-1', 'main', 'moved', now())`),
		orphan("upstream override", "upstream overrides", `insert into legacy_projects.release_request_upstream_override (request_id, upstream_request_id, decided_by, decided_at)
			values ('fill-1', 'nobody', 'ana', now())`),
		orphan("automation waiver", "automation waivers", `insert into legacy_projects.release_request_automation_waiver (id, request_id, merged_sha, actor, reason, waived_at)
			values ('w', 'nobody', 's', 'ana', 'no', now())`),
		{"a qualified id taken twice", "legacy requests imported", func(t *testing.T, pool *db.Pool) {
			stage(t, pool)
			filler(t, pool, wantRequests)
			exec(t, pool, `update legacy_projects.release_request set qualified_id = 'QITS-C-SERVICE-RR-1' where id = 'fill-2'`)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := database(t)
			existing(t, pool)
			c.prepare(t, pool)
			err := migrate(pool)
			if err == nil || !strings.Contains(err.Error(), c.words) {
				t.Fatalf("got %v, want an error naming %q", err, c.words)
			}
			if n := count(t, pool, `select count(*) from schema_migrations where version = 49`); n != 0 {
				t.Fatal("recorded as applied")
			}
			if n := count(t, pool, `select count(*) from information_schema.columns
				where table_schema = current_schema() and table_name = 'release_request' and column_name = 'legacy'`); n != 0 {
				t.Fatal("the legacy column stayed")
			}
		})
	}
}

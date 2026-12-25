-- qits-5225: the full report of a build, uploaded by its step `submit reports`:
-- every test with its message, stack trace and output, and the rest as JSON.
--
-- release_report: one row per release request, the newest report. sha is the
-- commit it was made from: the report is outdated when that is not the
-- request's current commit, and nothing else decides it. payload holds the
-- coverage by file, the pacts, the verifications, the uncovered operations and
-- the number of warnings; bytes is the size of all its texts. The checkout pass
-- prunes the tests and the payload (pruned_at), and keeps the row with its
-- numbers.
--
-- release_report_test: a row per test, so that a reader takes the list without
-- the texts, and one test's texts alone. Postgres compresses the long ones.
--
-- release_report_totals: the numbers of a repository's last green build (GREEN)
-- and of its newest released version (RELEASED), with the tests per suite. It
-- names the request and has no foreign key: it outlives the request and its
-- report.
--
-- The index finds a step run by its nonce, which is all the upload has.
--
-- New tables and an index: the previous binary neither reads nor writes them, so
-- it runs beside this schema and can be rolled back to. The foreign key and the
-- index lock release_request and release_step_run against writes, milliseconds
-- once held; they are waited for 5 s at most, then the start fails and rolls
-- back whole.
set local lock_timeout = '5s';

create table release_report (
    request_id  varchar(36)  primary key references release_request (id) on delete cascade,
    step_run_id bigint       not null,
    sha         varchar(40)  not null,
    stored_at   timestamptz  not null,
    tests       integer      not null,
    failed      integer      not null,
    skipped     integer      not null,
    duration_ms bigint       not null,
    lines       bigint,
    covered     bigint,
    payload     jsonb        not null,
    bytes       bigint       not null,
    pruned_at   timestamptz
);

create table release_report_test (
    request_id  varchar(36)  not null references release_report (request_id) on delete cascade,
    position    integer      not null,
    suite       text         not null,
    name        text         not null,
    file        text         not null,
    status      varchar(8)   not null,
    duration_ms bigint       not null,
    message     text         not null,
    stack       text         not null,
    output      text         not null,
    primary key (request_id, position)
);

create table release_report_totals (
    repo_id      varchar(64)  not null,
    basis        varchar(8)   not null,
    qualified_id varchar(80)  not null,
    sha          varchar(40)  not null,
    version      varchar(64),
    at           timestamptz  not null,
    tests        integer      not null,
    failed       integer      not null,
    skipped      integer      not null,
    duration_ms  bigint       not null,
    lines        bigint,
    covered      bigint,
    suites       jsonb        not null,
    primary key (repo_id, basis)
);

create index ix_release_step_run_nonce on release_step_run (nonce) where nonce is not null;

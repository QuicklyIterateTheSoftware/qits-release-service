-- qits-4741: flaky tests. A test is flaky when it passed before, failed, and
-- passed again on the commit it failed at: green, red, green. Red then green
-- alone is not enough, since every fixed failure looks like that.
--
-- The schema is safe beside the previous binary, which neither reads nor
-- writes any of it.
set local lock_timeout = '5s';
set local statement_timeout = '30s';

-- How often the step ran again because only tests failed.
alter table release_step_run add column test_retries integer not null default 0;

-- Every test that passed once, by the name its JUnit report gives it, and
-- when first. A row per test, not per run: the first pass is what the rule asks.
create table release_test_pass (
    repo_id    varchar(64)  not null,
    name       text         not null,
    first_sha  varchar(40)  not null,
    first_at   timestamptz  not null,
    primary key (repo_id, name)
);

-- One failure of one test in one attempt of a build step. passed_at is when
-- the same step passed at the same commit later; flaky says the test had
-- passed before the failure too. reported_at is when its ticket heard of it.
create table release_test_failure (
    id           bigserial    primary key,
    project_id   varchar(64)  not null,
    project_slug varchar(255),
    repo_id      varchar(64)  not null,
    repo_name    varchar(255),
    request_id   varchar(36)  not null,
    qualified_id varchar(255) not null,
    step_run_id  bigint       not null,
    step         varchar(255) not null,
    attempt      integer      not null,
    sha          varchar(40)  not null,
    name         text         not null,
    lines        jsonb        not null,
    failed_at    timestamptz  not null,
    passed_at    timestamptz,
    flaky        boolean      not null default false,
    reported_at  timestamptz,
    unique (step_run_id, attempt, name)
);

create index ix_release_test_failure_commit on release_test_failure (repo_id, sha, step) where passed_at is null;
create index ix_release_test_failure_flaky on release_test_failure (repo_id, name) where flaky;
create index ix_release_test_failure_owed on release_test_failure (id) where flaky and reported_at is null;

-- The newest ticket of a flaky test.
create table release_flaky_ticket (
    repo_id  varchar(64)  not null,
    name     text         not null,
    ticket   varchar(64)  not null,
    filed_at timestamptz  not null,
    primary key (repo_id, name)
);

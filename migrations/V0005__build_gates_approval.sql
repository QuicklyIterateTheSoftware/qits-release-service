-- qits-3377: the build of each fold, its gates and its approvals. Everything
-- here is per fold commit (sha): a new fold starts over, and what was decided
-- for an older one no longer counts. Nothing is deleted when the fold moves.

-- Why a step failed, or why an owed step blocks the build:
--   MEMORY         the kernel killed it for its memory
--   STEP_FAILED    it exited non-zero
--   LEASE_REFUSED  qits-system refused its lease
--   LEASE_LOST     the runner lost it too often
--   PLAN           its plan does not compose, or its inputs are unsafe
--   BUILDKIT       it builds images, which no build step may do yet (owed)
alter table release_step_run add column failure varchar(32);

-- A step's log as read, at most the newest lines, redacted: the read API
-- serves it once its lease and container are gone.
alter table release_step_run add column log_tail text;

-- The build verdict of one fold commit.
--   WAITING     its build steps did not start: checkout, dependencies or a gate
--   RUNNING     a build step started
--   GREEN       every build step passed
--   RED         a step of the fold failed; reason says why
--   BLOCKED     a build step is owed that cannot run here; reason says which
--   SUPERSEDED  a newer fold came before a verdict
create table release_build_verdict (
    request_id  varchar(36)   not null references release_request (id) on delete cascade,
    sha         varchar(40)   not null,
    state       varchar(16)   not null,
    reason      varchar(32),
    step_run_id bigint,
    detail      varchar(4000),
    created_at  timestamptz   not null,
    updated_at  timestamptz   not null,
    primary key (request_id, sha)
);

-- The gates of one fold commit, one row per kind (the Java kinds):
--   automations, upstream-in-flight, ci (the build verdict), approval.
-- state: PENDING, PASSED, FAILED or UNKNOWN.
create table release_gate (
    request_id varchar(36)   not null references release_request (id) on delete cascade,
    sha        varchar(40)   not null,
    kind       varchar(32)   not null,
    state      varchar(16)   not null,
    detail     varchar(4000),
    updated_at timestamptz   not null,
    primary key (request_id, sha, kind)
);

-- The approval requirements of one fold commit, read once per fold.
create table release_approval_requirement (
    request_id       varchar(36)   not null references release_request (id) on delete cascade,
    sha              varchar(40)   not null,
    requirement_id   varchar(255)  not null,
    position         integer       not null,
    reason           varchar(1000) not null,
    admits           text[]        not null,
    excludes_authors boolean       not null,
    detail           text[]        not null,
    primary key (request_id, sha, requirement_id)
);

-- That a fold's requirements were read: a fold may need none.
create table release_approval_reading (
    request_id varchar(36)  not null references release_request (id) on delete cascade,
    sha        varchar(40)  not null,
    read_at    timestamptz  not null,
    primary key (request_id, sha)
);

-- Every decision on a fold: APPROVED or DECLINED. roles are the approval
-- roles the actor held, relative to the request ("person", "agent", …).
create table release_approval (
    id         varchar(36)   primary key,
    request_id varchar(36)   not null references release_request (id) on delete cascade,
    merged_sha varchar(40)   not null,
    decision   varchar(16)   not null,
    actor      varchar(255)  not null,
    roles      text[]        not null,
    note       varchar(4000),
    decided_at timestamptz   not null
);

create index ix_release_approval_fold on release_approval (request_id, merged_sha, decided_at);

-- ApprovalRequirementChanged is announced once per request, fold,
-- requirement and state (OPEN, SATISFIED, DECLINED, VOID).
create table release_approval_notice (
    request_id     varchar(36)   not null references release_request (id) on delete cascade,
    sha            varchar(40)   not null,
    requirement_id varchar(255)  not null,
    state          varchar(16)   not null,
    announced_at   timestamptz   not null,
    primary key (request_id, sha, requirement_id, state)
);

-- A person or the delivery desk lifts the upstream-in-flight gate for one
-- upstream request. It never expires; writing the pair again overwrites it.
create table release_upstream_override (
    request_id          varchar(36)   not null references release_request (id) on delete cascade,
    upstream_request_id varchar(36)   not null references release_request (id) on delete cascade,
    decided_by          varchar(255)  not null,
    decided_at          timestamptz   not null,
    note                varchar(4000),
    primary key (request_id, upstream_request_id)
);

-- qits-3376: the standing checkout of a request. A request holds one volume
-- on one runner node for its whole life (qits-system's work volume
-- rel-<qualified id>). In it, one object store, the fold's worktree, one
-- worktree per source branch and one per automation. Checkout and
-- dependency steps run there as RELEASE leases of 0 MB.

-- The request's volume.
--   COMMISSIONING  a hold is owed; tried again at due_at
--   HELD           qits-system holds it on target_id
--   RELEASING      the request ended; its steps end, then the hold goes
--   RELEASED       qits-system holds it no more
create table release_volume (
    request_id  varchar(36)   primary key references release_request (id) on delete cascade,
    work_key    varchar(100)  not null unique,
    state       varchar(16)   not null,
    target_id   varchar(64),
    volume_name varchar(255),
    -- The fold the worktrees were last lined up with: merged_sha then.
    synced_sha  varchar(40),
    -- Failed tries of the hold or the release since the last success.
    attempts    integer       not null default 0,
    detail      varchar(4000),
    due_at      timestamptz   not null,
    created_at  timestamptz   not null,
    updated_at  timestamptz   not null
);

create index ix_release_volume_due on release_volume (state, due_at);

-- One worktree in the volume.
--   kind: FOLD, SOURCE (name is the branch) or AUTOMATION (name is its kind)
--   branch: what its checkout fetches (the source, or the fold branch)
--   generation: counts its moves; planned: the generation whose steps exist
--   sha: where its last checkout step left it
--   state: WAITING, CHECKOUT, DEPENDENCIES, READY, FAILED or LEFT
create table release_worktree (
    id          bigserial     primary key,
    request_id  varchar(36)   not null references release_request (id) on delete cascade,
    kind        varchar(16)   not null,
    name        varchar(255)  not null,
    path        varchar(255)  not null,
    branch      varchar(255)  not null,
    wanted_sha  varchar(40),
    generation  bigint        not null default 0,
    planned     bigint        not null default 0,
    sha         varchar(40),
    state       varchar(16)   not null,
    detail      varchar(4000),
    updated_at  timestamptz   not null,
    constraint uk_release_worktree unique (request_id, kind, name),
    constraint uk_release_worktree_path unique (request_id, path)
);

-- One step of one move of a worktree, and the lease that runs it.
--   QUEUED      waits for its turn
--   STARTING    its lease is asked for under owner_ref; lease_id may be unknown
--   LEASED      qits-system holds the lease, not running yet
--   RUNNING     its container runs
--   ENDING      superseded; its lease is being ended
--   SUCCEEDED, FAILED, SKIPPED, SUPERSEDED: done
--   OWED        a builtin qits-release cannot run here; a later feature must
create table release_step_run (
    id          bigserial     primary key,
    request_id  varchar(36)   not null references release_request (id) on delete cascade,
    worktree_id bigint        not null references release_worktree (id) on delete cascade,
    generation  bigint        not null,
    position    integer       not null,
    phase       varchar(16)   not null,
    step        varchar(255)  not null,
    owner       varchar(16)   not null,
    sha         varchar(40)   not null,
    -- The SHA-256 of the step's image, user and script.
    digest      varchar(64)   not null,
    state       varchar(16)   not null,
    owner_ref   varchar(100),
    lease_id    varchar(64),
    attempt     integer       not null default 1,
    exit_code   integer,
    oom_killed  boolean,
    detail      varchar(4000),
    created_at  timestamptz   not null,
    started_at  timestamptz,
    finished_at timestamptz,
    updated_at  timestamptz   not null
);

create index ix_release_step_run_worktree on release_step_run (worktree_id, generation, position);
create index ix_release_step_run_request on release_step_run (request_id, id);
create index ix_release_step_run_live on release_step_run (state)
    where state in ('QUEUED', 'STARTING', 'LEASED', 'RUNNING', 'ENDING');

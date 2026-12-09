-- qits-3601: a fold has one pipeline, a pipeline has jobs, a job has steps.
-- A pipeline is one move of a worktree (its generation); a job is a run of
-- consecutive steps in one place: the target's standing preparer, or the
-- request's own container. The steps stay release_step_run.
create table release_pipeline (
    id          bigserial     primary key,
    request_id  varchar(36)   not null references release_request (id) on delete cascade,
    worktree_id bigint        not null references release_worktree (id) on delete cascade,
    generation  bigint        not null,
    sha         varchar(40)   not null,
    created_at  timestamptz   not null,
    constraint uk_release_pipeline unique (worktree_id, generation)
);

create index ix_release_pipeline_request on release_pipeline (request_id, id);

--   place: PREPARER (the target's preparer) or CONTAINER (the request's)
create table release_job (
    id          bigserial     primary key,
    pipeline_id bigint        not null references release_pipeline (id) on delete cascade,
    position    integer       not null,
    name        varchar(100)  not null,
    place       varchar(16)   not null,
    constraint uk_release_job unique (pipeline_id, position)
);

alter table release_step_run add column job_id bigint references release_job (id) on delete set null;

-- A request's container (QITS_RELEASE_RUNNER=pipeline): one at a time,
-- from its first container step to a real barrier (nothing of the request
-- can start now, or a new fold).
--   LIVE   asked for or running; container_id once the target named it
--   ENDED  ended, by qits-release or by the target
create table release_container (
    id              bigserial     primary key,
    request_id      varchar(36)   not null references release_request (id) on delete cascade,
    owner_ref       varchar(100)  not null unique,
    container_id    varchar(64),
    image           varchar(500)  not null,
    fold_generation bigint        not null,
    state           varchar(16)   not null,
    detail          varchar(4000),
    idle_since      timestamptz,
    created_at      timestamptz   not null,
    updated_at      timestamptz   not null
);

create unique index uk_release_container_live on release_container (request_id) where state = 'LIVE';

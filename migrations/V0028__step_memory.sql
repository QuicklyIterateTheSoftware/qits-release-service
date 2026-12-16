-- qits-3958: what each step really used, so it asks for that and not its
-- declared worst case. One row per command that ended with a measured peak
-- (or an OOM kill): append only. A step's figure is read from its newest rows.
create table release_step_memory (
    id          bigserial    primary key,
    repo_id     varchar(64)  not null,
    phase       varchar(16)  not null,
    step        varchar(255) not null,
    owner       varchar(16)  not null,
    -- The most memory the command used at once, in MB: its container's
    -- memory less file cache, sampled while it ran.
    peak_mb     integer      not null check (peak_mb >= 0),
    -- The memory the command was given, in MB.
    limit_mb    integer      not null check (limit_mb >= 0),
    oom_killed  boolean      not null default false,
    step_run_id bigint,
    recorded_at timestamptz  not null default now()
);

create index ix_release_step_memory_step on release_step_memory (repo_id, phase, step, owner, id desc);

-- The figure the step declares (its memory:, else the fixed limit), and how
-- often it ran again at that figure after an OOM kill under a learned one
-- (charged to no attempt).
alter table release_step_run add column memory_declared_mb integer;
alter table release_step_run add column memory_retries integer not null default 0;

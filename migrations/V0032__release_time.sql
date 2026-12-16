-- qits-3996: what a request's release time is read from (owner rule
-- 2026-12-16). Only the latest attempt counts: a fold that landed, a rerun or
-- a retry starts it again. Time a step waits in the queue for its turn or for
-- room is left out.

-- A rerun of a phase (QA, PUBLISH, DEPLOY) or a retry of a failed release.
-- Append only.
create table release_rerun (
    id         bigserial    primary key,
    request_id varchar(36)  not null references release_request (id) on delete cascade,
    phase      varchar(16)  not null,
    at         timestamptz  not null
);

create index ix_release_rerun_request on release_rerun (request_id, at desc);

-- One wait of a step's lease in the queue: for its turn, a target or room.
-- ended_at is null while it waits; one open wait per step run.
create table release_queue_wait (
    id          bigserial    primary key,
    request_id  varchar(36)  not null references release_request (id) on delete cascade,
    step_run_id bigint       not null references release_step_run (id) on delete cascade,
    started_at  timestamptz  not null,
    ended_at    timestamptz,
    check (ended_at is null or ended_at >= started_at)
);

create index ix_release_queue_wait_request on release_queue_wait (request_id);
create unique index ux_release_queue_wait_open on release_queue_wait (step_run_id) where ended_at is null;

create index ix_release_request_fold_landed on release_request_fold (request_id, started_at desc) where outcome = 'FOLDED';

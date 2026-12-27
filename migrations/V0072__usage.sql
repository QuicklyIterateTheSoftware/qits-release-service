-- qits-5539: what a request's container and its node used over time.
--   release_usage     one row per container: at most 200 points, each with the
--                     running totals of the container and the node, and
--                     every_seconds, their distance (usage.Series);
--                     started_at and updated_at are this service's own clock
--   release_step_run.usage
--                     the totals at the start and the end of the step
--                     (daemonproto.StepUsage)
--
-- The schema is safe beside the previous binary: a new table and a nullable
-- column, which rewrites no row.
set local lock_timeout = '5s';

create table release_usage (
    lease_id      text        primary key,
    request_id    varchar(36) not null references release_request (id) on delete cascade,
    every_seconds int         not null,
    points        jsonb       not null,
    started_at    timestamptz not null default now(),
    updated_at    timestamptz not null default now()
);

create index release_usage_request on release_usage (request_id);
create index release_usage_updated on release_usage (updated_at);

alter table release_step_run add column usage jsonb;

-- name: ReadUsage :one
-- The points of a container.
select every_seconds, points from release_usage where lease_id = $1;

-- name: SaveUsage :execrows
-- A container of no request (a preparer) keeps none.
insert into release_usage (lease_id, request_id, every_seconds, points)
select @lease_id::text, c.request_id, @every_seconds::int, @points::jsonb
from release_container c where c.container_id = @lease_id::text
on conflict (lease_id) do update
set every_seconds = excluded.every_seconds, points = excluded.points, updated_at = now();

-- name: SnapshotUsage :execrows
-- Stores a container's snapshotted series with its actual start and end times
-- so target lookup and neighbour queries match the container's real window.
insert into release_usage (lease_id, request_id, every_seconds, points, started_at, updated_at)
select @lease_id::text, c.request_id, @every_seconds::int, @points::jsonb, @started_at::timestamptz, @updated_at::timestamptz
from release_container c where c.container_id = @lease_id::text
on conflict (lease_id) do update
set every_seconds = excluded.every_seconds,
    points = excluded.points,
    started_at = least(release_usage.started_at, excluded.started_at),
    updated_at = greatest(release_usage.updated_at, excluded.updated_at);

-- name: SetStepUsage :exec
-- Only for a step of the reporting container's own request. A step's lease_id
-- names its command, never the container.
update release_step_run s set usage = @usage::jsonb
from release_container c
where s.id = @id and s.attempt = @attempt and s.request_id = c.request_id and c.container_id = @lease_id::text;

-- name: ListUsage :many
-- The containers of a request with their points, oldest first, each with the
-- target of the steps that ran meanwhile.
select u.lease_id, u.every_seconds, u.points,
       (select s.target_id from release_step_run s
        where s.request_id = u.request_id and s.target_id is not null
          and s.started_at <= u.updated_at and coalesce(s.finished_at, u.updated_at) >= u.started_at
        order by s.id desc limit 1) as target_id
from release_usage u where u.request_id = $1
order by u.started_at, u.lease_id;

-- name: ListNeighbours :many
-- The other requests with a step on the target in that time, by the
-- containers' own rows so no table of steps is searched.
select distinct r.qualified_id
from release_usage u
join release_request r on r.id = u.request_id
where u.request_id <> @request_id::varchar
  and u.updated_at >= @since::timestamptz
  and u.started_at <= @until::timestamptz
  and exists (select 1 from release_step_run s
              where s.request_id = u.request_id and s.target_id = @target_id::text
                and s.started_at <= u.updated_at and coalesce(s.finished_at, u.updated_at) >= u.started_at)
order by r.qualified_id
limit 50;

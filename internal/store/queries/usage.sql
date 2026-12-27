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

-- name: SetStepUsage :exec
-- Only for a step that ran in the reporting container.
update release_step_run set usage = @usage::jsonb where id = @id and attempt = @attempt and lease_id = @lease_id::text;

-- name: ListUsage :many
-- The containers of a request with their points, oldest first, each with the
-- target its steps ran on.
select u.lease_id, u.every_seconds, u.points,
       (select s.target_id from release_step_run s
        where s.request_id = u.request_id and s.lease_id = u.lease_id and s.target_id is not null
        order by s.id limit 1) as target_id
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
              where s.request_id = u.request_id and s.lease_id = u.lease_id and s.target_id = @target_id::text)
order by r.qualified_id
limit 50;

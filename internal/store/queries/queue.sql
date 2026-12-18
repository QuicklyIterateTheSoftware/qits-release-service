-- The project-wide reads of the step runs and the order they run in (qits-3953).

-- name: ListQueueLiveSteps :many
-- The live step runs of a project's requests, with the request and the
-- worktree they belong to. turn_at is when the step's turn in its pipeline
-- came: when the step before it in the same move ended, else when it was
-- planned. The pipeline asks for its lease then, so it is the step's place
-- in the scheduler's queue. priority is the highest of the request's
-- sources, as its index in the priorities (requests.Priorities), the default's
-- when none names a known one; qits-system grants by it, then by
-- attempt_started_at (qits-3950, qits-3961). request_detail says why a
-- request that does not move by itself stopped (qits-3973).
select sqlc.embed(s), r.qualified_id, r.state as request_state, r.detail as request_detail, r.project_id, r.repo_id,
       coalesce(r.repo_name, '')::text as repo_name, w.kind as worktree_kind, w.name as worktree_name,
       coalesce((select max(p.finished_at) from release_step_run p
                 where p.worktree_id = s.worktree_id and p.generation = s.generation and p.position < s.position),
                s.created_at)::timestamptz as turn_at,
       coalesce((select max(array_position(sqlc.arg(priorities)::text[], src.priority)) - 1 from release_request_source src
                 where src.request_id = r.id), sqlc.arg(default_priority)::int)::int as priority,
       r.attempt_started_at
from release_step_run s
join release_request r on r.id = s.request_id
join release_worktree w on w.id = s.worktree_id
where (r.project_id = @project::text or r.project_slug = @project::text)
  and s.state in ('QUEUED', 'STARTING', 'LEASED', 'RUNNING', 'ENDING')
order by s.id
limit 5000;

-- name: ListQueueLiveStepsOfRequests :many
-- The live step runs of the given requests (a request list's order).
select sqlc.embed(s), r.qualified_id, r.state as request_state, r.project_id, r.repo_id,
       coalesce(r.repo_name, '')::text as repo_name, w.kind as worktree_kind, w.name as worktree_name,
       coalesce((select max(p.finished_at) from release_step_run p
                 where p.worktree_id = s.worktree_id and p.generation = s.generation and p.position < s.position),
                s.created_at)::timestamptz as turn_at
from release_step_run s
join release_request r on r.id = s.request_id
join release_worktree w on w.id = s.worktree_id
where s.request_id = any(@request_ids::text[])
  and s.state in ('QUEUED', 'STARTING', 'LEASED', 'RUNNING', 'ENDING')
order by s.id
limit 5000;

-- name: ListQueueEndedSteps :many
-- The ended step runs of a project's requests, newest first.
select sqlc.embed(s), r.qualified_id, r.state as request_state, r.project_id, r.repo_id,
       coalesce(r.repo_name, '')::text as repo_name, w.kind as worktree_kind, w.name as worktree_name
from release_step_run s
join release_request r on r.id = s.request_id
join release_worktree w on w.id = s.worktree_id
where (r.project_id = @project::text or r.project_slug = @project::text)
  and s.state = any(@states::text[])
  and (sqlc.narg(repository)::text is null or r.repo_id = sqlc.narg(repository)::text or r.repo_name = sqlc.narg(repository)::text)
  and (sqlc.narg(request)::text is null or r.id = sqlc.narg(request)::text or r.qualified_id = sqlc.narg(request)::text)
order by coalesce(s.finished_at, s.updated_at) desc, s.id desc
limit @max_rows::int;

-- name: GetQueueStep :one
-- One step run of a project's requests.
select sqlc.embed(s), r.qualified_id, r.state as request_state, r.project_id, r.repo_id,
       coalesce(r.repo_name, '')::text as repo_name, w.kind as worktree_kind, w.name as worktree_name
from release_step_run s
join release_request r on r.id = s.request_id
join release_worktree w on w.id = s.worktree_id
where (r.project_id = @project::text or r.project_slug = @project::text) and s.id = @id::bigint;

-- name: ListStepDurations :many
-- The median run time, in seconds, of the last five good runs of each step
-- of the given repositories.
select t.repo_id, t.phase, t.step, (percentile_cont(0.5) within group (order by t.secs))::float8 as seconds
from (
  select r.repo_id, s.phase, s.step, extract(epoch from (s.finished_at - s.started_at))::float8 as secs,
         row_number() over (partition by r.repo_id, s.phase, s.step order by s.finished_at desc, s.id desc) as rn
  from release_step_run s
  join release_request r on r.id = s.request_id
  where s.state = 'SUCCEEDED' and s.started_at is not null and s.finished_at is not null
    and r.repo_id = any(@repo_ids::text[]) and s.step = any(@steps::text[])
) t
where t.rn <= 5
group by t.repo_id, t.phase, t.step;

-- name: ListRequestPlacements :many
-- Where each of the given requests runs (qits-3961): its work volume and
-- the target holding it, and its live container.
select r.id as request_id, v.work_key, v.state as volume_state, v.target_id as volume_target_id,
       v.detail as volume_detail, c.container_id, c.state as container_state, c.detail as container_detail,
       c.idle_since as container_idle_since
from release_request r
left join release_volume v on v.request_id = r.id
left join release_container c on c.request_id = r.id and c.state = 'LIVE'
where r.id = any(@request_ids::text[]);

-- The project-wide reads of the step runs and the order they run in (qits-3953).

-- name: ListQueueLiveSteps :many
-- The live step runs of the projects' requests (ids or slugs; all
-- with @every_project), with the request and the worktree they belong to. turn_at is when the step's turn in its pipeline
-- came: when the step before it in the same move ended, else when it was
-- planned. The pipeline asks for its lease then, so it is the step's place
-- in the scheduler's queue. priority is the highest of the request's
-- sources, as its index in the priorities (requests.Priorities), the default's
-- when none names a known one; internal/nodehome grants by it, then by
-- attempt_started_at (qits-3950, qits-3961). request_detail says why a
-- request that does not move by itself stopped (qits-3973). job_place is
-- where the step's job was planned to run, as stored (qits-4253); null for a
-- step older than jobs.
select sqlc.embed(s), r.qualified_id, r.state as request_state, r.detail as request_detail, r.project_id, r.project_slug, r.repo_id,
       coalesce(r.repo_name, '')::text as repo_name, w.kind as worktree_kind, w.name as worktree_name, j.place as job_place,
       coalesce((select max(p.finished_at) from release_step_run p
                 where p.worktree_id = s.worktree_id and p.generation = s.generation and p.position < s.position),
                s.created_at)::timestamptz as turn_at,
       coalesce((select max(array_position(sqlc.arg(priorities)::text[], src.priority)) - 1 from release_request_source src
                 where src.request_id = r.id), sqlc.arg(default_priority)::int)::int as priority,
       r.attempt_started_at
from release_step_run s
join release_request r on r.id = s.request_id
join release_worktree w on w.id = s.worktree_id
left join release_job j on j.id = s.job_id
where (@every_project::bool or r.project_id = any(@projects::text[]) or r.project_slug = any(@projects::text[]))
  and s.state in ('QUEUED', 'STARTING', 'LEASED', 'RUNNING', 'ENDING')
order by s.id
limit 5000;

-- name: ListQueueLiveStepsOfRequests :many
-- The live step runs of the given requests (a request list's order).
select sqlc.embed(s), r.qualified_id, r.state as request_state, r.project_id, r.project_slug, r.repo_id,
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
-- The ended step runs of the projects' requests (ids or slugs; all
-- with @every_project), newest first. job_place is ''
-- without a job, and a subquery, not a join: Postgres then reads the jobs of
-- the rows it answers alone, not of every ended step before it sorts them
-- (qits-4253: 330 ms against 190 on 98,000 steps).
-- That all projects are meant is a parameter of its own (qits-5892): an empty
-- @projects alone names none.
select sqlc.embed(s), r.qualified_id, r.state as request_state, r.project_id, r.project_slug, r.repo_id,
       coalesce(r.repo_name, '')::text as repo_name, w.kind as worktree_kind, w.name as worktree_name,
       coalesce((select j.place from release_job j where j.id = s.job_id), '')::text as job_place
from release_step_run s
join release_request r on r.id = s.request_id
join release_worktree w on w.id = s.worktree_id
where (@every_project::bool or r.project_id = any(@projects::text[]) or r.project_slug = any(@projects::text[]))
  and s.state = any(@states::text[])
  and (sqlc.narg(repository)::text is null or r.repo_id = sqlc.narg(repository)::text or r.repo_name = sqlc.narg(repository)::text)
  and (sqlc.narg(request)::text is null or r.id = sqlc.narg(request)::text or lower(r.qualified_id) = lower(sqlc.narg(request)::text))
order by coalesce(s.finished_at, s.updated_at) desc, s.id desc
limit @max_rows::int;

-- name: ListQueueNewestEndedSteps :many
-- ListQueueEndedSteps among the newest 2,000 ended step runs of all projects
-- alone (qits-5892), which ix_release_step_run_ended gives without reading the
-- others. As many rows as @max_rows are the whole answer: an older step comes
-- after them. Fewer are not, and ListQueueEndedSteps has to be asked.
-- The 2,000 and the states stand here as they are, and each of the 2,000 looks
-- its request up by itself (offset 0 keeps that subquery one): a connection
-- keeps one plan for any parameters, and without these that plan read all steps
-- of all requests, for minutes.
with newest as materialized (
  select n.id, n.request_id, n.state, coalesce(n.finished_at, n.updated_at) as ended_at
  from release_step_run n
  where n.state in ('SUCCEEDED', 'FAILED', 'SKIPPED', 'SUPERSEDED', 'OWED')
  order by coalesce(n.finished_at, n.updated_at) desc, n.id desc
  limit 2000
), page as materialized (
  select n.id
  from newest n
  cross join lateral (select q.project_id, q.project_slug, q.repo_id, q.repo_name, q.qualified_id
                      from release_request q where q.id = n.request_id offset 0) r
  where (@every_project::bool or r.project_id = any(@projects::text[]) or r.project_slug = any(@projects::text[]))
    and n.state = any(@states::text[])
    and (sqlc.narg(repository)::text is null or r.repo_id = sqlc.narg(repository)::text or r.repo_name = sqlc.narg(repository)::text)
    and (sqlc.narg(request)::text is null or n.request_id = sqlc.narg(request)::text or lower(r.qualified_id) = lower(sqlc.narg(request)::text))
  order by n.ended_at desc, n.id desc
  limit @max_rows::int
)
select sqlc.embed(s), r.qualified_id, r.state as request_state, r.project_id, r.project_slug, r.repo_id,
       coalesce(r.repo_name, '')::text as repo_name, w.kind as worktree_kind, w.name as worktree_name,
       coalesce((select j.place from release_job j where j.id = s.job_id), '')::text as job_place
from page
join release_step_run s on s.id = page.id
join release_request r on r.id = s.request_id
join release_worktree w on w.id = s.worktree_id
order by coalesce(s.finished_at, s.updated_at) desc, s.id desc;

-- name: GetQueueStep :one
-- One step run of a project's requests, or of any project's when project is empty.
select sqlc.embed(s), r.qualified_id, r.state as request_state, r.project_id, r.project_slug, r.repo_id,
       coalesce(r.repo_name, '')::text as repo_name, w.kind as worktree_kind, w.name as worktree_name, j.place as job_place
from release_step_run s
join release_request r on r.id = s.request_id
join release_worktree w on w.id = s.worktree_id
left join release_job j on j.id = s.job_id
where (@project::text = '' or r.project_id = @project::text or r.project_slug = @project::text) and s.id = @id::bigint;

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

-- name: ListPreparerLiveCommands :many
-- The steps of every project that run in a target's preparer now, or asked
-- for their turn there (qits-4253). A QUEUED step waits for the step before
-- it, not for the preparer. One that waits may name no target yet: it runs on
-- the one that holds its request's work volume.
select s.id, s.phase, s.step, s.state, s.detail, s.created_at, s.granted_at, s.started_at, s.memory_mb,
       coalesce(s.target_id, v.target_id) as target_id, r.qualified_id, r.project_slug, coalesce(r.repo_name, '')::text as repo_name
from release_step_run s
join release_job j on j.id = s.job_id
join release_request r on r.id = s.request_id
left join release_volume v on v.request_id = s.request_id
where s.state in ('STARTING', 'LEASED', 'RUNNING', 'ENDING')
  and j.place = 'PREPARER'
order by s.id
limit 5000;

-- name: ListPreparerLastCommands :many
-- The last finished command of each target's preparer (qits-4253), among the
-- newest @newest step runs: no index serves a target and its end, and an
-- older one says little about a preparer. A step that never started (skipped,
-- kept, cancelled while it waited) was no command.
select distinct on (s.target_id) s.id, s.phase, s.step, s.state, s.detail, s.started_at, s.finished_at, s.memory_mb,
       s.target_id, r.qualified_id, r.project_slug, coalesce(r.repo_name, '')::text as repo_name
from (select n.id, n.request_id, n.job_id, n.phase, n.step, n.state, n.detail, n.started_at, n.finished_at, n.memory_mb, n.target_id
      from release_step_run n
      order by n.id desc
      limit @newest::int) s
join release_job j on j.id = s.job_id
join release_request r on r.id = s.request_id
where j.place = 'PREPARER' and s.target_id is not null and s.started_at is not null and s.finished_at is not null
  and s.state not in ('QUEUED', 'STARTING', 'LEASED', 'RUNNING', 'ENDING')
order by s.target_id, s.finished_at desc, s.id desc;

-- name: CountWaitingRequests :many
-- The release requests that only wait for a node (qits-5764), by the node: those
-- that have a place there, or are on their way to one, and none of whose steps
-- runs while one asks for memory or its turn. Those of no node wait for any.
select coalesce(v.target_id, v.move_to, '')::text as target_id, count(*)::int as waiting
from release_volume v
where v.state = 'COMMISSIONING'
   or (v.state = 'HELD'
       and exists (select 1 from release_step_run s where s.request_id = v.request_id
                   and s.state in ('STARTING', 'LEASED') and s.granted_at is null and s.started_at is null)
       and not exists (select 1 from release_step_run s where s.request_id = v.request_id
                       and (s.state in ('RUNNING', 'ENDING')
                            or s.state in ('STARTING', 'LEASED') and (s.granted_at is not null or s.started_at is not null))))
group by 1;

-- name: ListNewestRequestMemory :many
-- The most memory that each of the newest @count ended release requests asked for
-- at once in its container (qits-5764), among the newest @newest step runs, as no
-- index serves the platform's newest requests. An image built in the container is
-- no step run: a request with one counts with at least @image_mb. One that never
-- asked for more than @idle_mb says nothing.
select greatest(max(coalesce(s.memory_mb, 0)),
                case when exists (select 1 from release_image_build b where b.request_id = s.request_id) then @image_mb::int else 0 end)::int as mb
from (select n.id, n.request_id, n.job_id, n.memory_mb
      from release_step_run n
      order by n.id desc
      limit @newest::int) s
join release_request r on r.id = s.request_id and r.state = any(@ended::text[])
join release_job j on j.id = s.job_id and j.place = 'CONTAINER'
group by s.request_id
having max(coalesce(s.memory_mb, 0)) > @idle_mb::int
order by max(s.id) desc
limit @count::int;

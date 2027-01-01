-- name: InsertStepMemory :exec
-- One measured command of a step (qits-3958); raise marks the run again at
-- its declared figure after it ran out of memory (qits-4034); probe marks a
-- run at a probe figure (qits-4007). A step run that ran out of memory under a
-- limit is recorded once, also when a pass that was cut off comes to it again
-- (qits-5462).
insert into release_step_memory (repo_id, phase, step, owner, peak_mb, limit_mb, oom_killed, step_run_id, raise, probe)
select @repo_id::varchar, @phase::varchar, @step::varchar, @owner::varchar, @peak_mb::integer, @limit_mb::integer,
       @oom_killed::boolean, sqlc.narg(step_run_id)::bigint, @raise::boolean, @probe::boolean
where not (@oom_killed::boolean and exists (
  select 1 from release_step_memory m
  where m.repo_id = @repo_id::varchar and m.phase = @phase::varchar and m.step = @step::varchar and m.owner = @owner::varchar
    and m.step_run_id = sqlc.narg(step_run_id)::bigint and m.limit_mb = @limit_mb::integer and m.oom_killed));

-- name: ListStepMemory :many
-- A step's newest measured commands, newest first.
select peak_mb, limit_mb, oom_killed, raise, probe from release_step_memory
where repo_id = $1 and phase = $2 and step = $3 and owner = $4
order by id desc
limit $5;

-- name: SetStepMemorySizing :exec
-- What the step declares, and how often it ran again at that after an OOM kill.
update release_step_run set memory_declared_mb = $2, memory_retries = $3 where id = $1;

-- name: SetStepMemoryProbe :exec
-- Whether the step asks a probe figure, below what it learned (qits-4007).
update release_step_run set memory_probe = $2 where id = $1;

-- name: SetStepBorrowRetries :exec
-- How often the step ran again because its container lacked what its store borrows (qits-4030).
update release_step_run set borrow_retries = $2 where id = $1;

-- name: StepBorrowRetries :one
-- What the step's runs of the worktree ran again for that, every move counted (qits-4030).
select coalesce(sum(borrow_retries), 0)::integer from release_step_run
where worktree_id = $1 and phase = $2 and step = $3 and owner = $4;

-- name: SetStepBroken :execrows
-- The attempt was found broken by an out-of-memory kill while it runs
-- (qits-5462). An attempt that ended meanwhile is left alone.
update release_step_run set memory_broken_at = @at::timestamptz
where id = @id and attempt = @attempt::int and state = 'RUNNING';

-- name: ListRepoBuildSteps :many
-- Active build-phase container steps of each repository's newest @requests
-- requests that succeeded a build container step (qits-6127). Filtering to the
-- newest requests drops steps removed or renamed from the repository's plan.
with repos as (
  select distinct repo_id from release_request where not legacy
), recent as (
  select r.repo_id, req.id as request_id
  from repos r
  cross join lateral (
    select rr.id
    from release_request rr
    where rr.repo_id = r.repo_id and not rr.legacy
      and exists (
        select 1 from release_step_run s
        join release_job j on j.id = s.job_id and j.place = 'CONTAINER'
        where s.request_id = rr.id
          and s.phase = 'build'
          and s.state = 'SUCCEEDED'
          and coalesce(s.memory_mb, 0) > @idle_mb::int
      )
    order by rr.created_at desc
    limit @requests::int
  ) req
)
select distinct on (recent.repo_id, s.step, s.owner)
       recent.repo_id,
       s.step,
       s.owner,
       coalesce(s.memory_declared_mb, s.memory_mb, 0)::int as declared_mb,
       coalesce(s.memory_mb, 0)::int as memory_mb
from recent
join release_step_run s on s.request_id = recent.request_id
join release_job j on j.id = s.job_id and j.place = 'CONTAINER'
where s.phase = 'build'
  and s.state = 'SUCCEEDED'
  and coalesce(s.memory_mb, 0) > @idle_mb::int
order by recent.repo_id, s.step, s.owner, s.id desc;

-- name: ListBuildStepMemoryBatch :many
-- The newest @per_step measured memory runs (newest first) for each active
-- build step, via ix_release_step_memory_step (qits-6127).
select k.repo_id::text as repo_id, k.step::text as step, k.owner::text as owner,
       m.peak_mb, m.limit_mb, m.oom_killed, m.raise, m.probe
from (
  select r.repo_id, s.step, o.owner
  from unnest(@repo_ids::text[]) with ordinality as r(repo_id, ord)
  join unnest(@steps::text[]) with ordinality as s(step, ord) on s.ord = r.ord
  join unnest(@owners::text[]) with ordinality as o(owner, ord) on o.ord = r.ord
) k
cross join lateral (
  select m.peak_mb, m.limit_mb, m.oom_killed, m.raise, m.probe, m.id
  from release_step_memory m
  where m.repo_id = k.repo_id
    and m.phase = 'build'
    and m.step = k.step
    and m.owner = k.owner
  order by m.id desc
  limit @per_step::int
) m
order by k.repo_id, k.step, k.owner, m.id desc;

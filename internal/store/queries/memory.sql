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

-- name: SetStepHeapRetries :exec
-- How often the step ran again because node reached its own heap limit (qits-5647).
update release_step_run set heap_retries = $2 where id = $1;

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

-- name: InsertStepMemory :exec
-- One measured command of a step (qits-3958); raise marks the run again at
-- its declared figure after it ran out of memory (qits-4034); probe marks a
-- run at a probe figure (qits-4007).
insert into release_step_memory (repo_id, phase, step, owner, peak_mb, limit_mb, oom_killed, step_run_id, raise, probe)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10);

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

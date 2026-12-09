-- name: EnsureVolumes :many
-- Owes a volume to every request in the given states that has none yet.
insert into release_volume (request_id, work_key, state, due_at, created_at, updated_at)
select r.id, 'rel-' || lower(r.qualified_id), 'COMMISSIONING', clock_timestamp(), clock_timestamp(), clock_timestamp()
from release_request r
where r.state = any(@states::text[])
  and not exists (select 1 from release_volume v where v.request_id = r.id)
on conflict do nothing
returning *;

-- name: GetVolume :one
select * from release_volume where request_id = $1;

-- name: ListDueVolumes :many
-- The volumes whose hold or release is owed and due.
select * from release_volume
where state in ('COMMISSIONING', 'RELEASING') and due_at <= @now::timestamptz
order by due_at
limit 100;

-- name: ListVolumesOfEndedRequests :many
-- The volumes still owed or held for a request that is no longer open.
select v.* from release_volume v
join release_request r on r.id = v.request_id
where v.state in ('COMMISSIONING', 'HELD') and not (r.state = any(@open_states::text[]))
order by v.request_id
limit 100;

-- name: UpdateVolume :exec
update release_volume
set state = $2, target_id = $3, volume_name = $4, attempts = $5, detail = $6, due_at = $7, updated_at = $8
where request_id = $1;

-- name: ListVolumesToSync :many
-- The held volumes of folding requests whose fold moved since the worktrees
-- were lined up, with their request.
select sqlc.embed(r), sqlc.embed(v) from release_volume v
join release_request r on r.id = v.request_id
where v.state = 'HELD' and r.state = any(@states::text[])
  and r.merged_sha is not null and r.merged_sha is distinct from v.synced_sha
order by v.updated_at
limit 100;

-- name: SetSyncedSha :exec
update release_volume set synced_sha = $2 where request_id = $1;

-- name: InsertWorktree :one
insert into release_worktree (request_id, kind, name, path, branch, state, updated_at)
values ($1, $2, $3, $4, $5, 'WAITING', $6)
returning *;

-- name: GetWorktree :one
select * from release_worktree where id = $1;

-- name: GetWorktreeByName :one
select * from release_worktree where request_id = $1 and kind = $2 and name = $3;

-- name: ListWorktrees :many
select * from release_worktree where request_id = $1 order by kind, name;

-- name: MoveWorktree :one
-- A new commit for the worktree: the next generation, its steps unplanned.
update release_worktree
set wanted_sha = $2, generation = generation + 1, state = 'WAITING', detail = null, updated_at = $3
where id = $1
returning *;

-- name: SetWorktreeState :exec
update release_worktree set state = $2, detail = $3, updated_at = $4 where id = $1;

-- name: SetWorktreeSha :exec
update release_worktree set sha = $2 where id = $1;

-- name: SetWorktreePlanned :exec
update release_worktree set planned = $2 where id = $1;

-- name: ListUnplannedWorktrees :many
-- Worktrees whose newest move has no steps yet, on a held volume.
select w.* from release_worktree w
join release_volume v on v.request_id = w.request_id
where v.state = 'HELD' and w.generation > w.planned and w.state <> 'LEFT' and w.wanted_sha is not null
order by w.id
limit 100;

-- name: InsertStepRun :one
insert into release_step_run (request_id, worktree_id, generation, position, phase, step, owner, sha, digest, state,
                              detail, created_at, updated_at, source_digest)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $12, sqlc.narg(source_digest))
returning *;

-- name: GetStepRun :one
select * from release_step_run where id = $1;

-- name: UpdateStepRun :exec
update release_step_run
set state = $2, owner_ref = $3, lease_id = $4, attempt = $5, exit_code = $6, oom_killed = $7, detail = $8,
    started_at = $9, finished_at = $10, updated_at = $11, granted_at = $12, start_timeouts = $13,
    timeout_seconds = $14, token_expires_at = $15, token_renewals = $16, exited_at = $17
where id = $1;

-- name: ListLiveSteps :many
-- Every step not done yet, each worktree's in the order they run.
select * from release_step_run
where state in ('QUEUED', 'STARTING', 'LEASED', 'RUNNING', 'ENDING')
order by worktree_id, generation, position, id
limit 1000;

-- name: ListLiveStepsOfWorktree :many
select * from release_step_run
where worktree_id = $1 and state in ('QUEUED', 'STARTING', 'LEASED', 'RUNNING', 'ENDING')
order by generation, position, id;

-- name: ListLiveStepsOfRequest :many
select * from release_step_run
where request_id = $1 and state in ('QUEUED', 'STARTING', 'LEASED', 'RUNNING', 'ENDING')
order by id;

-- name: SkipQueued :many
-- Skips the queued steps of one move of a worktree, after one failed.
update release_step_run set state = 'SKIPPED', detail = @detail::text, updated_at = @at::timestamptz
where worktree_id = $1 and generation = $2 and state = 'QUEUED'
returning *;

-- name: LastGoodStep :one
-- The newest run of a step in a worktree that succeeded, doing what it does now.
select * from release_step_run
where worktree_id = $1 and phase = $2 and step = $3 and digest = $4 and state = 'SUCCEEDED'
order by id desc
limit 1;

-- name: ListStepRuns :many
-- A request's step runs, newest first.
select * from release_step_run where request_id = $1 order by id desc limit 1000;

-- name: SetStepMemory :exec
-- The release memory, in MB, the step's lease asks for.
update release_step_run set memory_mb = $2 where id = $1;

-- name: SetStepTarget :exec
-- The target qits-system placed the step's lease on.
update release_step_run set target_id = $2 where id = $1;

-- name: SetStepCredential :exec
-- The commissioned token a step's lease runs with; null when it is gone.
update release_step_run set credential_id = $2 where id = $1;

-- name: ListCredentialsToRevoke :many
-- The tokens of steps that hold no lease any more: ended, or queued to run
-- again after a lost lease.
select id, credential_id::text as credential_id from release_step_run
where credential_id is not null
  and state in ('QUEUED', 'SUCCEEDED', 'FAILED', 'SKIPPED', 'SUPERSEDED', 'OWED')
order by id
limit 100;

-- name: ListLiveCredentials :many
-- The tokens steps hold now.
select credential_id::text as credential_id from release_step_run where credential_id is not null;

-- name: ListAutomationStepRuns :many
-- The automation phase's step runs of a request at one fold, oldest first.
select id, step from release_step_run
where request_id = $1 and sha = $2 and phase = 'automation'
order by id
limit 1000;

-- name: SetWorktreeReplanned :exec
-- The move is a replan: its plan keeps the succeeded steps of generation from.
update release_worktree set replanned_from = $2 where id = $1;

-- name: ListStalePlanFailures :many
-- The newest moves that failed because a step was no longer in the plan of
-- its commit: planned by an older version of this service.
select r.* from release_step_run r
join release_worktree w on w.id = r.worktree_id and w.generation = r.generation
join release_volume v on v.request_id = w.request_id
where w.state = 'FAILED' and v.state = 'HELD' and r.state = 'FAILED' and r.failure = 'PLAN'
  and r.detail like 'the plan at % has no step % doing what it did when it was planned'
order by r.id
limit 50;

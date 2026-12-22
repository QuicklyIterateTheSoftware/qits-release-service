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
-- The volumes still owed or held for a request that is no longer open, or
-- that is REJECTED with nothing of it to run (qits-3998): no live step, and
-- every worktree done. A push, a rerun or an approval owes it a volume
-- again (ReviveVolumes).
select v.* from release_volume v
join release_request r on r.id = v.request_id
where v.state in ('COMMISSIONING', 'HELD')
  and (not (r.state = any(@open_states::text[]))
    or (r.state = 'REJECTED'
       and not exists (select 1 from release_step_run s
                       where s.request_id = r.id and s.state in ('QUEUED', 'STARTING', 'LEASED', 'RUNNING', 'ENDING'))
       and not exists (select 1 from release_worktree w
                       where w.request_id = r.id and w.wanted_sha is not null and w.state not in ('READY', 'FAILED', 'LEFT', 'LENT'))))
order by v.request_id
limit 100;

-- name: ReviveVolumes :many
-- Owes a volume again to a request in one of the given states whose volume
-- was let go while it was REJECTED with nothing to run (qits-3998), once
-- it has work again: it is held anew, as a new volume.
update release_volume v
set state = 'COMMISSIONING', target_id = null, volume_name = null, synced_sha = null, held_at = null,
    move_to = null, move_asked_at = null, move_force = false, attempts = 0, detail = null,
    due_at = clock_timestamp(), updated_at = clock_timestamp()
from release_request r
where r.id = v.request_id and v.state = 'RELEASED' and r.state = any(@states::text[])
  and not (r.state = 'REJECTED'
       and not exists (select 1 from release_step_run s
                       where s.request_id = r.id and s.state in ('QUEUED', 'STARTING', 'LEASED', 'RUNNING', 'ENDING'))
       and not exists (select 1 from release_worktree w
                       where w.request_id = r.id and w.wanted_sha is not null and w.state not in ('READY', 'FAILED', 'LEFT', 'LENT')))
returning v.*;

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

-- name: LendFoldWorktree :one
-- Lends a request's fold worktree to its release (qits-4251), when it is done
-- at the release's fold. No row: it is at another fold, or its steps are not
-- done.
update release_worktree set state = 'LENT', detail = $3, updated_at = $4
where request_id = $1 and kind = 'FOLD' and wanted_sha = $2 and planned = generation and state in ('READY', 'LENT')
returning *;

-- name: TakeFoldWorktree :one
-- Lends a request's fold worktree to its tagged release whatever its state
-- (qits-4251), unless a step of it runs: no fold comes after the tag, so
-- nothing else would finish it. No row: a step of it runs.
update release_worktree w set state = 'LENT', detail = $2, updated_at = $3
where w.request_id = $1 and w.kind = 'FOLD'
  and not exists (select 1 from release_step_run s
                  where s.worktree_id = w.id and s.state in ('STARTING', 'LEASED', 'RUNNING', 'ENDING'))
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
where v.state = 'HELD' and w.generation > w.planned and w.state not in ('LEFT', 'LENT') and w.wanted_sha is not null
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
    timeout_seconds = $14, token_expires_at = $15, token_renewals = $16, exited_at = $17,
    wait_on = sqlc.narg(wait_on), volume_refused_at = sqlc.narg(volume_refused_at)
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
-- The newest run of a step in a worktree that succeeded, doing what it does now,
-- and, when since is set, finished since then (the volume it filled was held).
select * from release_step_run
where worktree_id = $1 and phase = $2 and step = $3 and digest = $4 and state = 'SUCCEEDED'
  and (sqlc.narg(since)::timestamptz is null or coalesce(finished_at, updated_at) >= sqlc.narg(since)::timestamptz)
order by id desc
limit 1;

-- name: LastGoodStepAtSha :one
-- The newest run of a step in a worktree that succeeded at this commit, in any
-- move: a step whose output outlives the volume (a publish) is not run twice.
select * from release_step_run
where worktree_id = $1 and phase = $2 and step = $3 and owner = $4 and sha = $5 and state = 'SUCCEEDED'
order by id desc
limit 1;

-- name: ListUnheldVolumes :many
-- The volumes owed a hold (qits-4219): each a request that waits for a
-- node, whose steps ask for release memory once it is placed there.
select * from release_volume where state = 'COMMISSIONING' order by request_id limit 500;

-- name: ListHeldVolumes :many
-- The volumes qits-system holds now.
select * from release_volume where state = 'HELD' order by request_id;

-- name: SetVolumeHeldAt :exec
update release_volume set held_at = $2 where request_id = $1;

-- name: LastGoodStepOfRequestAtSha :one
-- Any worktree of the request that already succeeded on this exact step, digest and commit.
select * from release_step_run
where request_id = $1 and phase = $2 and step = $3 and digest = $4 and sha = $5 and state = 'SUCCEEDED'
order by id desc
limit 1;

-- name: LastGoodCliStepOfRequest :one
-- Any worktree of the request that already fetched the exact same CLI version onto the volume:
-- a step of a pipeline whose CLI version is that of the pipeline of the move @worktree_id/@generation.
select r.* from release_step_run r
join release_job j on j.id = r.job_id
join release_pipeline p on p.id = j.pipeline_id
where r.request_id = $1 and r.phase = $2 and r.step = $3 and r.digest = $4 and r.state = 'SUCCEEDED'
  and (sqlc.narg(since)::timestamptz is null or coalesce(r.finished_at, r.updated_at) >= sqlc.narg(since)::timestamptz)
  and p.cli_version is not distinct from (
      select p2.cli_version from release_job j2
      join release_pipeline p2 on p2.id = j2.pipeline_id
      where j2.worktree_id = @worktree_id and j2.generation = @generation
      limit 1
  )
order by r.id desc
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

-- name: SetWorktreeAsked :exec
-- The move is one a run was asked for (qits-3982); later moves at its commit
-- carry that run on.
update release_worktree set asked_generation = $2 where id = $1;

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

-- name: EnsurePipeline :one
-- The pipeline of a request's fold (qits-4251): every move of a worktree of
-- that fold adds its jobs to it. Asking again answers it, locked until the
-- transaction ends, so the moves of one fold append their jobs one at a time.
-- The first CLI version asked for stays: every job of the fold, a rerun too,
-- uses the same CLI.
insert into release_pipeline (request_id, fold_sha, created_at, cli_version)
values ($1, $2, $3, $4)
on conflict (request_id, fold_sha) do update set cli_version = coalesce(release_pipeline.cli_version, excluded.cli_version)
returning id, request_id, fold_sha, created_at, cli_version;

-- name: GetPipeline :one
select id, request_id, fold_sha, created_at, cli_version from release_pipeline where id = $1;

-- name: LastJobPosition :one
-- The position of a pipeline's last job; 0 when it has none.
select coalesce(max(position), 0)::integer from release_job where pipeline_id = $1;

-- name: InsertJob :one
-- A job of a worktree's move, appended to its fold's pipeline.
insert into release_job (pipeline_id, position, name, place, worktree_id, generation, sha, kind, created_at)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9)
returning *;

-- name: InsertJoblessMove :exec
-- A worktree's move that planned no step, so no job names it (qits-4251).
insert into release_jobless_move (pipeline_id, worktree_id, generation, sha, created_at)
values ($1, $2, $3, $4, $5);

-- name: ListJoblessMovesOfRequest :many
select m.* from release_jobless_move m join release_pipeline p on p.id = m.pipeline_id
where p.request_id = $1 order by m.pipeline_id desc, m.id limit 2000;

-- name: SetStepJob :exec
update release_step_run set job_id = $2 where id = $1;

-- name: ListPipelines :many
-- A request's pipelines, one per fold, newest first.
select id, request_id, fold_sha, created_at, cli_version from release_pipeline where request_id = $1 order by id desc limit 200;

-- name: ListJobsOfRequest :many
select j.* from release_job j join release_pipeline p on p.id = j.pipeline_id
where p.request_id = $1 order by j.pipeline_id desc, j.position limit 2000;

-- name: ListJobPlaces :many
-- Where the jobs named run (qits-4252): a job keeps the place it was planned in.
select id, place from release_job where id = any(@ids::bigint[]);

-- name: GetJobPipeline :one
-- The pipeline a job belongs to.
select pipeline_id from release_job where id = $1;

-- name: LiveContainer :one
-- The request's live container.
select * from release_container where request_id = $1 and state = 'LIVE';

-- name: CountContainers :one
select count(*) from release_container where request_id = $1;

-- name: InsertContainer :one
insert into release_container (request_id, owner_ref, image, fold_generation, state, created_at, updated_at)
values ($1, $2, $3, $4, 'LIVE', $5, $5)
returning *;

-- name: SetContainerID :exec
update release_container set container_id = $2, updated_at = $3 where id = $1;

-- name: SetContainerIdle :exec
update release_container set idle_since = sqlc.narg(idle_since), updated_at = $2 where id = $1;

-- name: EndContainer :exec
update release_container set state = 'ENDED', detail = $2, updated_at = $3 where id = $1 and state = 'LIVE';

-- name: ListLiveContainers :many
select * from release_container where state = 'LIVE' order by id limit 500;

-- name: GetContainerByRef :one
select * from release_container where owner_ref = $1;

-- name: ListContainersOfRequest :many
select * from release_container where request_id = $1 order by id desc limit 100;

-- name: GetVolumeByWorkKey :one
select * from release_volume where work_key = $1;

-- name: GetFoldWorktree :one
select * from release_worktree where request_id = $1 and kind = 'FOLD';

-- name: EndContainerByID :exec
update release_container set state = 'ENDED', detail = $2, updated_at = $3 where container_id = $1 and state = 'LIVE';

-- name: GetJob :one
select * from release_job where id = $1;

-- name: AskVolumeMove :exec
-- A move asked on command (qits-3964): to move_to, or where qits-system has room;
-- move_force takes move_to past its bound (qits-4022).
update release_volume set move_asked_at = $2, move_to = $3, move_force = $4 where request_id = $1;

-- name: SetVolumeMoved :exec
-- The request moves now (qits-3964): its next hold names move_to, by force
-- when move_force (qits-4022).
update release_volume set moved_at = $2, move_to = $3, move_force = $4, move_asked_at = null where request_id = $1;

-- name: ClearVolumeMoveTo :exec
update release_volume set move_to = null, move_force = false where request_id = $1;

-- name: ListMovingVolumes :many
-- The volumes on their way to a node they name (qits-4022): asked to move
-- on command, or moved and not held there yet. Each takes a place there
-- before qits-system counts it.
select * from release_volume where state in ('COMMISSIONING', 'HELD') and move_to is not null order by request_id;

-- name: ListPlaceWaiters :many
-- The requests that wait for a place on a node while they keep their volume
-- (qits-4373), the one that opened first first: their newest container was
-- refused since the volume was held, because its node was full (full_detail,
-- what it ended with), and a step or an image build is left to run.
select v.* from release_volume v
join release_container c on c.request_id = v.request_id
where v.state = 'HELD' and v.target_id is not null and v.move_asked_at is null
  and c.state = 'ENDED' and c.detail = @full_detail::text and (v.held_at is null or c.created_at > v.held_at)
  and not exists (select 1 from release_container l where l.request_id = c.request_id and l.id > c.id)
  and (exists (select 1 from release_step_run s where s.request_id = v.request_id
         and s.state in ('QUEUED', 'STARTING', 'LEASED', 'RUNNING', 'ENDING'))
    or exists (select 1 from release_image_build b where b.request_id = v.request_id and b.state = 'BUILDING'))
order by v.created_at, v.request_id;

-- name: GetPipelineOfFold :one
-- The pipeline of a request's fold.
select id, request_id, fold_sha, created_at, cli_version from release_pipeline where request_id = $1 and fold_sha = $2;

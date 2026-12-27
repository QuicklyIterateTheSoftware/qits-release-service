-- The step daemon's tokens and steps (qits-5338).

-- name: GetDaemonToken :one
select * from release_daemon_token where owner_ref = $1;

-- name: GetDaemonTokenBySubject :one
select * from release_daemon_token where subject = $1;

-- name: ListDaemonTokensOfLease :many
select * from release_daemon_token where lease_id = $1 order by owner_ref;

-- name: ListDaemonTokens :many
select * from release_daemon_token order by owner_ref;

-- name: InsertDaemonToken :one
-- A token of an owner ref. One already there is kept: nothing is answered,
-- and the caller reads the one that stands.
insert into release_daemon_token (owner_ref, token_id, subject, token)
values ($1, $2, $3, $4)
on conflict (owner_ref) do nothing
returning *;

-- name: SetDaemonTokenLease :exec
update release_daemon_token set lease_id = $2 where owner_ref = $1 and lease_id is distinct from $2;

-- name: DeleteDaemonToken :exec
delete from release_daemon_token where owner_ref = $1;

-- name: GetDaemonStep :one
select * from release_daemon_step where lease_id = $1 and key = $2;

-- name: ListDaemonSteps :many
select * from release_daemon_step where lease_id = $1 order by key;

-- name: ListDaemonStepLeases :many
select distinct lease_id from release_daemon_step order by lease_id;

-- name: OfferDaemonStep :one
-- A step offered to a lease's daemon. One already there is kept: nothing is
-- answered.
insert into release_daemon_step (lease_id, key, state)
values ($1, $2, 'OFFERED')
on conflict (lease_id, key) do nothing
returning *;

-- name: StartDaemonStep :one
-- The daemon started the step: an offered step runs. A running one keeps
-- its start; an ended one stays ended. A step the daemon names and no row
-- holds is written as it says.
insert into release_daemon_step (lease_id, key, state, started_at)
values ($1, $2, 'RUNNING', $3)
on conflict (lease_id, key) do update
set state = case when release_daemon_step.state = 'OFFERED' then 'RUNNING' else release_daemon_step.state end,
    started_at = coalesce(release_daemon_step.started_at, excluded.started_at)
returning *;

-- name: EndDaemonStep :one
-- The step ended. An ended step keeps its first end: the frames are
-- sticky and arrive again.
insert into release_daemon_step (lease_id, key, state, exit_code, oom_killed, detail, started_at, ended_at)
values ($1, $2, $3, $4, $5, $6, $7, $8)
on conflict (lease_id, key) do update
set state = excluded.state, exit_code = excluded.exit_code, oom_killed = excluded.oom_killed,
    detail = excluded.detail, started_at = coalesce(release_daemon_step.started_at, excluded.started_at),
    ended_at = excluded.ended_at
where release_daemon_step.state in ('OFFERED', 'RUNNING')
returning *;

-- name: DeleteOfferedDaemonStep :exec
-- A step the daemon refused, or one whose offer this process lost: it is
-- offered again from the start, under the same key. One that asked for the
-- shared builder keeps its row, OFFERED: its build is still to be ended.
delete from release_daemon_step where lease_id = $1 and key = $2 and state = 'OFFERED' and build_seq = 0;

-- name: CancelDaemonStep :one
update release_daemon_step set cancel_requested_at = coalesce(cancel_requested_at, $3)
where lease_id = $1 and key = $2
returning *;

-- name: DeleteDaemonSteps :exec
-- The rows of a container that ended, but for those whose build could not be
-- ended yet, in fewer than max_tries tries.
delete from release_daemon_step
where lease_id = @lease_id
  and (build_begun_at is null or build_ended_at is not null or build_end_tries >= @max_tries::int);

-- name: BeginDaemonBuild :one
-- The step is about to ask for the shared builder: its first ask, the same one
-- again, or a new one after the last ended. Nothing is answered for a step
-- that is no longer only offered, was cancelled, or whose build is being ended.
-- build_offered stays true, its default: the version before, which may run beside
-- this one or after a rollback, runs a step without it as an exec (V0071).
insert into release_daemon_step (lease_id, key, state, build_seq, build_begun_at)
values (@lease_id, @key, 'OFFERED', 1, @begun_at::timestamptz)
on conflict (lease_id, key) do update
set build_seq = release_daemon_step.build_seq
        + case when release_daemon_step.build_seq = 0 or release_daemon_step.build_ended_at is not null then 1 else 0 end,
    build_begun_at = excluded.build_begun_at, build_ended_at = null, build_end_tries = 0, build_end_after = null
where release_daemon_step.state = 'OFFERED' and release_daemon_step.cancel_requested_at is null
  and (release_daemon_step.build_ended_at is not null or release_daemon_step.build_end_tries = 0)
returning *;

-- name: AnswerDaemonBuild :one
-- The ask was answered, and the step is about to be offered to the daemon. An
-- end tried while the ask was under way may have come before it, so it is owed
-- again. build_offered is set for a row that the version before began: nothing
-- here reads the column, which goes in a later release (qits-5338).
update release_daemon_step set build_offered = true, build_ended_at = null, build_end_tries = 0, build_end_after = null
where lease_id = @lease_id and key = @key and build_seq = @build_seq
returning *;

-- name: ListOwedDaemonBuilds :many
-- The builds whose end is owed and due: their step ended or was cancelled, or
-- it is offered and was not asked for again since stale_at.
select * from release_daemon_step
where build_begun_at is not null and build_ended_at is null
  and (build_end_after is null or build_end_after <= @now::timestamptz)
  and (state not in ('OFFERED', 'RUNNING') or build_end_tries > 0
    or state = 'OFFERED' and (cancel_requested_at is not null or build_begun_at < @stale_at::timestamptz))
order by lease_id, key;

-- name: ClaimDaemonBuildEnd :one
-- One process tries the end, and the next try is not before retry_at. Nothing
-- is answered when the step moved on since it was listed.
update release_daemon_step set build_end_tries = build_end_tries + 1, build_end_after = @retry_at::timestamptz
where lease_id = @lease_id and key = @key and state = @state and build_seq = @build_seq
  and build_begun_at = @begun_at::timestamptz and build_ended_at is null and build_end_tries = @build_end_tries
returning *;

-- name: EndDaemonBuild :exec
-- The end that was claimed as try build_end_tries is said.
update release_daemon_step set build_ended_at = @ended_at::timestamptz
where lease_id = @lease_id and key = @key and build_seq = @build_seq and build_ended_at is null
  and build_end_tries = @build_end_tries;

-- name: LoseDaemonBuildSteps :exec
-- The container ended: its steps with a build that is not ended are over.
update release_daemon_step set state = 'LOST', detail = @detail::text, ended_at = @ended_at::timestamptz
where lease_id = @lease_id and state in ('OFFERED', 'RUNNING') and build_begun_at is not null and build_ended_at is null;

-- name: GetPreparerSpec :one
select * from release_preparer_spec where id = 1;

-- name: WritePreparerSpec :one
-- The spec that is about to be put (qits-5451); held is the hash qits-system
-- holds now. The row stays as it is when it says that spec already: accepted
-- and still held, or not accepted yet.
insert into release_preparer_spec as r (id, mark, put_at)
values (1, @mark, @put_at)
on conflict (id) do update
set mark = excluded.mark,
    spec_hash = case when r.mark = excluded.mark and r.spec_hash = @held::text then r.spec_hash end,
    put_at = case when r.mark = excluded.mark and (r.spec_hash is null or r.spec_hash = @held::text)
        then r.put_at else excluded.put_at end,
    prior_hash = case when r.spec_hash is null then r.prior_hash
        when r.mark <> excluded.mark and r.spec_hash = @held::text then r.spec_hash end,
    prior_put_at = case when r.spec_hash is null then r.prior_put_at
        when r.mark <> excluded.mark and r.spec_hash = @held::text then r.put_at end
returning *;

-- name: AcceptPreparerSpec :exec
-- qits-system took the spec of mark. changed_at is the time right before that
-- put, null when it held the spec already.
update release_preparer_spec
set spec_hash = @spec_hash::text,
    put_at = coalesce(sqlc.narg('changed_at')::timestamptz,
        case when prior_hash = @spec_hash::text then prior_put_at end, put_at),
    prior_hash = null, prior_put_at = null
where id = 1 and mark = @mark;

-- name: PreparerCommandJustStarted :one
-- Whether a preparer's daemon was offered a command, or started one, within
-- the last 30 seconds. A lease with a token of its own is a request's.
select exists (
    select 1 from release_daemon_step s
    where s.state in ('OFFERED', 'RUNNING') and s.created_at > clock_timestamp() - interval '30 seconds'
      and not exists (select 1 from release_daemon_token t where t.lease_id = s.lease_id)
);

-- name: ContainerGivenUp :one
-- Whether the container is being ended for its step daemon. The row stays locked
-- until the transaction ends: LockLiveContainer waits for it, and it for that.
-- Offers do not wait for one another.
select (daemon_given_up_at is not null)::boolean from release_container where container_id = $1 for share;

-- name: LockLiveContainer :one
select * from release_container where container_id = $1 and state = 'LIVE' for update;

-- name: GiveUpContainer :exec
update release_container set daemon_given_up_at = @given_up_at::timestamptz, updated_at = @given_up_at where id = @id;

-- name: SetContainerDaemonConnected :exec
update release_container set daemon_connected_at = @connected_at::timestamptz where id = @id and daemon_connected_at is null;

-- name: ListOpenDaemonSteps :many
-- The steps of a lease with no stored end: each may run, or may have been taken
-- by its daemon.
select * from release_daemon_step where lease_id = $1 and ended_at is null order by created_at, key;

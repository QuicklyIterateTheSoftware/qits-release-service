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
-- offered again from the start, under the same key.
delete from release_daemon_step where lease_id = $1 and key = $2 and state = 'OFFERED';

-- name: CancelDaemonStep :one
update release_daemon_step set cancel_requested_at = coalesce(cancel_requested_at, $3)
where lease_id = $1 and key = $2
returning *;

-- name: DeleteDaemonSteps :exec
delete from release_daemon_step where lease_id = $1;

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

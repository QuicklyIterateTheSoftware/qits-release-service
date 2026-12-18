-- What a request's release time is read from (qits-3996).

-- name: OpenQueueWait :exec
-- Starts a queue wait of the step run, unless one is open.
insert into release_queue_wait (request_id, step_run_id, started_at)
values ($1, $2, $3)
on conflict (step_run_id) where ended_at is null do nothing;

-- name: CloseQueueWait :exec
-- Ends the step run's open queue wait, if it has one.
update release_queue_wait set ended_at = greatest(started_at, @at::timestamptz)
where step_run_id = $1 and ended_at is null;

-- name: OpenVolumeQueueWait :exec
-- Starts a request-level queue wait (waiting unprovisioned for a node,
-- initially or after yielding back to the queue), unless one is open
-- (qits-4151).
insert into release_queue_wait (request_id, step_run_id, started_at)
values ($1, null, $2)
on conflict (request_id) where step_run_id is null and ended_at is null do nothing;

-- name: CloseVolumeQueueWait :exec
-- Ends the request's open volume queue wait, if it has one (qits-4151).
update release_queue_wait set ended_at = greatest(started_at, @at::timestamptz)
where request_id = $1 and step_run_id is null and ended_at is null;

-- name: InsertRerun :exec
insert into release_rerun (request_id, phase, at) values ($1, $2, $3);

-- name: LandedFoldsOf :many
-- The newest fold of each request that landed a commit.
select request_id, max(started_at)::timestamptz as at from release_request_fold
where request_id = any(@ids::text[]) and outcome = 'FOLDED'
group by request_id;

-- name: RerunsOf :many
-- The newest rerun of each request.
select request_id, max(at)::timestamptz as at from release_rerun
where request_id = any(@ids::text[])
group by request_id;

-- name: QueueWaitsOf :many
-- The queue waits of the requests, each with when its step ended: a wait
-- still open ends there at the latest. Request-level volume queue waits
-- have no step_run_id (left join, qits-4151).
select w.request_id, w.started_at, w.ended_at, s.finished_at as step_finished_at
from release_queue_wait w
left join release_step_run s on s.id = w.step_run_id
where w.request_id = any(@ids::text[])
order by w.request_id, w.started_at;

-- name: BusyStepsOf :many
-- The span each step run of the requests held a lease: from its grant (or
-- its start) until it ended; finished_at is null while it runs.
select request_id, coalesce(granted_at, started_at)::timestamptz as since, finished_at
from release_step_run
where request_id = any(@ids::text[]) and coalesce(granted_at, started_at) is not null
order by request_id, since;

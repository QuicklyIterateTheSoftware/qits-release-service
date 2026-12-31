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

-- name: TimingStepsOf :many
-- The step runs of the given requests that have started (granted or
-- started), in execution order, for per-step timing on in-progress
-- requests (qits-4160).
select id, request_id, phase, step, state, granted_at, started_at, finished_at
from release_step_run
where request_id = any(@ids::text[])
  and coalesce(granted_at, started_at) is not null
  and state not in ('SUPERSEDED', 'SKIPPED')
order by request_id, coalesce(started_at, granted_at), id;

-- name: RecentFinalizedForTiming :many
-- The newest @per_repo finalized releases of each repository, with the
-- timestamps needed to compute each one's release time for historical p95
-- aggregation (qits-4160).
select t.id, t.repo_id, t.attempt_started_at, t.merged_at,
       t.verdict_updated_at, t.approval_required
from (
  select r.id, r.repo_id, r.attempt_started_at, rel.merged_at,
         v.updated_at as verdict_updated_at,
         exists(select 1 from release_approval_requirement req
                where req.request_id = r.id and req.sha = r.merged_sha) as approval_required,
         row_number() over (partition by r.repo_id order by rel.merged_at desc, r.id desc) as rn
  from release_request r
  join release_release rel on rel.request_id = r.id and rel.fold_sha = r.merged_sha
  left join release_build_verdict v on v.request_id = r.id and v.sha = r.merged_sha
  where r.repo_id = any(@repo_ids::text[])
    and r.state = 'FINALIZED'
    and r.timing_valid
    and not r.legacy
    and rel.merged_at is not null
) t
where t.rn <= @per_repo::int;

-- name: ApprovalsOf :many
-- The newest active APPROVED decision of each request (for the fold or the whole
-- request), for computing historical release approval waits (qits-4160).
select a.request_id, max(a.decided_at)::timestamptz as at
from release_approval a
join release_request r on r.id = a.request_id
where a.request_id = any(@ids::text[])
  and a.decision = 'APPROVED'
  and a.revoked_at is null
  and (a.merged_sha = r.merged_sha or a.kind = 'REQUEST')
group by a.request_id;

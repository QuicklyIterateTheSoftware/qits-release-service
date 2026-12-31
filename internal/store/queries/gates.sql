-- name: GetVerdict :one
select * from release_build_verdict where request_id = $1 and sha = $2;

-- name: ListVerdictsOfRequest :many
-- The build verdict of every fold commit of the request (qits-3929).
select * from release_build_verdict where request_id = $1;

-- name: UpsertVerdict :one
-- Stores a fold's build verdict; created_at stays the first one's.
insert into release_build_verdict (request_id, sha, state, reason, step_run_id, detail, created_at, updated_at)
values ($1, $2, $3, $4, $5, $6, $7, $7)
on conflict (request_id, sha) do update
set state = excluded.state, reason = excluded.reason, step_run_id = excluded.step_run_id,
    detail = excluded.detail, updated_at = excluded.updated_at
returning *;

-- name: SupersedeVerdicts :many
-- Ends the open verdicts of a request's older folds.
update release_build_verdict set state = 'SUPERSEDED', detail = @detail::text, updated_at = @at::timestamptz
where request_id = $1 and sha <> @sha::text and state in ('WAITING', 'RUNNING')
returning *;

-- name: ListFoldWorktrees :many
-- The fold worktrees whose newest move is planned, with their request.
select sqlc.embed(w), sqlc.embed(r) from release_worktree w
join release_request r on r.id = w.request_id
where w.kind = 'FOLD' and w.state <> 'LEFT' and w.planned = w.generation and w.wanted_sha is not null and w.wanted_sha = r.merged_sha
  and r.state in ('FOLDED', 'REJECTED', 'READY')
order by w.id
limit 500;

-- name: ListStepsOfMove :many
-- Every step of one move of a worktree, in the order they run.
select * from release_step_run where worktree_id = $1 and generation = $2 order by position, id;

-- name: ListMovesWithPhasesEnded :many
-- The worktrees whose newest move is done and ran a step of one of phases
-- that ended since then (qits-5566). By request, as release_step_run has no
-- index on its times.
select w.* from release_request r
join release_worktree w on w.request_id = r.id
where not r.legacy and (r.state <> all(@ended::text[]) or r.updated_at >= @since) and w.state = any(@settled::text[])
  and exists (select 1 from release_step_run s where s.worktree_id = w.id and s.generation = w.generation
    and s.phase = any(@phases::text[]) and s.updated_at >= @since)
order by w.id;

-- name: SetStepFailure :exec
update release_step_run set failure = $2 where id = $1;

-- name: SetStepNonce :exec
update release_step_run set nonce = $2 where id = $1;

-- name: SetStepFailures :exec
update release_step_run set failures = $2 where id = $1;

-- name: SetStepLogTail :exec
update release_step_run set log_tail = $2 where id = $1;

-- name: GetGate :one
select * from release_gate where request_id = $1 and sha = $2 and kind = $3;

-- name: ListGates :many
select * from release_gate where request_id = $1 and sha = $2 order by kind;

-- name: UpsertGate :exec
insert into release_gate (request_id, sha, kind, state, detail, updated_at, checks)
values ($1, $2, $3, $4, $5, $6, coalesce(@checks::text[], '{}'))
on conflict (request_id, sha, kind) do update
set state = excluded.state, detail = excluded.detail, updated_at = excluded.updated_at, checks = excluded.checks;

-- name: InsertRequirement :exec
insert into release_approval_requirement (request_id, sha, requirement_id, position, reason, admits, excludes_authors, detail, items)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9)
on conflict do nothing;

-- name: ListRequirements :many
select * from release_approval_requirement where request_id = $1 and sha = $2 order by position, requirement_id;

-- name: DeleteRequirements :exec
delete from release_approval_requirement where request_id = $1 and sha = $2;

-- name: MarkRequirementsRead :exec
-- Records that a fold's requirements were read against base, again too.
insert into release_approval_reading (request_id, sha, read_at, base) values ($1, $2, $3, $4)
on conflict (request_id, sha) do update set read_at = excluded.read_at, base = excluded.base;

-- name: GetRequirementsReading :one
select * from release_approval_reading where request_id = $1 and sha = $2;

-- name: InsertApproval :exec
insert into release_approval (id, request_id, merged_sha, decision, actor, roles, note, decided_at, kind, given,
                              actor_agent_id)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11);

-- name: ListApprovals :many
-- A request's decisions, newest first.
select * from release_approval where request_id = $1 order by decided_at desc, id desc;

-- name: ListApprovalsStanding :many
-- The active (unrevoked) decisions that may count at one fold, oldest first:
-- every decision on that fold, and every REQUEST decision on any other fold of
-- the request. Whether such a carried decision still holds is the approval
-- carry policy's to say (internal/requests, qits-4032), not this query's.
select * from release_approval
where request_id = $1 and revoked_at is null and (merged_sha = $2 or kind = 'REQUEST')
order by decided_at, id;

-- name: RevokeApprovals :execrows
-- Marks the named active APPROVED decisions of a request revoked without
-- deleting them, preserving the audit trail (qits-6100).
update release_approval
set revoked_at = @revoked_at::timestamptz,
    revoked_by = @revoked_by::varchar,
    revoked_by_agent_id = @revoked_by_agent_id
where request_id = @request_id
  and id = any(@ids::text[])
  and decision = 'APPROVED'
  and revoked_at is null;

-- name: InsertNotice :one
-- Records an announcement; answers false when it was made before.
insert into release_approval_notice (request_id, sha, requirement_id, state, announced_at)
values ($1, $2, $3, $4, $5)
on conflict do nothing
returning true as fresh;

-- name: ForgetNotices :exec
-- Forgets what one fold announced of each of the requirements that was
-- announced in one of the states, so its next state is announced again.
delete from release_approval_notice n
where n.request_id = @request_id and n.sha = @sha and n.requirement_id = any(@requirement_ids::text[])
  and exists (select 1 from release_approval_notice v
              where v.request_id = n.request_id and v.sha = n.sha and v.requirement_id = n.requirement_id and v.state = any(@states::text[]));

-- name: ListNoticesLeftBehind :many
-- The requirements announced at another fold of the request and not voided.
select distinct n.sha, n.requirement_id from release_approval_notice n
where n.request_id = $1 and n.sha <> @sha::text
  and not exists (select 1 from release_approval_notice v
                  where v.request_id = n.request_id and v.sha = n.sha and v.requirement_id = n.requirement_id and v.state = 'VOID')
order by n.sha, n.requirement_id;

-- name: UpsertOverride :exec
insert into release_upstream_override (request_id, upstream_request_id, decided_by, decided_at, note, decided_by_agent_id)
values ($1, $2, $3, $4, $5, $6)
on conflict (request_id, upstream_request_id) do update
set decided_by = excluded.decided_by, decided_at = excluded.decided_at, note = excluded.note,
    decided_by_agent_id = excluded.decided_by_agent_id;

-- name: ListOverrides :many
select * from release_upstream_override where request_id = $1 order by upstream_request_id;

-- name: ListProjectRequestsInStates :many
-- The requests of a project in the given states, other repositories' too.
select * from release_request where project_id = $1 and state = any(@states::text[]) order by created_at, id;

-- name: ListRequestsToEvaluate :many
-- The requests whose gates are read again on a pass.
select * from release_request where state = any(@states::text[]) and merged_sha is not null order by updated_at, id limit 500;

-- name: SetRequestState :exec
update release_request
set state = $2, detail = $3, updated_at = $4, attempt_started_at = $5, attempt_finished_at = $6,
    retryable = case when $2::varchar <> 'FAILED' then false else retryable end,
    state_since = case when state is distinct from $2::varchar then $4 else state_since end,
    stalled_at = case when state is distinct from $2::varchar then null else stalled_at end
where id = $1;

-- name: ListNoticesAt :many
-- The requirements announced on one fold.
select distinct requirement_id from release_approval_notice
where request_id = $1 and sha = $2 and requirement_id <> ''
order by requirement_id;

-- name: ListEarlierStepRuns :many
-- The other runs of one step of a worktree, every generation, oldest
-- first: what a release's earlier attempts of that step left on record.
select * from release_step_run
where worktree_id = @worktree_id and phase = @phase and step = @step and owner = @owner and id <> @id
order by id
limit 200;

-- name: SetStepLog :exec
insert into release_step_log (step_run_id, text, cut, stored_at, attempt) values ($1, $2, $3, $4, $5)
on conflict (step_run_id) do update set text = excluded.text, cut = excluded.cut, stored_at = excluded.stored_at,
    attempt = excluded.attempt;

-- name: GetStepLog :one
select text, cut, attempt from release_step_log where step_run_id = $1;

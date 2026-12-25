-- name: GetAutomation :one
select * from release_automation where request_id = $1 and sha = $2 and kind = $3;

-- name: ListAutomationsAt :many
-- Every kind's row at one fold of a request, by kind.
select * from release_automation where request_id = $1 and sha = $2 order by kind;

-- name: InsertAutomation :one
-- A kind's row at a fold. A row already there is kept as it is: nothing is
-- answered then.
insert into release_automation (id, request_id, sha, kind, state, detail, trigger, changes, created_at, updated_at)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9)
on conflict (request_id, sha, kind) do nothing
returning *;

-- name: RedecideAutomation :one
-- A kind's row at a fold the request came back to (qits-4045): the row of
-- the earlier visit is decided again, with no outcome.
insert into release_automation (id, request_id, sha, kind, state, detail, trigger, changes, created_at, updated_at)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9)
on conflict (request_id, sha, kind) do update
set state = excluded.state, detail = excluded.detail, trigger = excluded.trigger, changes = excluded.changes,
    attempt = release_automation.attempt + 1, generation = null, result_sha = null, paths = '{}', failure = null,
    folded_sha = null, created_at = excluded.created_at, updated_at = excluded.updated_at
returning *;

-- name: UpdateAutomation :one
update release_automation
set state = $2, detail = $3, generation = $4, result_sha = $5, paths = $6, failure = $7, changes = $8, updated_at = $9
where id = $1
returning *;

-- name: RequestAutomationAgain :one
-- Owes a kind's row a run again (regenerate): REQUESTED, with no outcome.
update release_automation
set state = 'REQUESTED', trigger = 'MANUAL', attempt = attempt + 1, detail = @detail::text, generation = null,
    result_sha = null, paths = '{}', failure = null, folded_sha = null, updated_at = @at::timestamptz
where id = @id::text
returning *;

-- name: ListLiveAutomations :many
-- The rows that are still under way, with their request, oldest first.
select sqlc.embed(a), sqlc.embed(r) from release_automation a
join release_request r on r.id = a.request_id
where a.state in ('REQUESTED', 'RUNNING', 'WAITING')
order by a.created_at
limit 500;

-- name: ListAutomationsToFold :many
-- The committed rows at a request's fold that no fold took in yet.
select * from release_automation
where request_id = $1 and sha = $2 and state = 'COMMITTED' and result_sha is not null and folded_sha is null
order by kind;

-- name: SetAutomationFolded :exec
update release_automation set folded_sha = $2, updated_at = $3 where id = $1;

-- name: AutomationOutputFoldedAt :one
-- Whether a fold took in any kind's output: a fold that took in none moved
-- by its sources alone.
select exists (select 1 from release_automation where request_id = $1 and folded_sha = $2);

-- name: ListAutomationsFoldedAt :many
-- The output rows that any of a request's folds took in, oldest first
-- (qits-4721).
select * from release_automation
where request_id = $1 and folded_sha = any(@folded_shas::text[])
order by created_at, kind;

-- name: SupersedeAutomations :many
-- Ends the rows of a request's older folds that are still under way.
update release_automation set state = 'SUPERSEDED', detail = @detail::text, updated_at = @at::timestamptz
where request_id = @request_id::text and sha <> @sha::text and state in ('REQUESTED', 'RUNNING', 'WAITING', 'COMMITTED')
  and folded_sha is null
returning *;

-- name: ResumeAutomations :many
-- Owes a run again to the rows superseded at the very commit their request
-- is on: they ended while the request had no landed fold, and it folded to
-- the same commit again (qits-5288). A fold not decided as the newest is
-- left to its decision, and one a person waived ships without them.
update release_automation a
set state = case when a.kind = any(@waiting_kinds::text[]) then 'WAITING' else 'REQUESTED' end, detail = @detail::text,
    attempt = a.attempt + 1, generation = null, result_sha = null, paths = '{}', failure = null, updated_at = @at::timestamptz
from release_request r
where r.id = a.request_id and r.merged_sha = a.sha and r.state = any(@states::text[]) and a.state = 'SUPERSEDED'
  and exists (select 1 from release_automation_fold f where f.request_id = r.id and f.sha = r.merged_sha
    and not exists (select 1 from release_automation_fold n where n.request_id = r.id and n.decided_at > f.decided_at))
  and not exists (select 1 from release_automation_waiver w where w.request_id = r.id and w.merged_sha = r.merged_sha)
returning a.*;

-- name: InsertAutomationFold :one
-- ask: the bump list the fold is decided under, kept as it was (qits-4154).
insert into release_automation_fold (request_id, sha, previous_sha, automation_only, decided_at, ask)
values ($1, $2, $3, $4, $5, $6)
on conflict (request_id, sha) do nothing
returning *;

-- name: RedecideAutomationFold :one
-- The decision of a fold the request came back to (qits-4045): it is the
-- newest decision again.
insert into release_automation_fold (request_id, sha, previous_sha, automation_only, decided_at, ask)
values ($1, $2, $3, $4, $5, $6)
on conflict (request_id, sha) do update
set previous_sha = excluded.previous_sha, automation_only = excluded.automation_only, decided_at = excluded.decided_at,
    ask = excluded.ask
returning *;

-- name: GetAutomationFold :one
select * from release_automation_fold where request_id = $1 and sha = $2;

-- name: ListFoldsToDecide :many
-- The requests whose fold is not their newest decision: it has none yet, or
-- the request came back to a fold decided before a later one (qits-4045),
-- whose decision that later one superseded.
select r.* from release_request r
where r.state = any(@states::text[]) and r.merged_sha is not null
  and not exists (select 1 from release_automation_fold f where f.request_id = r.id and f.sha = r.merged_sha
    and not exists (select 1 from release_automation_fold n where n.request_id = r.id and n.decided_at > f.decided_at))
order by r.updated_at
limit 100;

-- name: NewestDecidedFold :one
-- The newest fold of a request whose kinds were decided, before sha.
select * from release_automation_fold
where request_id = $1 and sha <> $2
order by decided_at desc
limit 1;

-- name: InsertWaiver :exec
insert into release_automation_waiver (id, request_id, merged_sha, actor, reason, waived_at, actor_agent_id)
values ($1, $2, $3, $4, $5, $6, $7);

-- name: WaiverAt :one
-- The newest waiver of a fold.
select * from release_automation_waiver where request_id = $1 and merged_sha = $2 order by waived_at desc limit 1;

-- name: UpsertDependencyBump :one
-- The bump qits-maintenance asks for; a newer ask replaces the changes.
insert into release_dependency_bump (request_id, changes, asked_by, asked_at, opened)
values ($1, $2, $3, $4, $5)
on conflict (request_id) do update
set changes = excluded.changes, asked_by = excluded.asked_by, asked_at = excluded.asked_at,
    opened = release_dependency_bump.opened or excluded.opened
returning *;

-- name: GetDependencyBump :one
select * from release_dependency_bump where request_id = $1;

-- name: ListAutomationFolds :many
-- A request's decided folds, newest first.
select * from release_automation_fold where request_id = $1 order by decided_at desc limit $2;

-- name: CountBumpRestart :one
-- A newer ask ran the request's bump again (qits-3933).
update release_dependency_bump set restarts = restarts + 1 where request_id = $1
returning restarts;

-- name: RequestBumpAgain :one
-- Owes a fold's dependency bump a run with a newer ask's changes
-- (qits-3933), unless the row moved on from the state it was read in.
update release_automation
set state = 'REQUESTED', detail = @detail::text, changes = @changes::jsonb, generation = null,
    result_sha = null, paths = '{}', failure = null, folded_sha = null, updated_at = @at::timestamptz
where id = @id::text and state = @was::text
returning *;

-- name: NoteOnAutomation :one
-- Adds a note to a row's detail once: a row that carries it already is
-- left as it is, and nothing is answered.
update release_automation
set detail = left(coalesce(detail || '; ', '') || @note::text, 4000), updated_at = @at::timestamptz
where id = @id::text and position(@note::text in coalesce(detail, '')) = 0
returning *;

-- name: UpsertAutomationAsk :one
-- A kind that applies only when asked was asked for on the request
-- (qits-3831); a newer ask names its asker.
insert into release_automation_ask (request_id, kind, asked_by, asked_at, asked_by_agent_id)
values ($1, $2, $3, $4, $5)
on conflict (request_id, kind) do update
set asked_by = excluded.asked_by, asked_by_agent_id = excluded.asked_by_agent_id, asked_at = excluded.asked_at
returning *;

-- name: ListAutomationAsks :many
-- The kinds the request was asked for.
select kind from release_automation_ask where request_id = $1 order by kind;

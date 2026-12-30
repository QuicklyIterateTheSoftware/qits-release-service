-- name: EnsureCounter :exec
insert into repository_counter (repo_id) values ($1) on conflict do nothing;

-- name: LockRepository :one
-- Locks the repository's counter row until the transaction ends.
select last_number from repository_counter where repo_id = $1 for update;

-- name: NextNumber :one
update repository_counter set last_number = last_number + 1 where repo_id = $1 returning last_number;

-- name: Clock :one
select clock_timestamp()::timestamptz as now;

-- name: InsertRequest :exec
insert into release_request (id, repo_id, project_id, project_slug, repo_name, short_slug, number,
                             qualified_id, fold_branch, main_branch, state, queued_behind,
                             fold_owed_at, created_at, updated_at, attempt_started_at)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $14, $14);

-- name: GetRequest :one
select * from release_request where id = $1;

-- name: GetRequestByQualifiedID :one
select * from release_request where repo_id = $1 and lower(qualified_id) = lower(@qualified_id::text);

-- name: GetProjectRequest :one
-- A request of the project (its id or slug), by its id or qualified id.
select * from release_request
where (project_id = @project::text or project_slug = @project::text)
  and (id = @ref::text or lower(qualified_id) = lower(@ref::text))
order by created_at desc
limit 1;

-- name: ListProjectRequestsNamed :many
-- The requests of the projects (ids or slugs; all with @every_project) with one of these qualified ids.
select * from release_request r
where (@every_project::bool or r.project_id = any(@projects::text[]) or r.project_slug = any(@projects::text[]))
  and r.qualified_id = any(@qualified_ids::text[]);

-- name: ListRepositoryRequests :many
-- Newest first.
select * from release_request where repo_id = $1 order by created_at desc, number desc;

-- name: ListProjectRequests :many
-- Those of the projects (ids or slugs; all with @every_project) in one of the states, and the
-- @finalized newest FINALIZED ones of them together (qits-5573),
-- most recently changed first. The ids compare as Go compares them.
select * from release_request r
where (@every_project::bool or r.project_id = any(@projects::text[]) or r.project_slug = any(@projects::text[]))
  and (r.state = any(@states::text[]) or r.id in (
    select f.id from release_request f
    where (@every_project::bool or f.project_id = any(@projects::text[]) or f.project_slug = any(@projects::text[])) and f.state = 'FINALIZED'
    order by f.updated_at desc, f.id collate "C" limit @finalized::int))
order by r.updated_at desc, r.id;

-- name: ListAgentRequests :many
-- The projects' requests an agent takes part in (qits-5254), most recently
-- changed first. @agent is its id or its name. By id: the stored agent id is
-- it, or, in a row without one, the token's subject starts with @subject_start
-- (none when that is empty). By name: the subject is that of a long-running
-- agent of the name, of any project (qits-5427): one of @subjects, or of a
-- project that has a request here. @every_project is all of them (qits-5418).
select * from release_request r
where (@every_project::bool or r.project_id = any(@projects::text[]) or r.project_slug = any(@projects::text[]))
  and exists (
    select 1 from release_request_participant p
    where p.request_id = r.id
      and (p.agent_id = lower(@agent::text)
        or (p.agent_id is null and @subject_start::text <> '' and starts_with(p.principal, @subject_start::text))
        or p.principal = any(@subjects::text[])
        or p.principal in (
          select 'tok-project-agent-' || s.project_slug || '-' || @agent::text
          from release_request s where s.project_slug is not null)))
order by r.updated_at desc, r.id;

-- name: ListParticipantRequests :many
-- The projects' requests a participant takes part in, by stored principal
-- (such as a user's qits-idp subject UUID), most recently changed first.
select * from release_request r
where (@every_project::bool or r.project_id = any(@projects::text[]) or r.project_slug = any(@projects::text[]))
  and exists (
    select 1 from release_request_participant p
    where p.request_id = r.id
      and lower(p.principal) = lower(@participant::text))
order by r.updated_at desc, r.id;

-- name: ListProjectLastReleases :many
-- Each repository's last release request (qits-4011): its newest request in
-- an open state, else its newest released one that carries a version. A
-- legacy request (qits-4314) is history only: never a repository's card.
select distinct on (repo_id) * from release_request
where (project_id = @project::text or project_slug = @project::text)
  and not legacy
  and (state = any(@open::text[]) or (state = any(@released::text[]) and version is not null))
order by repo_id, state = any(@open::text[]) desc, created_at desc, id desc;

-- name: ListRequestsInStates :many
-- A repository's requests in the given states, oldest first.
select * from release_request
where repo_id = $1 and state = any(@states::text[])
order by created_at, number;

-- name: ListRequestsQueuedBehind :many
select * from release_request where queued_behind = $1 and state = any(@states::text[]) order by created_at;

-- name: ListReposWithStrandedQueue :many
-- The repositories holding a queued request that waits for nothing: the
-- request it is queued behind is gone or no longer an unreleased open request.
select distinct w.repo_id from release_request w
left join release_request b on b.id = w.queued_behind
where w.state = 'QUEUED' and (b.id is null or not (b.state = any(@open_states::text[]) and b.version is null))
order by w.repo_id;

-- name: ListReposWithRequestsInStates :many
-- The repositories holding a request in one of the given states (qits-4157).
select distinct repo_id from release_request where state = any(@states::text[]) order by repo_id;

-- name: UpdateRequest :exec
update release_request
set state = $2, detail = $3, conflict = $4, merged_sha = $5, queued_behind = $6, updated_at = $7,
    attempt_started_at = $8, attempt_finished_at = $9,
    retryable = case when $2::varchar <> 'FAILED' then false else retryable end,
    state_since = case when state is distinct from $2::varchar or merged_sha is distinct from $5::varchar then $7 else state_since end,
    stalled_at = case when state is distinct from $2::varchar or merged_sha is distinct from $5::varchar then null else stalled_at end
where id = $1;

-- name: OweFold :exec
update release_request
set fold_owed_at = clock_timestamp(),
    attempt_started_at = case
        when state in ('REJECTED', 'CONFLICTED', 'SOURCE_MISSING', 'FAILED') or attempt_finished_at is not null
        then clock_timestamp()
        else attempt_started_at
    end,
    attempt_finished_at = case
        when state in ('REJECTED', 'CONFLICTED', 'SOURCE_MISSING', 'FAILED') or attempt_finished_at is not null
        then null
        else attempt_finished_at
    end
where id = $1;

-- name: OweFoldsOfBranch :many
-- Owes a fold to every request in the given states that has the branch as a
-- source, and answers their ids.
update release_request r
set fold_owed_at = clock_timestamp(),
    attempt_started_at = case
        when r.state in ('REJECTED', 'CONFLICTED', 'SOURCE_MISSING', 'FAILED') or r.attempt_finished_at is not null
        then clock_timestamp()
        else r.attempt_started_at
    end,
    attempt_finished_at = case
        when r.state in ('REJECTED', 'CONFLICTED', 'SOURCE_MISSING', 'FAILED') or r.attempt_finished_at is not null
        then null
        else r.attempt_finished_at
    end
where r.repo_id = $1 and r.state = any(@states::text[]) and r.version is null
  and exists (select 1 from release_request_source s where s.request_id = r.id and s.branch = @branch::text)
returning r.id;

-- name: OweFoldsOfRepo :many
-- Owes a fold to every request of repo_id in the given states other than
-- @except_id (used when an unfinalized released tag joins the implicit set).
update release_request
set fold_owed_at = clock_timestamp(),
    attempt_started_at = case
        when state in ('REJECTED', 'CONFLICTED', 'SOURCE_MISSING', 'FAILED') or attempt_finished_at is not null
        then clock_timestamp()
        else attempt_started_at
    end,
    attempt_finished_at = case
        when state in ('REJECTED', 'CONFLICTED', 'SOURCE_MISSING', 'FAILED') or attempt_finished_at is not null
        then null
        else attempt_finished_at
    end
where repo_id = $1 and id <> @except_id::text and state = any(@states::text[]) and version is null
returning id;

-- name: RestartAttemptIfFinished :exec
-- Moves attempt_started_at to @at and clears attempt_finished_at when a finished attempt is rerun.
update release_request
set attempt_started_at = @at::timestamptz,
    attempt_finished_at = null
where id = $1
  and (state in ('REJECTED', 'CONFLICTED', 'SOURCE_MISSING', 'FAILED') or attempt_finished_at is not null);

-- name: ListOwedFolds :many
select id from release_request
where fold_owed_at is not null and state = any(@states::text[]) and version is null
order by fold_owed_at
limit 100;

-- name: ClearOwedFold :exec
-- Clears the owed fold, unless a newer cause came in after the fold began.
update release_request set fold_owed_at = null where id = $1 and fold_owed_at <= @started::timestamptz;

-- name: RequestOfFoldBranch :one
select * from release_request where repo_id = $1 and fold_branch = $2;

-- name: InsertSource :exec
insert into release_request_source (request_id, branch, priority, added_by, added_at, feature, explicit_join, added_by_agent_id)
values ($1, $2, $3, $4, $5, $6, $7, $8);

-- name: GetSource :one
select * from release_request_source where request_id = $1 and branch = $2;

-- name: DeleteSource :exec
delete from release_request_source where request_id = $1 and branch = $2;

-- name: ListSources :many
-- In the order they were added, then by name.
select * from release_request_source where request_id = $1 order by added_at, branch;

-- name: ListSourcesOf :many
select * from release_request_source where request_id = any(@ids::text[]) order by request_id, added_at, branch;

-- name: SetSourcePriority :exec
update release_request_source set priority = $3 where request_id = $1 and branch = $2;

-- name: SetSourceHead :exec
update release_request_source set head_sha = $3 where request_id = $1 and branch = $2;

-- name: OpenRequestsOfBranch :many
-- The unreleased requests in the given states that have the branch as a source.
select r.* from release_request r
join release_request_source s on s.request_id = r.id
where r.repo_id = $1 and s.branch = @branch::text and r.state = any(@states::text[]) and r.version is null
order by r.created_at;

-- name: CountFeatures :one
select count(*) from release_request_source where request_id = $1 and feature;

-- name: AddParticipant :exec
-- Asking for the request wins and stays: a participant is automatic only
-- while every time it took part was. An agent id once known stays.
insert into release_request_participant (request_id, principal, automatic, agent_id) values ($1, $2, $3, $4)
on conflict (request_id, principal) do update
set automatic = release_request_participant.automatic and excluded.automatic,
    agent_id = coalesce(excluded.agent_id, release_request_participant.agent_id);

-- name: LearnAgentID :exec
-- Gives the request's rows that name the caller without an agent id its id: the
-- same name is the same token's, so the same agent's (qits-5274).
with participant as (
    update release_request_participant p set agent_id = @agent_id::text
    where p.request_id = @request_id::text and p.principal = @principal::text and p.agent_id is null
)
update release_request_source s set added_by_agent_id = @agent_id::text
where s.request_id = @request_id::text and s.added_by = @principal::text and s.added_by_agent_id is null;

-- name: ListParticipantsOf :many
select * from release_request_participant where request_id = any(@ids::text[]) order by request_id, principal;

-- name: InsertMove :exec
insert into release_request_source_move (branch, from_request, to_request, minted, moved_by, reason, moved_at, moved_by_agent_id)
values ($1, $2, $3, $4, $5, $6, $7, $8);

-- name: ListMovesOf :many
-- The moves into or out of the given requests, oldest first, with both
-- requests' qualified ids.
select m.id, m.branch, m.from_request, f.qualified_id as from_qualified_id, m.to_request,
       t.qualified_id as to_qualified_id, m.moved_by, m.moved_by_agent_id, m.reason, m.moved_at
from release_request_source_move m
join release_request f on f.id = m.from_request
join release_request t on t.id = m.to_request
where m.from_request = any(@ids::text[]) or m.to_request = any(@ids::text[])
order by m.moved_at, m.id;

-- name: QualifiedIDsOf :many
select id, qualified_id from release_request where id = any(@ids::text[]);

-- name: InsertFold :one
insert into release_request_fold (request_id, started_at, finished_at, outcome, sha, parents, heads, conflict,
                                  missing_source, detail)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
returning id;

-- name: LandedFold :one
-- The newest fold of the request that landed on sha.
select * from release_request_fold
where request_id = $1 and sha = $2 and outcome in ('FOLDED', 'UNCHANGED')
order by id desc limit 1;

-- name: ListFoldsMergedBefore :many
-- The folds main took before the request ended, the newest first (qits-5176):
-- what an old request is read against. A legacy request counts, its fold is
-- in main's history as any other.
select p.merged_sha::text as merged_sha, (p.state_since > r.created_at)::bool as while_open
from release_request r join release_request p on p.repo_id = r.repo_id and p.id <> r.id
where r.id = $1 and p.state = 'FINALIZED' and p.merged_sha is not null and p.state_since < r.state_since
order by p.state_since desc, p.number desc limit 10;

-- name: ListLandedFolds :many
-- Every fold of the request that landed on a commit, newest first (qits-3929).
select * from release_request_fold
where request_id = $1 and sha is not null and outcome in ('FOLDED', 'UNCHANGED')
order by id desc limit 1000;

-- name: SetFreeze :exec
update repository_counter set freeze_threshold = $2, freeze_source = $3 where repo_id = $1;

-- name: CountersOf :many
select * from repository_counter where repo_id = any(@ids::text[]);

-- name: QueuedNextOf :many
-- The queued requests behind the given ones.
select id, qualified_id, queued_behind from release_request
where queued_behind = any(@ids::text[]) and state = 'QUEUED';

-- name: ListRequestsOwingRefCleanup :many
-- The ended requests whose refs on the githost are not deleted yet, due now.
-- A legacy request (qits-4314) never owes any: its refs were the old service's.
select * from release_request
where state = any(@ended_states::text[]) and refs_deleted_at is null and not legacy
  and (refs_due_at is null or refs_due_at <= @now::timestamptz)
order by updated_at, id
limit 100;

-- name: ListAutomationKindsOfRequest :many
-- Every automation kind the request ever decided: each may have left a branch.
select distinct kind from release_automation where request_id = $1 order by kind;

-- name: SetRefsDeleted :exec
update release_request set refs_deleted_at = $2 where id = $1;

-- name: SetRefsFailed :exec
update release_request set refs_attempts = refs_attempts + 1, refs_due_at = $2 where id = $1;

-- name: ClaimStalled :many
-- Marks the requests that have stood in their state past its threshold and
-- whose stay is not announced yet, and answers them: the claim is the
-- announcement's once, across passes and replicas (qits-4035). A READY
-- request whose current fold has a stopped release row is claimed at once
-- (qits-5794).
update release_request r set stalled_at = @now::timestamptz
where r.stalled_at is null
  and ((r.state in ('PENDING', 'FOLDED') and @pending_on::bool and r.state_since < @pending_before::timestamptz)
    or (r.state = 'READY' and @ready_on::bool and (
          r.state_since < @ready_before::timestamptz
          or (r.merged_sha is not null and exists (
            select 1 from release_release rr
            where rr.request_id = r.id and rr.fold_sha = r.merged_sha
              and ((rr.stage = 'FAILED' and (rr.failure = 'REFUSED' or rr.release_sha is not null or rr.tagged_at is not null))
                or (rr.stage in ('SUPERSEDED', 'FINALIZED') and (rr.release_sha is not null or rr.tagged_at is not null)))
          ))
       ))
    or (r.state = 'RELEASED' and not r.deploy_hold and @released_on::bool and r.state_since < @released_before::timestamptz))
returning r.*;

-- name: ProjectIDOf :one
-- The id of the project its id or slug names, from its newest request or
-- branch. A slug that a later project took over names the later one.
select project_id from (
  select r.project_id, r.created_at as at from release_request r
  where r.project_id = @project::text or r.project_slug = @project::text
  union all
  select d.project_id, d.changed_at as at from branch_delivery d
  where d.project_id = @project::text or d.project_slug = @project::text
) named
order by at desc
limit 1;

-- name: ProjectIDOfRepository :one
-- The id of a repository's project, from the repository's newest request or
-- branch. With a slug, only from one written under it.
select project_id from (
  select r.project_id, r.created_at as at from release_request r
  where r.repo_id = @repo_id and (@slug::text = '' or r.project_slug = @slug::text)
  union all
  select d.project_id, d.changed_at as at from branch_delivery d
  where d.repo_id = @repo_id and (@slug::text = '' or d.project_slug = @slug::text)
) named
order by at desc
limit 1;

-- name: ListProjectIDs :many
-- The projects that have a request.
select distinct project_id from release_request order by project_id;

-- name: KnowsRepository :one
-- Whether a request or a branch has this repository id.
select (exists (select 1 from release_request r where r.repo_id = @repo_id::text)
     or exists (select 1 from branch_delivery d where d.repo_id = @repo_id::text))::boolean as known;

-- name: FindRequests :many
-- The requests a caller may mean by ref: a qualified id in any case, an id or
-- the start of one. project_id and repo_id narrow the search when given. The
-- whole names come first (named), a legacy request after the others.
select id, repo_id, qualified_id, state,
       (lower(qualified_id) = lower(@ref::text) or id = lower(@ref::text))::boolean as named
from release_request
where (@project_id::text = '' or project_id = @project_id::text)
  and (@repo_id::text = '' or repo_id = @repo_id::text)
  and (lower(qualified_id) = lower(@ref::text) or starts_with(id, lower(@ref::text)))
order by named desc, legacy, created_at desc, id
limit 6;

-- name: RequestOfStep :one
-- The request a step run belongs to.
select r.id, r.repo_id, r.project_id from release_step_run s
join release_request r on r.id = s.request_id
where s.id = @id::bigint;

-- name: ListRepositoryNames :many
-- Every name a repository is stored under (qits-5157), with its project.
select project_id, repo_id, repo_name from release_request
union
select project_id, repo_id, repo_name from branch_delivery
union
select project_id, repo_id, repo_name from release_test_failure
order by project_id, repo_id, repo_name;

-- name: RenameRequests :execrows
-- Ended requests too. updated_at stays: a rename is no change of the request.
update release_request set repo_name = @name::text
where repo_id = @repo_id and repo_name is distinct from @name::text;

-- name: RenameBranchDeliveries :execrows
update branch_delivery set repo_name = @name::text
where repo_id = @repo_id and repo_name is distinct from @name::text;

-- name: RenameTestFailures :execrows
update release_test_failure set repo_name = @name::text
where repo_id = @repo_id and repo_name is distinct from @name::text;

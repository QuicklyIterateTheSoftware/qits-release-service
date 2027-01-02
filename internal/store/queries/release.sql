-- name: InsertRelease :one
insert into release_release (request_id, fold_sha, mode, stage, version, go_version, tag, plan, created_at, updated_at)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9)
on conflict (request_id, fold_sha) do nothing
returning *;

-- name: GetReleaseOfFold :one
select * from release_release where request_id = $1 and fold_sha = $2;

-- name: GetLatestRelease :one
select * from release_release where request_id = $1 order by id desc limit 1;

-- name: ReleaseAt :one
-- The version of the repository's real release whose commit is sha.
select l.version from release_release l join release_request r on r.id = l.request_id
where r.repo_id = @repo_id and l.release_sha = @sha::text and l.mode = 'REAL' and l.tagged_at is not null
order by l.tagged_at desc, l.id desc
limit 1;

-- name: MainAt :one
-- Where the last release merged before the instant at left the repository's
-- main.
select l.merged_sha::text as merged_sha from release_release l join release_request r on r.id = l.request_id
where r.repo_id = @repo_id and l.mode = 'REAL' and l.merged_sha is not null and l.merged_at < @at::timestamptz
order by l.merged_at desc, l.id desc
limit 1;

-- name: ListReleasesOfRequest :many
-- Every release of the request, one per fold, newest first (qits-3929).
select * from release_release where request_id = $1 order by id desc;

-- name: ListLiveReleases :many
-- The releases a pass drives: not ended, and due.
select * from release_release
where stage not in ('FINALIZED', 'FAILED', 'SUPERSEDED') and (due_at is null or due_at <= @now::timestamptz)
order by id limit 100;

-- name: ListReleasesToRetry :many
-- The failed releases of FAILED requests that a pass tries again, and the
-- pre-tag retryable FAILED or SUPERSEDED releases of READY requests that
-- returned to the same fold (qits-5794).
select rr.* from release_release rr join release_request r on r.id = rr.request_id
where r.merged_sha = rr.fold_sha
  and (rr.due_at is null or rr.due_at <= @now::timestamptz)
  and (
    (rr.stage = 'FAILED' and r.state = 'FAILED' and r.retryable)
    or (r.state = 'READY' and rr.release_sha is null and rr.tagged_at is null
        and ((rr.stage = 'FAILED' and coalesce(rr.failure, '') <> 'REFUSED')
             or rr.stage = 'SUPERSEDED'))
  )
order by rr.id limit 100;

-- name: ClearRetryableReleaseDueAt :exec
-- Clears due_at on a pre-tag retryable FAILED or SUPERSEDED release of a fold
-- so recovery runs immediately once the request returns to READY (qits-5794).
update release_release
set due_at = null
where request_id = $1 and fold_sha = $2
  and release_sha is null and tagged_at is null
  and ((stage = 'FAILED' and coalesce(failure, '') <> 'REFUSED') or stage = 'SUPERSEDED');

-- name: SaveRelease :execrows
-- Saves a release row only while it stands at the stage its writer read
-- (@from): no row means another driver moved it. Finalized and superseded
-- releases clear generated_files so the database does not retain copies of
-- files that are permanently committed in Git.
update release_release set stage = $2, version = $3, go_version = $4, tag = $5, plan = $6, attempts = $7,
    release_sha = $8, tagged_at = $9, publish_state = $10, publish_detail = $11, deploy_state = $12,
    deploy_detail = $13, merged_sha = $14, merged_at = $15, detail = $16, due_at = $17, updated_at = $18,
    tagging_sha = $19, failure = $20,
    generated_files = case when $2::varchar in ('FINALIZED', 'SUPERSEDED') then null::jsonb else sqlc.narg('generated_files')::jsonb end
where id = $1 and stage = @from_stage;

-- name: ListInFlightReleasesOfRepository :many
-- The other requests of a repository whose release is under way or failed
-- after cutting its tag (RELEASED, post-tag FAILED, or cutting its tag).
select r.* from release_request r where r.repo_id = $1 and r.id <> $2
  and (r.state = 'RELEASED'
       or (r.state = 'FAILED' and r.version is not null)
       or exists (select 1 from release_release rr
       where rr.request_id = r.id and rr.fold_sha = r.merged_sha and rr.stage = 'CUTTING'))
order by r.created_at;

-- name: SetRequestRelease :execrows
-- Only while the request stands in the state its writer read.
update release_request set version = $2, retryable = $3 where id = $1 and state = @state;

-- name: SetRequestStateFrom :execrows
-- A state change of the release, only from the state its writer read.
update release_request
set state = $2, detail = $3, updated_at = $4, attempt_started_at = $5, attempt_finished_at = $6,
    state_since = case when state is distinct from $2::varchar then $4 else state_since end,
    stalled_at = case when state is distinct from $2::varchar then null else stalled_at end
where id = $1 and state = @from_state;

-- name: SupersedeRequest :execrows
-- Ends a red RELEASED (or post-tag FAILED) request as OBSOLETE naming the
-- successor that superseded it.
update release_request
set state = 'OBSOLETE', superseded_by = $2, detail = $3, retryable = false,
    updated_at = $4, attempt_finished_at = coalesce(attempt_finished_at, $4),
    state_since = $4, stalled_at = null
where id = $1 and (state = 'RELEASED' or (state = 'FAILED' and version is not null));

-- name: SetDeployHoldFrom :execrows
-- The deploy hold route: only while the request stands at the state its
-- writer read.
update release_request set deploy_hold = @deploy_hold, deploy_hold_by = @deploy_hold_by, deploy_hold_at = @deploy_hold_at,
    deploy_hold_by_agent_id = @deploy_hold_by_agent_id, deploy_hold_reason = @deploy_hold_reason
where id = @id and state = @from_state;

-- name: SetDeployHold :exec
update release_request set deploy_hold = $2, deploy_hold_by = $3, deploy_hold_at = $4, deploy_hold_reason = $5 where id = $1;

-- name: ListReadyWithoutRelease :many
-- The READY requests whose fold has no release yet.
select r.* from release_request r
where r.state = 'READY' and r.merged_sha is not null
  and not exists (select 1 from release_release rr where rr.request_id = r.id and rr.fold_sha = r.merged_sha)
order by r.updated_at, r.id limit 100;

-- name: ListReadyWithStoppedRelease :many
-- The READY requests whose current fold has a release row that will not be
-- driven automatically (qits-5794): refused, or ended after tagging.
select r.* from release_request r
join release_release rr on rr.request_id = r.id and rr.fold_sha = r.merged_sha
where r.state = 'READY' and r.merged_sha is not null
  and ((rr.stage = 'FAILED' and (rr.failure = 'REFUSED' or rr.release_sha is not null or rr.tagged_at is not null))
    or (rr.stage in ('SUPERSEDED', 'FINALIZED') and (rr.release_sha is not null or rr.tagged_at is not null)))
order by r.updated_at, r.id limit 100;

-- name: ListReleasesDeploying :many
-- The releases waiting for the deployment of application at version.
select * from release_release where stage = 'DEPLOYING' and tag = $1 and application = $2 order by id;

-- name: SetReleaseApplication :exec
update release_release set application = $2 where id = $1;

-- name: SetReleaseDeploy :execrows
-- A deployment verdict counts for the release waiting for exactly this
-- application at exactly this version, until one settled it: it went live
-- (PASSED; Java ReleaseFinalization.java:378-393 and 474-481) or is not
-- deployed on purpose (SKIPPED). Either clears an earlier failure, and
-- nothing counts after it. With a verdict nothing is left to ask
-- qits-deployments for (redeploy). A failure of a deployment that ended before
-- the newest rerun is not the answer to that rerun and changes nothing
-- (qits-5295).
update release_release rr set deploy_state = $3, deploy_detail = $4, redeploy = false, due_at = null, updated_at = $5
where rr.id = $1 and rr.stage = 'DEPLOYING' and rr.deploy_state in ('PENDING', 'FAILED') and rr.tag = $2 and rr.application = @application
  and not ($3 = 'FAILED' and exists (select 1 from release_rerun x where x.request_id = rr.request_id
    and x.phase in ('DEPLOY', 'PUBLISH') and x.at > sqlc.narg('finished_at')::timestamptz));

-- name: RearmReleaseDeploy :execrows
-- The DEPLOY rerun: a failed deployment waits for a new verdict, and
-- qits-deployments is to be asked for the deployment (redeploy, qits-5295).
update release_release set deploy_state = 'PENDING', deploy_detail = $2, redeploy = true, due_at = null, updated_at = $3
where id = $1 and stage = 'DEPLOYING' and deploy_state = 'FAILED';

-- name: ListEarlierPublishedReleases :many
-- The versions of a repository whose publish passed, other than @version,
-- newest first, with the commit each tagged: the earlier releases whose
-- images the SBOM backfill makes SBOMs for (qits-3949).
select rr.version, rr.release_sha from release_release rr join release_request r on r.id = rr.request_id
where r.repo_id = @repo_id and rr.publish_state = 'PASSED' and rr.version <> @version and rr.release_sha is not null
order by rr.tagged_at desc nulls last, rr.id desc
limit @max_rows;

-- name: GetPreviousPublishedVersion :one
-- The newest version of a repository whose publish passed, other than
-- @version: the release whose images seed an image build's layer cache
-- (qits-3883).
select rr.version from release_release rr join release_request r on r.id = rr.request_id
where r.repo_id = @repo_id and rr.publish_state = 'PASSED' and rr.version <> @version
order by rr.tagged_at desc nulls last, rr.id desc
limit 1;

-- name: AddDeployedPacts :exec
-- This platform has a deployed consumer's pact for the repository; the first
-- time stays (qits-4846).
insert into release_deployed_pacts (repo_id, seen_at) values (@repo_id, @seen_at)
on conflict (repo_id) do nothing;

-- name: HadDeployedPacts :one
-- Whether this platform once had a deployed consumer's pact for the
-- repository. One released before V0057 counts as having had one.
select exists (select 1 from release_deployed_pacts where repo_id = $1);

-- name: ListUnfinalizedReleasedTags :many
-- The released tags of the given repositories not yet finalized, oldest first:
-- implicit RELEASED_TAG sources folded into following requests until main
-- takes them (Java ReleaseRequests.implicitFor).
select r.id as request_id, r.repo_id, rr.tag, rr.release_sha
from release_request r
join release_release rr on rr.request_id = r.id and rr.fold_sha = r.merged_sha
where r.repo_id = any(@repo_ids::text[])
  and r.state = 'RELEASED'
  and rr.tagged_at is not null
  and rr.stage not in ('FINALIZED', 'FAILED', 'SUPERSEDED')
order by r.created_at, r.number;

-- name: SetReleaseRedeploy :exec
-- Whether qits-deployments is still to be asked for the release's deployment
-- again (qits-5285), when, and what to say meanwhile. A verdict that came in
-- since is left as it is, and nothing is asked for after it.
update release_release set updated_at = $3,
    redeploy = case when deploy_state in ('PASSED', 'FAILED', 'SKIPPED') then false else $2 end,
    deploy_detail = case when deploy_state in ('PASSED', 'FAILED', 'SKIPPED') then deploy_detail else $4 end,
    due_at = case when deploy_state in ('PASSED', 'FAILED', 'SKIPPED') then due_at else $5 end
where id = $1;

-- name: GetNewestDeployRerun :one
-- The newest rerun of a request that has its version deployed again: DEPLOY,
-- or PUBLISH (qits-5295).
select id, phase, at from release_rerun where request_id = $1 and phase in ('DEPLOY', 'PUBLISH')
order by at desc limit 1;

-- name: GetLaterRelease :one
-- The newest release of another request of the repository tagged after @tagged_at.
select r.qualified_id, rr.version from release_release rr join release_request r on r.id = rr.request_id
where r.repo_id = @repo_id and rr.request_id <> @request_id and rr.tagged_at > @tagged_at
order by rr.tagged_at desc, rr.id desc
limit 1;

-- What the views of a list's requests show, read for all of them at once
-- (qits-5573). @ids are the requests and @shas their folds: a row of another
-- fold that one of them names too is left out by its reader (rowfacts.go).

-- name: ListGatesOf :many
select * from release_gate where request_id = any(@ids::text[]) and sha = any(@shas::text[]) order by request_id, kind;

-- name: ListVerdictsOf :many
select * from release_build_verdict where request_id = any(@ids::text[]) and sha = any(@shas::text[]);

-- name: ListStepFailuresOf :many
-- How the given step runs ended and what failed in them.
select id, state, failures from release_step_run where id = any(@ids::bigint[]);

-- name: ListRequirementsReadingsOf :many
select * from release_approval_reading where request_id = any(@ids::text[]) and sha = any(@shas::text[]);

-- name: ListRequirementsOf :many
select * from release_approval_requirement where request_id = any(@ids::text[]) and sha = any(@shas::text[])
order by request_id, position, requirement_id;

-- name: ListApprovalsStandingOf :many
-- ListApprovalsStanding of several requests.
select * from release_approval
where request_id = any(@ids::text[]) and revoked_at is null and (merged_sha = any(@shas::text[]) or kind = 'REQUEST')
order by decided_at, id;

-- name: ListThreadsOf :many
select * from release_thread where request_id = any(@ids::text[]) order by started_at, id;

-- name: ListReleasesOfFolds :many
select * from release_release where request_id = any(@ids::text[]) and fold_sha = any(@shas::text[]);

-- name: ListPhaseRunsOf :many
-- Of each request's 1000 newest step runs (as ListStepRuns reads them), those at
-- one of the commits, newest first: what times its phases, without the logs,
-- the failures and the usage.
select s.id, s.request_id, s.worktree_id, s.generation, s.phase, s.step, s.owner, s.sha, s.state, s.started_at, s.finished_at
from unnest(@ids::text[]) as wanted(request_id)
cross join lateral (
  select l.id, l.request_id, l.worktree_id, l.generation, l.phase, l.step, l.owner, l.sha, l.state, l.started_at, l.finished_at
  from release_step_run l where l.request_id = wanted.request_id order by l.id desc limit 1000) as s
where s.sha = any(@shas::text[])
order by s.id desc;

-- name: ListBuildingImageBuildsOf :many
-- ListBuildingImageBuilds of several requests.
select * from release_image_build where request_id = any(@ids::text[]) and state = 'BUILDING' order by request_id, owner_ref;

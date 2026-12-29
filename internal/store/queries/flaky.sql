-- name: SetStepTestRetries :exec
update release_step_run set test_retries = $2, failures = null where id = $1;

-- name: SetStepDeployedPacts :exec
-- The deployed pacts a fetch of them got, null when it did not say (qits-5294).
update release_step_run set deployed_pacts = $2 where id = $1;

-- name: DeployedPactsOfBuild :one
-- The deployed pacts a build step verifies: those of the newest fetch before
-- it in its worktree at its commit (qits-5294). A fetch a replan kept did not
-- run and has no nonce: the one that ran counts, also when what it got is not
-- known.
select deployed_pacts from release_step_run
where worktree_id = @worktree_id and sha = @sha and phase = @phase and step = @step and owner = @owner
  and state = 'SUCCEEDED' and nonce is not null and id < @before
order by id desc
limit 1;

-- name: AddTestPasses :exec
-- The tests that passed at sha; one that passed before keeps its first pass.
insert into release_test_pass (repo_id, name, first_sha, first_at)
select @repo_id, n, @sha, @at from unnest(@names::text[]) as n
on conflict (repo_id, name) do nothing;

-- name: ListTestPasses :many
-- The tests of a repository that passed before a moment.
select name from release_test_pass where repo_id = @repo_id and first_at < @before order by name;

-- name: AddTestFailure :exec
insert into release_test_failure (project_id, project_slug, repo_id, repo_name, request_id, qualified_id, step_run_id, step, attempt, sha, name, lines, failed_at, deployed_pacts, output)
values (@project_id, @project_slug, @repo_id, @repo_name, @request_id, @qualified_id, @step_run_id, @step, @attempt, @sha, @name, @lines, @failed_at, sqlc.narg(deployed_pacts), @output)
on conflict (step_run_id, attempt, name) do nothing;

-- name: ListTestFailuresOfRun :many
select * from release_test_failure where step_run_id = $1 order by id;

-- name: ListOpenTestFailures :many
-- The failures of a step at a commit that no later pass answered.
select * from release_test_failure
where repo_id = @repo_id and sha = @sha and step = @step and passed_at is null
order by id;

-- name: SetTestFailurePassed :exec
update release_test_failure set passed_at = @passed_at, flaky = @flaky, name = @name where id = @id;

-- name: ListOwedFlakyFailures :many
-- The flaky failures no ticket names yet, oldest first.
select * from release_test_failure where flaky and reported_at is null order by id limit 50;

-- name: SetFlakyReported :exec
update release_test_failure set reported_at = @reported_at where id = @id;

-- name: GetFlakyTicket :one
select * from release_flaky_ticket where repo_id = @repo_id and name = @name;

-- name: PutFlakyTicket :exec
insert into release_flaky_ticket (repo_id, name, ticket, filed_at) values (@repo_id, @name, @ticket, @filed_at)
on conflict (repo_id, name) do update set ticket = excluded.ticket, filed_at = excluded.filed_at;

-- name: ListFlakyTests :many
-- The flaky tests of the projects (ids or slugs; none is all), the newest failure first, each with how
-- often it failed and its newest failure.
select distinct on (f.repo_id, f.name) f.project_slug, f.repo_name, f.name, f.sha, f.qualified_id, f.step, f.lines,
    f.failed_at as last_failed_at, t.ticket,
    (count(*) over (partition by f.repo_id, f.name))::integer as failures,
    (min(f.failed_at) over (partition by f.repo_id, f.name))::timestamptz as first_failed_at
from release_test_failure f
left join release_flaky_ticket t on t.repo_id = f.repo_id and t.name = f.name
where f.flaky and (cardinality(@projects::text[]) = 0 or f.project_id = any(@projects::text[]) or f.project_slug = any(@projects::text[]))
order by f.repo_id, f.name, f.failed_at desc, f.id desc;

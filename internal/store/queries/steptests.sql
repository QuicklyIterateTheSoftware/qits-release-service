-- The tests a step ran, counted from its log (qits-5228).

-- name: ListTestSteps :many
-- The running steps whose log is read for the tests they ran.
select * from release_step_run
where state = 'RUNNING' and lease_id is not null and phase = any(@phases::text[])
order by id
limit 200;

-- name: SetStepTests :exec
-- Stores the count of an attempt. A lower one of the same attempt is an older
-- read, and is left out.
update release_step_run set tests = @tests::jsonb
where id = @id and attempt = @attempt::int
  and (tests is null or (tests->>'attempt')::int <> @attempt::int or (tests->>'run')::bigint <= @run::bigint);

-- name: LastStepTests :one
-- How many tests the last good run of a step counted.
select (s.tests->>'run')::bigint as run from release_step_run s
join release_request r on r.id = s.request_id
where r.repo_id = @repo_id and s.phase = @phase and s.step = @step and s.owner = @owner
  and s.state = 'SUCCEEDED' and s.tests is not null
order by s.id desc
limit 1;

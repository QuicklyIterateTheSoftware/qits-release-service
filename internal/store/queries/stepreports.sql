-- name: GetReportingStep :one
-- The report step that runs now with nonce, of the newest move of its
-- worktree. A step is LEASED, and may be STARTING still, when its command
-- runs already: its row follows a pass later.
select s.id, s.request_id, s.sha from release_step_run s
join release_worktree w on w.id = s.worktree_id
where s.nonce = @nonce::text and s.phase = @phase and s.step = @step and s.owner = @owner
  and s.state in ('STARTING', 'LEASED', 'RUNNING') and s.generation = w.generation and w.state <> 'LEFT';

-- name: GetReleaseCommitStep :one
-- The release commit step that runs now with nonce, of the newest move of its
-- RELEASE_COMMIT worktree (qits-6230).
select s.id, s.request_id, s.sha, w.name as version from release_step_run s
join release_worktree w on w.id = s.worktree_id
where s.nonce = @nonce::text and s.phase = @phase and s.step = @step and s.owner = @owner
  and w.kind = @worktree_kind
  and s.state in ('STARTING', 'LEASED', 'RUNNING') and s.generation = w.generation and w.state <> 'LEFT';

-- name: PutStepReport :execrows
-- The request's report, in the place of the one before; none in the place of
-- a later step's.
insert into release_report (request_id, step_run_id, sha, stored_at, tests, failed, skipped, duration_ms, lines, covered, size_bytes, size_compressed_bytes, size_summary, payload, bytes)
values (@request_id, @step_run_id, @sha, @stored_at, @tests, @failed, @skipped, @duration_ms, @lines, @covered, @size_bytes, @size_compressed_bytes, @size_summary, @payload, @bytes)
on conflict (request_id) do update
set step_run_id = excluded.step_run_id, sha = excluded.sha, stored_at = excluded.stored_at, tests = excluded.tests,
    failed = excluded.failed, skipped = excluded.skipped, duration_ms = excluded.duration_ms, lines = excluded.lines,
    covered = excluded.covered, size_bytes = excluded.size_bytes, size_compressed_bytes = excluded.size_compressed_bytes,
    size_summary = excluded.size_summary, payload = excluded.payload, bytes = excluded.bytes, pruned_at = null
where release_report.step_run_id <= excluded.step_run_id;

-- name: DeleteStepReportTests :exec
delete from release_report_test where request_id = @request_id;

-- name: AddStepReportTests :exec
insert into release_report_test (request_id, position, suite, name, file, status, duration_ms, message, stack, output)
select @request_id, unnest(@positions::int[]), unnest(@suites::text[]), unnest(@names::text[]), unnest(@files::text[]), unnest(@statuses::text[]), unnest(@durations::bigint[]), unnest(@messages::text[]), unnest(@stacks::text[]), unnest(@outputs::text[]);

-- name: GetStoredReport :one
-- The number of tests of the report a step run stored; no row for none.
select tests from release_report where request_id = @request_id and step_run_id = @step_run_id;

-- name: KeepReportTotals :execrows
-- Keeps the numbers of each repository's last green build and of its newest
-- release, whose report is stored, once each. A release counts from its tag, as
-- in GetReleasedReport, and its report is its fold's.
with bases as (
    select r.request_id, 'GREEN'::text as basis, null::text as version, v.updated_at as at
    from release_report r join release_build_verdict v on v.request_id = r.request_id and v.sha = r.sha and v.state = 'GREEN'
    union all
    select r.request_id, 'RELEASED', l.version, l.tagged_at
    from release_report r join release_release l on l.request_id = r.request_id and l.fold_sha = r.sha
    where l.mode = 'REAL' and l.tagged_at is not null
), newest as (
    select distinct on (q.repo_id, b.basis) q.repo_id, q.qualified_id, b.basis, b.version, b.at, r.*
    from bases b join release_report r on r.request_id = b.request_id join release_request q on q.id = b.request_id
    where r.pruned_at is null
      and not exists (select 1 from release_report_totals t where t.repo_id = q.repo_id and t.basis = b.basis and t.at >= b.at)
    order by q.repo_id, b.basis, b.at desc
)
insert into release_report_totals (repo_id, basis, qualified_id, sha, version, at, tests, failed, skipped, duration_ms, lines, covered, size_bytes, size_compressed_bytes, size_summary, suites)
select n.repo_id, n.basis, n.qualified_id, n.sha, n.version, n.at, n.tests, n.failed, n.skipped, n.duration_ms, n.lines, n.covered,
    n.size_bytes, n.size_compressed_bytes, n.size_summary,
    coalesce((select jsonb_object_agg(c.suite, c.tests) from (
        select t.suite, count(*) as tests from release_report_test t where t.request_id = n.request_id group by t.suite) c), '{}')
from newest n
on conflict (repo_id, basis) do update
set qualified_id = excluded.qualified_id, sha = excluded.sha, version = excluded.version, at = excluded.at, tests = excluded.tests,
    failed = excluded.failed, skipped = excluded.skipped, duration_ms = excluded.duration_ms, lines = excluded.lines,
    covered = excluded.covered, size_bytes = excluded.size_bytes, size_compressed_bytes = excluded.size_compressed_bytes,
    size_summary = excluded.size_summary, suites = excluded.suites;

-- name: PruneStepReports :execrows
-- Drops the tests and the payload of at most batch reports: those of ended
-- requests stored before the instant before, and those past max_bytes in all,
-- counted from the newest, the open requests' first. The row stays with its
-- numbers. One replaced meanwhile is left alone.
with kept as (
    select r.request_id, r.step_run_id, r.stored_at, q.state = any (@open_states::text[]) as open,
        sum(r.bytes) over (order by q.state = any (@open_states::text[]) desc, r.stored_at desc, r.request_id) as total
    from release_report r join release_request q on q.id = r.request_id
    where r.pruned_at is null
), gone as (
    select kept.request_id, kept.step_run_id, kept.stored_at from kept
    where not kept.open and kept.stored_at < @before::timestamptz or kept.total > @max_bytes::bigint
    order by kept.open, kept.stored_at
    limit @batch::int
), emptied as (
    delete from release_report_test t using gone where t.request_id = gone.request_id
)
update release_report r set payload = '{}', bytes = 0, pruned_at = @at::timestamptz
from gone where r.request_id = gone.request_id and r.step_run_id = gone.step_run_id and r.stored_at = gone.stored_at;

-- name: GetStepReport :one
-- A request's report without its tests and payload; warnings is 0 once pruned.
select step_run_id, sha, stored_at, tests, failed, skipped, duration_ms, lines, covered, pruned_at,
    coalesce((payload->>'warnings')::bigint, 0)::bigint as warnings
from release_report where request_id = @request_id;

-- name: GetStepReportPayload :one
select payload from release_report where request_id = @request_id;

-- name: GetStepReportSizeData :one
select payload, size_summary from release_report where request_id = @request_id;

-- name: ListStepReportTests :many
-- A report's tests without their long texts, the failed first, then the
-- skipped. No statuses and an empty text are no filter. Of the
-- message only the first line, which the caller cuts to 200 bytes.
select position, suite, name, file, status, duration_ms,
    left(split_part(ltrim(message, E' \t\r\n'), E'\n', 1), 201)::text as message,
    (stack <> '')::bool as has_stack, (output <> '')::bool as has_output
from release_report_test
where request_id = @request_id
  and (cardinality(@statuses::text[]) = 0 or status = any(@statuses::text[]))
  and (@contains::text = '' or strpos(lower(suite), lower(@contains::text)) > 0 or strpos(lower(name), lower(@contains::text)) > 0)
order by case when status in ('failed', 'error') then 0 when status = 'skipped' then 1 else 2 end, position;

-- name: GetStepReportTest :one
select * from release_report_test where request_id = @request_id and position = @position;

-- name: GetGreenNumbers :one
-- The numbers of a repository's last green build.
select * from release_report_totals where repo_id = @repo_id and basis = 'GREEN';

-- name: GetReleasedNumbers :one
-- The numbers of the last release before not_request that has a report, by the
-- rule of GetReleasedReport. A request that ended without a release of its own
-- is held to those its last fold could take: the releases tagged before it.
select q.qualified_id, l.version, l.tagged_at::timestamptz as tagged_at, r.sha, r.tests, r.failed, r.skipped, r.duration_ms, r.lines, r.covered
from release_report r
join release_release l on l.request_id = r.request_id and l.fold_sha = r.sha
join release_request q on q.id = r.request_id
where q.repo_id = @repo_id and l.mode = 'REAL' and l.tagged_at is not null
  and r.request_id <> @not_request::text
  and l.tagged_at < coalesce(
      (select min(o.tagged_at) from release_release o
       where o.request_id = @not_request::text and o.mode = 'REAL' and o.tagged_at is not null),
      (select max(f.started_at) from release_request_fold f join release_request e on e.id = f.request_id
       where e.id = @not_request::text and e.state = any (@ended_states::text[]) and f.sha = e.merged_sha),
      'infinity'::timestamptz)
order by l.tagged_at desc, l.id desc
limit 1;

-- name: GetReleasedSizeBaseline :one
-- The compact size summary of the last release before not_request that
-- recorded build sizes, by the exact cutoff rule of GetReleasedNumbers.
select q.qualified_id, l.version, l.tagged_at::timestamptz as tagged_at, r.sha, r.size_summary
from release_report r
join release_release l on l.request_id = r.request_id and l.fold_sha = r.sha
join release_request q on q.id = r.request_id
where q.repo_id = @repo_id and l.mode = 'REAL' and l.tagged_at is not null
  and r.size_summary is not null
  and r.request_id <> @not_request::text
  and l.tagged_at < coalesce(
      (select min(o.tagged_at) from release_release o
       where o.request_id = @not_request::text and o.mode = 'REAL' and o.tagged_at is not null),
      (select max(f.started_at) from release_request_fold f join release_request e on e.id = f.request_id
       where e.id = @not_request::text and e.state = any (@ended_states::text[]) and f.sha = e.merged_sha),
      'infinity'::timestamptz)
order by l.tagged_at desc, l.id desc
limit 1;

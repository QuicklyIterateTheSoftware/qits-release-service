-- Track each release attempt's start and finish timestamps ($start -> $finish).
-- A rejection (or conflict/missing-source/failure/withdrawal/finalization) is a finish;
-- a subsequent commit, source change, rerun or retry moves attempt_started_at to that
-- new event point and clears attempt_finished_at.
alter table release_request
    add column attempt_started_at  timestamptz,
    add column attempt_finished_at timestamptz;

-- Backfill historical rows: if a request had a RED build verdict or a CONFLICTED/SOURCE_MISSING
-- fold before a later landed fold, the final/current attempt started at the first landed fold
-- after the last such failure; otherwise it started at created_at.
update release_request r
set attempt_started_at = coalesce(
    (
        select min(f.started_at)
        from release_request_fold f
        where f.request_id = r.id
          and f.outcome in ('FOLDED', 'UNCHANGED')
          and f.started_at > (
              select max(fail_at) from (
                  select v.updated_at as fail_at
                  from release_build_verdict v
                  where v.request_id = r.id and v.state = 'RED'
                  union all
                  select f2.finished_at as fail_at
                  from release_request_fold f2
                  where f2.request_id = r.id and f2.outcome in ('CONFLICTED', 'SOURCE_MISSING')
              ) failures
              where fail_at < coalesce(
                  (select max(f3.started_at) from release_request_fold f3 where f3.request_id = r.id and f3.outcome in ('FOLDED', 'UNCHANGED')),
                  r.created_at
              )
          )
    ),
    r.created_at
);

alter table release_request
    alter column attempt_started_at set default clock_timestamp(),
    alter column attempt_started_at set not null;

update release_request r
set attempt_finished_at = coalesce(
    (select rel.merged_at from release_release rel where rel.request_id = r.id and rel.merged_at is not null order by rel.id desc limit 1),
    r.updated_at
)
where r.state in ('FINALIZED', 'REJECTED', 'CONFLICTED', 'SOURCE_MISSING', 'FAILED', 'WITHDRAWN');

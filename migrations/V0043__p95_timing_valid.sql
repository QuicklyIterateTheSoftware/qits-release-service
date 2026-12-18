-- qits-4160: historical finalized releases before qits-4151 drained
-- (2026-12-18 13:05 UTC) lacked complete queue-wait tracking (pre-qits-3996
-- recorded no queue waits; pre-qits-4151 omitted unprovisioned volume queue
-- waits and memory-growth waits), so their measured durations include breaks
-- and waiting that vastly skew per-repository p95. Mark them timing_valid =
-- false so p95 aggregation and releaseSeconds ignore them without deleting
-- release history.
alter table release_request
    add column timing_valid boolean not null default true;

update release_request r
set timing_valid = false
where r.state = 'FINALIZED'
  and exists (
      select 1 from release_release rel
      where rel.request_id = r.id
        and rel.fold_sha = r.merged_sha
        and rel.merged_at < timestamptz '2026-12-18T13:05:00Z'
  );

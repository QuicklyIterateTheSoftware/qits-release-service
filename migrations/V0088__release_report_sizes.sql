-- qits-6145: durable build size totals and compact summary on release_report
-- and release_report_totals so released baseline comparisons survive 14-day
-- payload pruning. All columns are nullable so the previous binary runs beside
-- this schema and can be rolled back to safely.
set local lock_timeout = '5s';

alter table release_report add column size_bytes            bigint;
alter table release_report add column size_compressed_bytes bigint;
alter table release_report add column size_summary          jsonb;

alter table release_report_totals add column size_bytes            bigint;
alter table release_report_totals add column size_compressed_bytes bigint;
alter table release_report_totals add column size_summary          jsonb;

-- qits-5228: how many tests a step ran so far, counted from its log while it
-- runs: {"attempt", "run", "failed", "skipped", "expected", "failedTests"}
-- (internal/testcount). It is the count of that attempt alone, stays when the
-- step ends, and is null for a step that ran no test this service counts.
-- A new column: the previous binary does not name it and runs beside it.
set local lock_timeout = '5s';

alter table release_step_run add column tests jsonb;

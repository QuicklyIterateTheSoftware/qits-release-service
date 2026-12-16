-- qits-4026: what failed in a failed step, read from its log as it ended:
-- the failing tests with their first error lines, or the compiler errors
-- ({"failures": [{"kind", "name", "lines"}], "more"}). Null where the log
-- names none; the step's detail then ends with the log's last lines.
alter table release_step_run add column failures jsonb;

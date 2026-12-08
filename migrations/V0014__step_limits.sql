-- qits-3377 fix: the limits of a step run, judged by the pass from stored
-- times, so a restart keeps them.
-- granted_at: when the pass first saw the step's lease GRANTED (held on a
-- target, not started). A lease that does not start within the start limit
-- is ended and asked again, start_timeouts times at most.
-- timeout_seconds: the step's run limit, stored when its lease is asked for.
alter table release_step_run add column granted_at      timestamptz;
alter table release_step_run add column start_timeouts  integer not null default 0;
alter table release_step_run add column timeout_seconds integer;

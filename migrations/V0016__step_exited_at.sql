-- qits-3377 fix: when the pass first saw a step's lease exited while its log
-- could not be read yet. The lease is ended only once the log is read, or
-- when it was not readable for the patience the pass allows from this time.
alter table release_step_run add column exited_at timestamptz;

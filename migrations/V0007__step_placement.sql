-- qits-3377: where each step run ran, so a person reads it on the request (GET …/{requestId}):
-- the release memory its lease asked for, in MB (0 for a checkout or dependency step), and the
-- target qits-system placed the lease on. Both are null until the step asks for its lease, and
-- for rows from before this file.
alter table release_step_run add column memory_mb integer;
alter table release_step_run add column target_id varchar(64);

-- qits-4386: what a step that waits for its lease waits on, as a field: NODE
-- when its node refused or failed to start its command, null for any other
-- wait. The detail beside it says why in words. The scheduler moves a request
-- that waits for room, and a wait on NODE is never one.
--
-- The schema is safe beside the previous binary, which neither reads nor
-- writes the column.
set local lock_timeout = '5s';
set local statement_timeout = '30s';

alter table release_step_run add column wait_on varchar(16);

-- qits-4724: when a step's node first refused its command because it does not
-- hold the request's volume, null when it did not since the command was asked
-- for. The detail says it in words, but alternates with the wait for release
-- memory, so neither it nor updated_at says since when.
--
-- The schema is safe beside the previous binary, which neither reads nor
-- writes the column. A nullable column with no default changes the catalog
-- only: no row is read or written.
set local lock_timeout = '5s';
set local statement_timeout = '6s';

alter table release_step_run add column volume_refused_at timestamptz;

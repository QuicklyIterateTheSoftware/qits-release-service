-- qits-5462: when a running step was found broken by an out-of-memory kill: a
-- test failed after the kill, or the step's log stood still. The reader of the
-- running logs writes it and the checkout pass ends the step's command for it;
-- they hold different locks and may be in different processes. Null for any
-- other step; it is of the current attempt alone.
--
-- The schema is safe beside the previous binary, which neither reads nor
-- writes the column. A nullable column with no default changes the catalog
-- only: no row is read or written.
set local lock_timeout = '5s';
set local statement_timeout = '6s';

alter table release_step_run add column memory_broken_at timestamptz;

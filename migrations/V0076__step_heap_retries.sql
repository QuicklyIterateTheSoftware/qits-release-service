-- qits-5647: a step whose node process reached the limit of its own JavaScript
-- heap runs again once, with the same memory. How often it did.
--
-- The schema is safe beside the previous binary, which neither reads nor
-- writes it.
set local lock_timeout = '5s';
set local statement_timeout = '30s';

alter table release_step_run add column heap_retries integer not null default 0;

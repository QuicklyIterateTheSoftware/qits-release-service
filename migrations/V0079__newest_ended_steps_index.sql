-- qits-5892: the newest ended steps without reading every step.
-- ListQueueNewestEndedSteps, the list of builds, answers the newest few of all
-- ended steps. Without this index Postgres reads and sorts them all: 1.8 to
-- 3 s for 600,000 steps on 2026-12-29, and more with every release.
--
-- The order and the states are those of the query, word for word: Postgres
-- takes the index only then.
--
-- The schema is safe beside the previous binary: an index changes no answer.
-- Building it reads the table once and holds off writes to release_step_run
-- meanwhile, not reads: about a second for 600,000 steps, as V0078 took.
set local lock_timeout = '5s';
set local statement_timeout = '30s';

create index ix_release_step_run_ended on release_step_run ((coalesce(finished_at, updated_at)) desc, id desc)
    where state in ('SUCCEEDED', 'FAILED', 'SKIPPED', 'SUPERSEDED', 'OWED');

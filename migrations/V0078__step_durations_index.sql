-- qits-5573: the good runs of a step without reading the steps themselves.
-- ListStepDurations reads the last five of each step of a repository, for every
-- list of requests that holds an open one. Without this index it reads all
-- steps of all the repository's requests, rows of about a kilobyte each: about
-- 190 of the 376 ms of a project's list on 2026-12-29, and more with every
-- release. The index holds all that it reads of a step.
--
-- The schema is safe beside the previous binary: an index changes no answer.
-- Building it reads the table once and holds off writes to release_step_run
-- meanwhile, not reads: 0.2 s for 58,000 steps in a test, so some seconds for
-- ten times as many.
set local lock_timeout = '5s';
set local statement_timeout = '30s';

create index ix_release_step_run_good on release_step_run (request_id, step, phase, finished_at, started_at, id)
    where state = 'SUCCEEDED' and started_at is not null and finished_at is not null;

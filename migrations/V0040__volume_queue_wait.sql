-- qits-4151: a request that waits unprovisioned in the queue (waiting for a
-- node initially, or after yielding its node back to the queue) has no leased
-- step yet. Allowing step_run_id to be null records those queue waits in
-- release_queue_wait so releaseSeconds leaves them out too.

alter table release_queue_wait
    alter column step_run_id drop not null;

create unique index ux_release_queue_wait_request_open
    on release_queue_wait (request_id) where step_run_id is null and ended_at is null;

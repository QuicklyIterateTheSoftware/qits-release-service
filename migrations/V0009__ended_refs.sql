-- qits-3377 fix: a request that ended deletes its own refs on the githost,
-- rel/<qualified id>/fold and rel/<qualified id>/auto/<kind>. The sweep tries
-- each ended request until the githost has deleted them (a ref that is not
-- there counts), and waits longer after each failure. Requests that ended
-- before this migration are swept too: their refs are still there.
alter table release_request add column refs_deleted_at timestamptz;
alter table release_request add column refs_attempts   integer not null default 0;
alter table release_request add column refs_due_at     timestamptz;

create index ix_release_request_refs_owed on release_request (refs_due_at) where refs_deleted_at is null;

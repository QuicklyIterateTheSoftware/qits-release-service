-- qits-4035: the state clock. updated_at moves on detail-only changes too, so
-- it cannot say how long a request has stood in its state. state_since is
-- when the request entered its current state on its current fold; stalled_at
-- is when the stall of that stay was announced (null: not announced). Rows
-- that exist already start their clock at their last update.
alter table release_request
    add column state_since timestamptz,
    add column stalled_at timestamptz;

update release_request set state_since = updated_at;

alter table release_request
    alter column state_since set not null,
    alter column state_since set default clock_timestamp();

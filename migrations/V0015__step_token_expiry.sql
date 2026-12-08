-- qits-3377 fix: a step token lives as long as its step may need it, not
-- the idp's maximum. token_expires_at is when the step's token ends; a
-- lease still queued, or granted, with too little of it left is ended and
-- the step asked for again with a new token. token_renewals counts those
-- asks, which are not failures.
alter table release_step_run add column token_expires_at timestamptz;
alter table release_step_run add column token_renewals   integer not null default 0;

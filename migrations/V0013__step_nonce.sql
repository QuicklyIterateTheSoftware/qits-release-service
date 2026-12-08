-- The nonce of a platform step (qits-3379): the service gives it to the
-- step through its environment and reads only a summary line that carries
-- it, so no other step's output can stand in for a platform step's.
alter table release_step_run add column nonce varchar(64);

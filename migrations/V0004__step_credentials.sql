-- qits-3376: the commissioned token a checkout step runs with. Only its id is
-- kept, never its value; it is deleted at the idp when the step's lease ends.
alter table release_step_run add column credential_id text;

create index release_step_run_credential on release_step_run (credential_id) where credential_id is not null;

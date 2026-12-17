-- qits-4030: how often a step ran again because its container did not see
-- the node git mirror's objects its store borrows (the container made
-- again, then the request moved). A step's runs of one worktree add up to
-- at most two of them; the next one fails the step.
alter table release_step_run add column borrow_retries integer not null default 0;

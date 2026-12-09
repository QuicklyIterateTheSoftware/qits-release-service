-- qits-3376: a plan that no longer matches because this service's own steps
-- changed is planned again. source_digest is the digest of the repository's
-- release files the step was planned from; replanned_from is the generation
-- whose succeeded steps a replanned move keeps.
alter table release_step_run add column source_digest varchar(64);
alter table release_worktree add column replanned_from bigint;

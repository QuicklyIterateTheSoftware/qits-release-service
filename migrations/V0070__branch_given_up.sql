-- qits-5458: the commit a branch was given up at. qits-githost deleted the
-- branch and keeps this commit, and nobody pushed the branch since. The step
-- stays what it was: qits-projects, qits-workspaces and `qits worktree finish`
-- decide by it.
--
-- The schema is safe beside the previous binary, which neither reads nor
-- writes the column. A nullable column with no default changes the catalog
-- only: no row is read or written.
set local lock_timeout = '5s';
set local statement_timeout = '6s';

alter table branch_delivery add column given_up_commit varchar(40);

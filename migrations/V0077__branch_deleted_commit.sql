-- qits-5789: the commit a deleted branch stood at when qits-githost deleted it.
-- Cleared when the branch is pushed again. The step stays what it was:
-- qits-projects reads this commit to tell whether the deleted branch's work
-- reached main through another branch.
--
-- The schema is safe beside the previous binary, which neither reads nor
-- writes the column. A nullable column with no default changes the catalog
-- only: no row is read or written.
set local lock_timeout = '5s';
set local statement_timeout = '6s';

alter table branch_delivery add column deleted_commit varchar(40);

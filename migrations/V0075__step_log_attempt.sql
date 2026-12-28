-- qits-5622: the attempt the kept log is of. A step runs again as a new attempt
-- of the same step run; when the log of that attempt cannot be read, the row
-- keeps the log of an earlier one, and the reader is told so. Null for a row
-- from before this file, or written by the previous binary: not known.
--
-- The schema is safe beside the previous binary, which names its columns and
-- neither reads nor writes this one. A nullable column without a default
-- changes the catalog only: no row is read or written.
set local lock_timeout = '5s';
set local statement_timeout = '30s';

alter table release_step_log add column attempt integer;

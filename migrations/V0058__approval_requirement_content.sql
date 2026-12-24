-- qits-5125: what a requirement was about, as a hash. The config-directory
-- requirement stores the content of the fold's changes under .config/qits/, and
-- a REQUEST approval satisfies it at a later fold only while the two folds'
-- hashes are the same. Null where the changes could not be read whole, for every
-- other requirement, and for every row stored before this version or by the
-- previous binary: null never compares as the same, so such an approval is
-- asked for again at the next fold that changes .config/qits/.
set local lock_timeout = '5s';

alter table release_approval_requirement add column content varchar(64);

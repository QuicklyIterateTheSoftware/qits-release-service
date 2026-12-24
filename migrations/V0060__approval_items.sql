-- qits-5220: what a requirement was read against and is about, and what an
-- approval was given on.
--
-- base is the commit the fold was read against. main may reach a commit the
-- fold holds already, so the fold stays and its base moves: the requirements
-- are read again then. items are the whole of what made a requirement, which
-- detail may cut short: its paths, and for config-directory each path with the
-- hash of its change. Null items are not known, a cut-off list of changes.
-- given is a copy of the base, the requirements and their items an approval was
-- given on: a fold's requirements may be replaced later.
--
-- Null in every row stored before this version or by the previous binary, and
-- nothing is backfilled: a reading without a base is made again, and an approval
-- without a copy holds at its own fold alone. The items take the place of
-- release_approval_requirement.content (V0058), which only the previous binary
-- still writes.
set local lock_timeout = '5s';

alter table release_approval_reading add column base varchar(40);
alter table release_approval_requirement add column items text[];
alter table release_approval add column given jsonb;

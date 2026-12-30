-- qits-5342: left_for_room are the nodes that a request left because a step of it waited there
-- for memory. It does not go back to one for that reason.
--
-- The previous binary does not name the column, and its rows get the default.
set local lock_timeout = '5s';

alter table release_volume add column left_for_room varchar(64)[] not null default '{}';

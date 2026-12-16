-- qits-4022: a request moves only to a node that takes one more request.
-- move_force: a person asked the move by node name with force, so its hold
-- takes that node even when it holds as many requests as it builds at once.
alter table release_volume add column move_force boolean not null default false;

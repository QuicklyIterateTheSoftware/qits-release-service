-- qits-3964: a request that waits on a full node moves to a node with room,
-- by itself or on command.
-- move_to: the target the next hold of the volume names; null lets
--   qits-system place it.
-- move_asked_at: a move asked on command and not made yet: it is made once
--   no step of the request runs.
-- moved_at: when the request last moved; it moves by itself again only
--   some minutes later, so it never goes back and forth.
alter table release_volume add column move_to text;
alter table release_volume add column move_asked_at timestamptz;
alter table release_volume add column moved_at timestamptz;

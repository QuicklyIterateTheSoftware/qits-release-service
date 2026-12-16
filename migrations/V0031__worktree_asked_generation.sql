-- qits-3982: the move of an automation's worktree a run was asked for
-- (RunAutomation). A later move at the same commit that nobody asked for (a
-- replan, the request moved to another node) carries that run on: its
-- outcome is the newest move's. Null: no run was asked since this column.
alter table release_worktree add column asked_generation bigint;
